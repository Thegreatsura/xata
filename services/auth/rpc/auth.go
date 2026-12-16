package rpc

import (
	"context"
	"errors"
	"fmt"
	"log"

	"xata/services/auth/orgs"

	projectsv1 "xata/gen/proto/projects/v1"
	"xata/internal/api/key"
	"xata/internal/token"
	"xata/services/auth/keycloak"

	authv1 "xata/gen/proto/auth/v1"
	"xata/internal/opa"
	"xata/services/auth/store"

	"github.com/Nerzal/gocloak/v13"
	"github.com/golang-jwt/jwt/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// githubIdentityProvider is the alias of the GitHub identity provider in Keycloak.
const githubIdentityProvider = "github"

// Ensure AuthService implements GRPCService interface.
var _ authv1.AuthServiceServer = (*AuthService)(nil)

// ErrVercelKeysUnavailable signals that the verifier could not check the token
// because its key source (Vercel's JWKS) is not loaded yet — a transient,
// retryable condition rather than a bad token. A VercelTokenVerifier returns it
// (wrapped) so ResolveVercelInstallation maps it to codes.FailedPrecondition
// instead of Unauthenticated. It lives in OSS so the mapping needs no saas import.
var ErrVercelKeysUnavailable = errors.New("vercel token verifier unavailable")

// VercelTokenVerifier verifies a Vercel Partner API OIDC token (signature,
// issuer, audience) and returns the installation id carried in its signed claims
// (empty when the token is not installation-scoped). It is the seam that keeps
// Vercel JWKS knowledge out of OSS: the saas layer satisfies it with the real
// verifier via SetVercelVerifier. A nil verifier means the Vercel Marketplace
// integration is not configured on this deployment. A transient key-source
// outage is reported as ErrVercelKeysUnavailable.
type VercelTokenVerifier interface {
	Verify(rawToken string) (installationID string, err error)
}

// AuthService is a GRPC service for interacting with auth service.
type AuthService struct {
	authv1.UnsafeAuthServiceServer

	kcRest         keycloak.KeyCloak
	realm          string
	kc             *gocloak.GoCloak
	store          store.AuthStore
	policy         *opa.Policy
	projectsClient projectsv1.ProjectsServiceClient
	orgs           orgs.Organizations
	defaultOrgID   string
	vercelVerifier VercelTokenVerifier
}

// SetVercelVerifier injects the Vercel token verifier. The saas layer calls this
// when the Marketplace integration is configured; until then ResolveVercelInstallation
// reports the feature as unavailable.
func (a *AuthService) SetVercelVerifier(v VercelTokenVerifier) {
	a.vercelVerifier = v
}

// NewAuthService creates a new AuthService.
func NewAuthService(store store.AuthStore, kcClient *gocloak.GoCloak, kcRest keycloak.KeyCloak, projectsClient projectsv1.ProjectsServiceClient, orgs orgs.Organizations, realm, defaultOrgID string) *AuthService {
	policy, err := opa.NewPolicy(context.Background())
	if err != nil {
		log.Fatalf("failed to prepare OPA policy: %v", err)
	}

	return &AuthService{
		store:          store,
		kc:             kcClient,
		kcRest:         kcRest,
		realm:          realm,
		policy:         policy,
		projectsClient: projectsClient,
		orgs:           orgs,
		defaultOrgID:   defaultOrgID,
	}
}

// validateJWT checks the token and returns the user claims. organizationID is
// the organization the request targets, if any.
func (a *AuthService) validateJWT(ctx context.Context, tokenStr, organizationID string) (*token.Claims, error) {
	jwt, claims, err := a.kc.DecodeAccessToken(ctx, tokenStr, a.realm)
	if err != nil {
		return nil, &store.ErrFailedToDecodeJWT{Err: err}
	}

	if !jwt.Valid {
		return nil, &store.ErrInvalidJWTToken{}
	}

	userID, err := claims.GetSubject()
	if err != nil {
		return nil, fmt.Errorf("failed to get user ID from JWT claims: %w", err)
	}

	tokenClaims, reason := a.trustedClaims(userID, organizationID, *claims)
	recordClaimsSource(trace.SpanFromContext(ctx), reason)
	if reason == reasonTrusted {
		return tokenClaims, nil
	}
	return a.buildUserClaims(ctx, userID)
}

func recordClaimsSource(span trace.Span, reason fallbackReason) {
	span.SetAttributes(attribute.Bool("xata.auth.claims_from_token", reason == reasonTrusted))
	if reason != reasonTrusted {
		span.SetAttributes(attribute.String("xata.auth.claims_fallback", string(reason)))
	}
}

// trustedClaims reports why the request cannot be authorized from the access
// token alone, or an empty reason when it can. organizationID is the
// organization the request targets, if any.
func (a *AuthService) trustedClaims(userID, organizationID string, mc jwt.MapClaims) (*token.Claims, fallbackReason) {
	claims, reason := claimsFromAccessToken(userID, mc)
	if reason != reasonTrusted {
		return nil, reason
	}
	addDefaultOrganization(claims.Organizations, a.defaultOrgID)

	// A membership or status change after the token was issued is not in it yet, so a denial the token alone would
	// produce is revalidated against Keycloak: a new organization is disabled until its trial credits land.
	if organizationID != "" {
		organization, member := claims.Organizations[organizationID]
		if !member {
			return nil, reasonOrgNotInToken
		}
		if organization.Status != token.OrgEnabledStatus {
			return nil, reasonOrgNotEnabled
		}
	}
	return claims, reasonTrusted
}

// ValidateAccess checks if the given token can call the specified endpoint
func (a *AuthService) ValidateAccess(ctx context.Context, req *authv1.ValidateAccessRequest) (*authv1.ValidateAccessResponse, error) {
	tokenStr := req.GetToken()

	var claims *token.Claims
	var err error
	k := key.Key(tokenStr)
	if !k.IsValid() {
		// Not a valid API key, run JWT validation
		claims, err = a.validateJWT(ctx, tokenStr, req.GetOrganizationId())
		if err != nil {
			return nil, err
		}
	} else {
		// Get API Key claims
		storeAPIKey, err := a.store.ValidateAPIKey(ctx, k)
		if err != nil {
			return nil, err
		}

		switch storeAPIKey.TargetType {
		case store.KeyTargetOrganization:
			orgClaims, err := a.buildOrgClaims(ctx, storeAPIKey.TargetID)
			if err != nil {
				return nil, err
			}

			orgClaims.Scopes = storeAPIKey.Scopes
			orgClaims.Projects = storeAPIKey.Projects
			orgClaims.Branches = storeAPIKey.Branches
			orgClaims.KeyID = storeAPIKey.ID
			claims = orgClaims
		case store.KeyTargetUser:
			userClaims, err := a.buildUserClaims(ctx, storeAPIKey.TargetID)
			if err != nil {
				return nil, err
			}

			userClaims.Scopes = storeAPIKey.Scopes
			userClaims.Projects = storeAPIKey.Projects
			userClaims.Branches = storeAPIKey.Branches
			userClaims.KeyID = storeAPIKey.ID
			claims = userClaims
		default:
			return nil, &store.ErrInvalidAPIKeyTargetType{TargetType: string(storeAPIKey.TargetType)}
		}
	}

	// Check if the request is allowed by the policy
	policyOrgs := make(map[string]opa.Organization)
	for orgID, orgStatus := range claims.Organizations {
		policyOrgs[orgID] = opa.Organization{
			ID:     orgStatus.ID,
			Status: orgStatus.Status,
		}
	}
	input := opa.PolicyInput{
		Request: opa.RequestInput{
			Method:       req.GetMethod(),
			Path:         req.GetPath(),
			Scopes:       req.GetScopes(),
			Organization: req.GetOrganizationId(),
			Project:      req.GetProjectId(),
			Branch:       req.GetBranchId(),
		},
		Claims: opa.ClaimsInput{
			Scopes:        claims.Scopes,
			Organizations: policyOrgs,
			Projects:      claims.Projects,
			Branches:      claims.Branches,
		},
	}

	allowed, err := a.policy.Allow(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("OPA policy evaluation failed: %w", err)
	}

	specOrgs := make(map[string]*authv1.Organization)
	for orgID, orgStatus := range claims.Organizations {
		specOrgs[orgID] = &authv1.Organization{
			Id:          orgStatus.ID,
			Status:      orgStatus.Status,
			CreatedAt:   timestamppb.New(orgStatus.CreatedAt),
			UsageTier:   orgStatus.UsageTier,
			Marketplace: orgStatus.Marketplace,
		}
	}
	return &authv1.ValidateAccessResponse{
		Allow:         allowed,
		UserId:        claims.UserID(),
		ApiKeyId:      claims.APIKeyID(),
		UserEmail:     claims.UserEmail(),
		Scopes:        claims.Scopes,
		Organizations: specOrgs,
		Projects:      claims.Projects,
		Branches:      claims.Branches,
	}, nil
}

// GetGithubIdentityProviderToken returns the GitHub user access token stored in
// Keycloak for the user identified by the given Keycloak access token.
func (a *AuthService) GetGithubIdentityProviderToken(ctx context.Context, req *authv1.GetGithubIdentityProviderTokenRequest) (*authv1.GetGithubIdentityProviderTokenResponse, error) {
	tokenStr := req.GetToken()
	if tokenStr == "" {
		return nil, status.Error(codes.InvalidArgument, "token is required")
	}
	// API keys have no Keycloak session, so there is no brokered token to retrieve.
	if key.Key(tokenStr).IsValid() {
		return nil, status.Error(codes.Unauthenticated, "a user session is required")
	}

	jwt, _, err := a.kc.DecodeAccessToken(ctx, tokenStr, a.realm)
	if err != nil || !jwt.Valid {
		return nil, status.Error(codes.Unauthenticated, "invalid token")
	}

	githubToken, err := a.kcRest.GetIdentityProviderToken(ctx, a.realm, githubIdentityProvider, tokenStr)
	if err != nil {
		if _, ok := errors.AsType[keycloak.ErrIdentityProviderNotLinked](err); ok {
			return nil, status.Error(codes.FailedPrecondition, "github account is not connected")
		}
		if _, ok := errors.AsType[keycloak.ErrIdentityProviderTokenForbidden](err); ok {
			return nil, status.Error(codes.PermissionDenied, "not allowed to read the github identity provider token")
		}
		return nil, status.Error(codes.Unavailable, "get github identity provider token")
	}

	return &authv1.GetGithubIdentityProviderTokenResponse{AccessToken: githubToken}, nil
}

// ResolveVercelInstallation verifies a Vercel Partner API token, confirms it is
// scoped to the requested installation, and returns the Xata organization the
// installation is bound to. The projects service calls this to authenticate a
// Vercel resource request and resolve its org, since the installation-to-org
// mapping lives only in auth's database.
func (a *AuthService) ResolveVercelInstallation(ctx context.Context, req *authv1.ResolveVercelInstallationRequest) (*authv1.ResolveVercelInstallationResponse, error) {
	if a.vercelVerifier == nil {
		return nil, status.Error(codes.Unimplemented, "vercel marketplace is not configured")
	}

	installationID := req.GetInstallationId()
	if req.GetToken() == "" || installationID == "" {
		return nil, status.Error(codes.InvalidArgument, "token and installation_id are required")
	}

	tokenInstallationID, err := a.vercelVerifier.Verify(req.GetToken())
	if err != nil {
		if errors.Is(err, ErrVercelKeysUnavailable) {
			// FailedPrecondition, not Unavailable: the latter is retried by the
			// shared client (storms auth during an outage) and collides with a
			// genuinely-unreachable auth. This is a clean, non-retried signal.
			return nil, status.Error(codes.FailedPrecondition, "vercel token verification temporarily unavailable")
		}
		return nil, status.Error(codes.Unauthenticated, "invalid vercel token")
	}
	// Installation scoping: the signed installation_id claim must match the
	// installation the request targets.
	if tokenInstallationID == "" || tokenInstallationID != installationID {
		return nil, status.Error(codes.PermissionDenied, "token is not scoped to the installation")
	}

	installation, err := a.store.GetVercelInstallation(ctx, installationID)
	if err != nil {
		if _, ok := errors.AsType[store.ErrVercelInstallationNotFound](err); ok {
			return nil, status.Errorf(codes.NotFound, "vercel installation %s not found", installationID)
		}
		return nil, fmt.Errorf("resolve vercel installation: %w", err)
	}

	return &authv1.ResolveVercelInstallationResponse{
		XataOrganizationId: installation.XataOrganizationID,
		Status:             string(installation.Status),
	}, nil
}

func (a *AuthService) GetOrganization(ctx context.Context, req *authv1.GetOrganizationRequest) (*authv1.GetOrganizationResponse, error) {
	org, err := a.kcRest.GetOrganization(ctx, a.realm, req.GetOrganizationId(), keycloak.GetOrganizationOptions{IncludeDeleted: req.GetIncludeDeleted()})
	if err != nil {
		if _, ok := errors.AsType[keycloak.ErrOrganizationNotFound](err); ok {
			return nil, status.Errorf(codes.NotFound, "organization %s not found", req.GetOrganizationId())
		}
		return nil, fmt.Errorf("get organization: %w", err)
	}
	return &authv1.GetOrganizationResponse{Organization: keycloakOrganizationToProto(org)}, nil
}

func (a *AuthService) UpdateOrganization(ctx context.Context, req *authv1.UpdateOrganizationRequest) (*authv1.UpdateOrganizationResponse, error) {
	org, err := a.orgs.UpdateOrganization(ctx, req.GetOrganizationId(), orgs.UpdateOrganizationOptions{
		DisabledByAdmin:       &req.DisabledByAdmin,
		DisabledByAdminReason: req.DisabledByAdminReason,
	})
	if err != nil {
		return nil, err
	}
	return &authv1.UpdateOrganizationResponse{Organization: keycloakOrganizationToProto(*org)}, nil
}

// buildUserClaims constructs a token.Claims object for a user based on their Keycloak user ID.
func (a *AuthService) buildUserClaims(ctx context.Context, userID string) (*token.Claims, error) {
	if userID == "" {
		return nil, fmt.Errorf("user ID cannot be empty")
	}

	// GetUserRepresentation and ListOrganizations are independent Keycloak calls.
	// Run them concurrently to save a round-trip on this hot path (auth middleware).
	var user keycloak.User
	var orgList []keycloak.Organization
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		var err error
		user, err = a.kcRest.GetUserRepresentation(gctx, a.realm, userID)
		if err != nil {
			return fmt.Errorf("failed to get user from Keycloak: %w", err)
		}
		return nil
	})
	g.Go(func() error {
		var err error
		orgList, err = a.kcRest.ListOrganizations(gctx, a.realm, userID)
		if err != nil {
			return fmt.Errorf("failed to list user organizations: %w", err)
		}
		return nil
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}

	if user.ID == "" {
		return nil, fmt.Errorf("user not found in Keycloak: %s", userID)
	}
	// A disabled user cannot log in, so their API keys must stop working too.
	if user.Enabled != nil && !*user.Enabled {
		return nil, &store.ErrUserDisabled{}
	}

	organizations := make(map[string]token.Organization, len(orgList))
	for _, org := range orgList {
		organizations[org.ID] = tokenOrganization(org)
	}

	addDefaultOrganization(organizations, a.defaultOrgID)

	return &token.Claims{
		ID:            user.ID,
		Email:         user.Email,
		Organizations: organizations,
		Scopes:        []string{"*"},
		Projects:      []string{"*"},
		Branches:      []string{"*"},
	}, nil
}

func (a *AuthService) buildOrgClaims(ctx context.Context, orgID string) (*token.Claims, error) {
	if orgID == "" {
		return nil, fmt.Errorf("organization ID cannot be empty")
	}

	organization, err := a.kcRest.GetOrganization(ctx, a.realm, orgID, keycloak.GetOrganizationOptions{IncludeDeleted: false})
	if err != nil {
		return nil, fmt.Errorf("failed to get organization [%s] from Keycloak: %w", orgID, err)
	}

	return &token.Claims{
		Organizations: map[string]token.Organization{
			organization.ID: tokenOrganization(organization),
		},
		Scopes:   []string{"*"},
		Projects: []string{"*"},
		Branches: []string{"*"},
	}, nil
}
