package keycloak

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"xata/services/auth/config"

	"github.com/Nerzal/gocloak/v13"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTestRestKC builds a restKC pointed at a test server for both the token
// endpoint (via the gocloak client) and the Admin REST API (via KeycloakURL).
func newTestRestKC(baseURL string) *restKC {
	return &restKC{
		client: gocloak.NewClient(baseURL),
		authConfig: config.AuthConfig{
			KeycloakURL:           baseURL,
			KeycloakAdminPassword: "test-password",
		},
	}
}

const tokenEndpointSuffix = "/protocol/openid-connect/token"

// orgAdminTestServer serves the admin token endpoint plus the organization alias
// search that every organization scoped call resolves first, and delegates the
// remaining requests to admin.
func orgAdminTestServer(t *testing.T, admin http.HandlerFunc) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case strings.HasSuffix(req.URL.Path, tokenEndpointSuffix):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"test-token","expires_in":300,"token_type":"Bearer"}`))
		case strings.HasSuffix(req.URL.Path, "/organizations") && req.URL.Query().Get("q") != "":
			// searchOrganization resolves the alias to the internal Keycloak id.
			_, _ = w.Write([]byte(`[{"id":"internal-1","alias":"org-alias"}]`))
		default:
			admin(w, req)
		}
	}))
}

func TestGetOrganizationOptions(t *testing.T) {
	deletedAt := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
	tests := map[string]struct {
		value          string
		includeDeleted bool
		wantDeletedAt  *time.Time
		wantNotFound   bool
		wantErr        string
	}{
		"includes deleted organization": {
			value:          deletedAt.Format(time.RFC3339),
			includeDeleted: true,
			wantDeletedAt:  &deletedAt,
		},
		"hides deleted organization": {
			value:        deletedAt.Format(time.RFC3339),
			wantNotFound: true,
		},
		"malformed deletion remains hidden": {
			value:        "invalid",
			wantNotFound: true,
		},
		"malformed included deletion returns error": {
			value:          "invalid",
			includeDeleted: true,
			wantErr:        "parse deletedAt for organization org-deleted",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if strings.HasSuffix(req.URL.Path, tokenEndpointSuffix) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"access_token":"test-token","expires_in":300,"token_type":"Bearer"}`))
					return
				}
				_, _ = w.Write([]byte(`[{"id":"keycloak-id","name":"org-deleted","alias":"org-deleted","attributes":{"deletedAt":["` + tc.value + `"]}}]`))
			}))
			defer srv.Close()
			r := newTestRestKC(srv.URL)

			organization, err := r.GetOrganization(context.Background(), "realm", "org-deleted", GetOrganizationOptions{IncludeDeleted: tc.includeDeleted})

			if tc.wantNotFound {
				var notFound ErrOrganizationNotFound
				require.ErrorAs(t, err, &notFound)
				return
			}
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantDeletedAt, organization.Status.DeletedAt)
		})
	}
}

func TestGetOrganizationSearchStatus(t *testing.T) {
	tests := map[string]struct {
		status       int
		body         string
		wantNotFound bool
		wantErr      string
	}{
		"empty search result is not found": {
			status:       http.StatusOK,
			body:         `[]`,
			wantNotFound: true,
		},
		"server error is not treated as not found": {
			status:  http.StatusInternalServerError,
			body:    `{"error":"boom"}`,
			wantErr: "unexpected status code 500",
		},
		"bad gateway is not treated as not found": {
			status:  http.StatusBadGateway,
			body:    "upstream unavailable",
			wantErr: "unexpected status code 502",
		},
		"conflict is not treated as not found": {
			status:  http.StatusConflict,
			body:    `{"errorMessage":"conflict"}`,
			wantErr: "unexpected status code 409",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if strings.HasSuffix(req.URL.Path, tokenEndpointSuffix) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"access_token":"test-token","expires_in":300,"token_type":"Bearer"}`))
					return
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			r := newTestRestKC(srv.URL)

			_, err := r.GetOrganization(context.Background(), "realm", "org-1", GetOrganizationOptions{})

			if tc.wantNotFound {
				var notFound ErrOrganizationNotFound
				require.ErrorAs(t, err, &notFound)
				return
			}
			var notFound ErrOrganizationNotFound
			require.NotErrorAs(t, err, &notFound, "a Keycloak failure must not be reported as organization-not-found")
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestGetTokenCachesAdminLogin(t *testing.T) {
	var loginCount, userCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case strings.HasSuffix(req.URL.Path, tokenEndpointSuffix):
			loginCount.Add(1)
			// gocloak auto-unmarshals the token via resty, which requires a JSON content type.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"test-token","expires_in":300,"token_type":"Bearer"}`))
		case strings.Contains(req.URL.Path, "/admin/realms/"):
			userCount.Add(1)
			_, _ = w.Write([]byte(`{"id":"user-1","username":"alice"}`))
		default:
			t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
		}
	}))
	defer srv.Close()

	r := newTestRestKC(srv.URL)

	for range 3 {
		_, err := r.GetUserRepresentation(context.Background(), "test-realm", "user-1")
		require.NoError(t, err)
	}

	assert.Equal(t, int32(1), loginCount.Load(), "admin login should be cached across calls")
	assert.Equal(t, int32(3), userCount.Load())
}

func TestGetUserRepresentationEnabled(t *testing.T) {
	tests := map[string]struct {
		body string
		want *bool
	}{
		"enabled":       {body: `{"id":"user-1","enabled":true}`, want: new(true)},
		"disabled":      {body: `{"id":"user-1","enabled":false}`, want: new(false)},
		"field missing": {body: `{"id":"user-1"}`, want: nil},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch {
				case strings.HasSuffix(req.URL.Path, tokenEndpointSuffix):
					// gocloak auto-unmarshals the token via resty, which requires a JSON content type.
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"access_token":"test-token","expires_in":300,"token_type":"Bearer"}`))
				case strings.Contains(req.URL.Path, "/admin/realms/"):
					_, _ = w.Write([]byte(tc.body))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			got, err := newTestRestKC(srv.URL).GetUserRepresentation(context.Background(), "test-realm", "user-1")
			require.NoError(t, err)
			require.Equal(t, tc.want, got.Enabled)
		})
	}
}

func TestGetTokenDedupesConcurrentLogins(t *testing.T) {
	var loginCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case strings.HasSuffix(req.URL.Path, tokenEndpointSuffix):
			loginCount.Add(1)
			// gocloak auto-unmarshals the token via resty, which requires a JSON content type.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"test-token","expires_in":300,"token_type":"Bearer"}`))
		case strings.Contains(req.URL.Path, "/admin/realms/"):
			_, _ = w.Write([]byte(`{"id":"user-1","username":"alice"}`))
		default:
			t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
		}
	}))
	defer srv.Close()

	r := newTestRestKC(srv.URL)

	const goroutines = 20
	errCh := make(chan error, goroutines)
	var wg sync.WaitGroup
	for range goroutines {
		wg.Go(func() {
			_, err := r.GetUserRepresentation(context.Background(), "test-realm", "user-1")
			errCh <- err
		})
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		require.NoError(t, err)
	}
	assert.Equal(t, int32(1), loginCount.Load(), "concurrent callers should share a single admin login")
}

func TestMakeAuthenticatedRequestRetriesOn401(t *testing.T) {
	var loginCount, userCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case strings.HasSuffix(req.URL.Path, tokenEndpointSuffix):
			loginCount.Add(1)
			// gocloak auto-unmarshals the token via resty, which requires a JSON content type.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"test-token","expires_in":300,"token_type":"Bearer"}`))
		case strings.Contains(req.URL.Path, "/admin/realms/"):
			// Reject the first request as if the cached token was revoked.
			if userCount.Add(1) == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"id":"user-1","username":"alice"}`))
		default:
			t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
		}
	}))
	defer srv.Close()

	r := newTestRestKC(srv.URL)

	user, err := r.GetUserRepresentation(context.Background(), "test-realm", "user-1")
	require.NoError(t, err)
	assert.Equal(t, "user-1", user.ID)
	assert.Equal(t, int32(2), loginCount.Load(), "a 401 should invalidate the cache and force a fresh login")
	assert.Equal(t, int32(2), userCount.Load(), "the request should be retried once after re-login")
}

func TestFirstAttr(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		attrs   map[string][]string
		key     string
		wantVal string
		wantOK  bool
	}{
		{
			name:    "nil map",
			attrs:   nil,
			key:     "anything",
			wantVal: "",
			wantOK:  false,
		},
		{
			name:    "key missing",
			attrs:   map[string][]string{"other": {"val"}},
			key:     "missing",
			wantVal: "",
			wantOK:  false,
		},
		{
			name:    "key present but empty slice",
			attrs:   map[string][]string{"k": {}},
			key:     "k",
			wantVal: "",
			wantOK:  false,
		},
		{
			name:    "key present with whitespace-only value",
			attrs:   map[string][]string{"k": {"   "}},
			key:     "k",
			wantVal: "",
			wantOK:  false,
		},
		{
			name:    "key present with valid value",
			attrs:   map[string][]string{"k": {"hello"}},
			key:     "k",
			wantVal: "hello",
			wantOK:  true,
		},
		{
			name:    "trims leading and trailing whitespace",
			attrs:   map[string][]string{"k": {"  trimmed  "}},
			key:     "k",
			wantVal: "trimmed",
			wantOK:  true,
		},
		{
			name:    "returns first element only",
			attrs:   map[string][]string{"k": {"first", "second"}},
			key:     "k",
			wantVal: "first",
			wantOK:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := FirstAttr(tc.attrs, tc.key)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.wantVal, got)
		})
	}
}

func TestUserAttributesDeserialization(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		jsonBody   string
		wantAttrs  map[string][]string
		wantFields User
	}{
		{
			name:     "no attributes field",
			jsonBody: `{"id":"u1","username":"alice","email":"alice@example.com","emailVerified":true}`,
			wantFields: User{
				ID:            "u1",
				Username:      "alice",
				Email:         "alice@example.com",
				EmailVerified: true,
			},
		},
		{
			name:     "empty attributes",
			jsonBody: `{"id":"u2","username":"bob","attributes":{}}`,
			wantFields: User{
				ID:       "u2",
				Username: "bob",
			},
			wantAttrs: map[string][]string{},
		},
		{
			name: "marketplace attributes present",
			jsonBody: `{
				"id":"u3",
				"username":"carol",
				"email":"carol@example.com",
				"emailVerified":true,
				"attributes":{
					"marketplace":["aws"],
					"marketplaceRegisteredAt":["2026-03-23T00:00:00Z"],
					"awsAccountId":["123456789"],
					"awsCustomerId":["cust-abc"],
					"awsProductId":["prod-xyz"]
				}
			}`,
			wantFields: User{
				ID:            "u3",
				Username:      "carol",
				Email:         "carol@example.com",
				EmailVerified: true,
			},
			wantAttrs: map[string][]string{
				"marketplace":             {"aws"},
				"marketplaceRegisteredAt": {"2026-03-23T00:00:00Z"},
				"awsAccountId":            {"123456789"},
				"awsCustomerId":           {"cust-abc"},
				"awsProductId":            {"prod-xyz"},
			},
		},
		{
			name: "partial attributes",
			jsonBody: `{
				"id":"u4",
				"username":"dave",
				"attributes":{
					"marketplace":["aws"],
					"awsCustomerId":["cust-only"]
				}
			}`,
			wantFields: User{
				ID:       "u4",
				Username: "dave",
			},
			wantAttrs: map[string][]string{
				"marketplace":   {"aws"},
				"awsCustomerId": {"cust-only"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got User
			err := json.Unmarshal([]byte(tc.jsonBody), &got)
			require.NoError(t, err)

			assert.Equal(t, tc.wantFields.ID, got.ID)
			assert.Equal(t, tc.wantFields.Username, got.Username)
			assert.Equal(t, tc.wantFields.Email, got.Email)
			assert.Equal(t, tc.wantFields.EmailVerified, got.EmailVerified)

			if tc.wantAttrs != nil {
				assert.Equal(t, tc.wantAttrs, got.Attributes)
			} else {
				assert.Nil(t, got.Attributes)
			}
		})
	}
}

func TestExtractStatus(t *testing.T) {
	ts := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC) // RFC3339-friendly

	cases := []struct {
		name   string
		attrs  map[string][]string
		expect OrganizationStatus
	}{
		{
			name:  "when nil attributes the organization is enabled and lastUpdated is epoch",
			attrs: nil,
			expect: OrganizationStatus{
				DisabledByAdmin: false,
				BillingStatus:   OrganizationBillingStatusOK,
				AdminReason:     nil,
				BillingReason:   nil,
				LastUpdated:     time.Unix(0, 0).UTC(),
				UsageTier:       OrganizationUsageTierT1,
			},
		},
		{
			name: "admin disabled true (case-insensitive)",
			attrs: map[string][]string{
				OrganizationDisabledByAdminKey: {"TrUe"},
			},
			expect: OrganizationStatus{
				DisabledByAdmin: true,
				BillingStatus:   OrganizationBillingStatusOK,
				LastUpdated:     time.Unix(0, 0).UTC(),
				UsageTier:       OrganizationUsageTierT1,
			},
		},
		{
			name: "admin disabled false, billing ok → enabled",
			attrs: map[string][]string{
				OrganizationDisabledByAdminKey: {"false"},
				OrganizationBillingStatusKey:   {string(OrganizationBillingStatusOK)},
			},
			expect: OrganizationStatus{
				DisabledByAdmin: false,
				BillingStatus:   OrganizationBillingStatusOK,
				LastUpdated:     time.Unix(0, 0).UTC(),
				UsageTier:       OrganizationUsageTierT1,
			},
		},
		{
			name: "billing overdue disables org",
			attrs: map[string][]string{
				OrganizationDisabledByAdminKey: {"false"},
				OrganizationBillingStatusKey:   {string(OrganizationBillingStatusInvoiceOverdue)},
			},
			expect: OrganizationStatus{
				DisabledByAdmin: false,
				BillingStatus:   OrganizationBillingStatusInvoiceOverdue,
				LastUpdated:     time.Unix(0, 0).UTC(),
				UsageTier:       OrganizationUsageTierT1,
			},
		},
		{
			name: "billing no payment method disables org",
			attrs: map[string][]string{
				OrganizationDisabledByAdminKey: {"false"},
				OrganizationBillingStatusKey:   {string(OrganizationBillingStatusNoPaymentMethod)},
			},
			expect: OrganizationStatus{
				DisabledByAdmin: false,
				BillingStatus:   OrganizationBillingStatusNoPaymentMethod,
				LastUpdated:     time.Unix(0, 0).UTC(),
				UsageTier:       OrganizationUsageTierT1,
			},
		},
		{
			name: "billing unrecognized disables org",
			attrs: map[string][]string{
				OrganizationDisabledByAdminKey: {"false"},
				OrganizationBillingStatusKey:   {"some-new-status"},
			},
			expect: OrganizationStatus{
				DisabledByAdmin: false,
				BillingStatus:   OrganizationBillingStatusUnknown,
				LastUpdated:     time.Unix(0, 0).UTC(),
				UsageTier:       OrganizationUsageTierT1,
			},
		},
		{
			name: "reasons and valid lastUpdated",
			attrs: map[string][]string{
				OrganizationDisabledByAdminKey: {"true"},
				OrganizationBillingStatusKey:   {string(OrganizationBillingStatusInvoiceOverdue)},
				OrganizationAdminReasonKey:     {"policy violation"},
				OrganizationBillingReasonKey:   {"card declined"},
				OrganizationLastUpdatedKey:     {ts.Format(time.RFC3339)},
			},
			expect: OrganizationStatus{
				DisabledByAdmin: true,
				BillingStatus:   OrganizationBillingStatusInvoiceOverdue,
				AdminReason:     new("policy violation"),
				BillingReason:   new("card declined"),
				LastUpdated:     ts,
				UsageTier:       OrganizationUsageTierT1,
			},
		},
		{
			name: "invalid lastUpdated falls back to epoch",
			attrs: map[string][]string{
				OrganizationDisabledByAdminKey: {"false"},
				OrganizationLastUpdatedKey:     {"not-a-timestamp"},
			},
			expect: OrganizationStatus{
				DisabledByAdmin: false,
				BillingStatus:   OrganizationBillingStatusOK,
				LastUpdated:     time.Unix(0, 0).UTC(),
				UsageTier:       OrganizationUsageTierT1,
			},
		},
		{
			name: "trims values via firstAttr",
			attrs: map[string][]string{
				OrganizationDisabledByAdminKey: {" false  "},
				OrganizationBillingStatusKey:   {"   ok "},
				OrganizationAdminReasonKey:     {"  "}, // empty after trim → nil
			},
			expect: OrganizationStatus{
				DisabledByAdmin: false,
				BillingStatus:   OrganizationBillingStatusOK,
				AdminReason:     nil,
				LastUpdated:     time.Unix(0, 0).UTC(),
				UsageTier:       OrganizationUsageTierT1,
			},
		},
		{
			name: "usage tier t2",
			attrs: map[string][]string{
				OrganizationDisabledByAdminKey: {"false"},
				OrganizationBillingStatusKey:   {string(OrganizationBillingStatusOK)},
				OrganizationUsageTierKey:       {string(OrganizationUsageTierT2)},
			},
			expect: OrganizationStatus{
				DisabledByAdmin: false,
				BillingStatus:   OrganizationBillingStatusOK,
				LastUpdated:     time.Unix(0, 0).UTC(),
				UsageTier:       OrganizationUsageTierT2,
			},
		},
		{
			name: "deletion_requested disables org",
			attrs: map[string][]string{
				OrganizationDisabledByAdminKey: {"false"},
				OrganizationBillingStatusKey:   {string(OrganizationBillingStatusDeletionRequested)},
			},
			expect: OrganizationStatus{
				DisabledByAdmin: false,
				BillingStatus:   OrganizationBillingStatusDeletionRequested,
				LastUpdated:     time.Unix(0, 0).UTC(),
				UsageTier:       OrganizationUsageTierT1,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractStatus(tc.attrs)
			assert.Equal(t, tc.expect, got)
		})
	}
}

func TestCreateOrganizationRequiresUsageTier(t *testing.T) {
	t.Parallel()

	r := &restKC{}

	_, err := r.CreateOrganization(context.Background(), "xata", OrganizationCreate{Name: "Acme"})

	require.EqualError(t, err, "usage tier is required")
}

func TestCreateOrganizationValidatesBillingCollectionMethod(t *testing.T) {
	t.Parallel()

	testCases := map[string]struct {
		method  OrganizationBillingCollectionMethod
		wantErr string
	}{
		"missing": {
			wantErr: "billing collection method is required",
		},
		"unknown": {
			method:  OrganizationBillingCollectionMethodUnknown,
			wantErr: `unsupported billing collection method "unknown"`,
		},
		"unsupported": {
			method:  OrganizationBillingCollectionMethod("unsupported"),
			wantErr: `unsupported billing collection method "unsupported"`,
		},
		"marketplace method without marketplace": {
			method:  OrganizationBillingCollectionMethodMarketplace,
			wantErr: "marketplace billing collection method requires a marketplace organization",
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			r := &restKC{}
			_, err := r.CreateOrganization(context.Background(), "xata", OrganizationCreate{
				Name:                    "Acme",
				UsageTier:               OrganizationUsageTierT1,
				BillingCollectionMethod: tc.method,
			})
			require.EqualError(t, err, tc.wantErr)
		})
	}
}

func TestBuildCreateOrganizationPayload_UsageTier(t *testing.T) {
	t.Parallel()

	testCases := map[string]struct {
		params OrganizationCreate
		want   OrganizationUsageTier
	}{
		"normal organization uses t1": {
			params: OrganizationCreate{Name: "Acme", UsageTier: OrganizationUsageTierT1},
			want:   OrganizationUsageTierT1,
		},
		"aws marketplace organization uses t2": {
			params: OrganizationCreate{
				Name:      "Acme",
				UsageTier: OrganizationUsageTierT2,
				Marketplace: AWSMarketplace{
					CustomerID: "cust-1",
					ProductID:  "prod-1",
					AccountID:  "acct-1",
				},
			},
			want: OrganizationUsageTierT2,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			r := &restKC{}

			org := r.buildCreateOrganizationPayload("org_123", tc.params)

			require.NotNil(t, org.Attributes)
			require.Equal(t, string(tc.want), org.Attributes[OrganizationUsageTierKey][0])
		})
	}
}

func TestBuildCreateOrganizationPayload_BillingCollectionMethod(t *testing.T) {
	t.Parallel()

	testCases := map[string]OrganizationBillingCollectionMethod{
		"stripe payment method": OrganizationBillingCollectionMethodStripePaymentMethod,
		"marketplace":           OrganizationBillingCollectionMethodMarketplace,
		"bank transfer":         OrganizationBillingCollectionMethodBankTransfer,
	}

	for name, method := range testCases {
		t.Run(name, func(t *testing.T) {
			r := &restKC{}
			org := r.buildCreateOrganizationPayload("org_123", OrganizationCreate{
				Name:                    "Acme",
				BillingCollectionMethod: method,
			})

			assert.Equal(t, string(method), org.Attributes[OrganizationBillingCollectionMethodKey][0])
			assert.Equal(t, method, r.convertToOrganization(org).BillingCollectionMethod)
		})
	}
}

func TestUpdateOrganizationRejectsUnsupportedBillingCollectionMethod(t *testing.T) {
	t.Parallel()

	testCases := map[string]OrganizationBillingCollectionMethod{
		"unknown":     OrganizationBillingCollectionMethodUnknown,
		"unsupported": OrganizationBillingCollectionMethod("unsupported"),
	}

	for name, method := range testCases {
		t.Run(name, func(t *testing.T) {
			r := &restKC{}
			_, err := r.UpdateOrganization(context.Background(), "realm", "org_123", OrganizationUpdate{
				BillingCollectionMethod: &method,
			})
			require.EqualError(t, err, fmt.Sprintf("unsupported billing collection method %q", method))
		})
	}
}

func TestUpdateOrganizationIncludesDeletedOrganization(t *testing.T) {
	deletedAt := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
	updatedName := "Updated Acme"
	testCases := map[string]struct {
		update   OrganizationUpdate
		wantName string
		wantPuts int32
	}{
		"updates deleted organization": {
			update:   OrganizationUpdate{Name: &updatedName},
			wantName: updatedName,
			wantPuts: 1,
		},
		"returns deleted organization for no-op": {
			update:   OrganizationUpdate{},
			wantName: "Acme",
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			organization := KeycloakOrganization{
				ID:    "keycloak-id",
				Name:  "org_123",
				Alias: "org_123",
				Attributes: map[string][]string{
					OrganizationDisplayNameKey: {"Acme"},
					OrganizationDeletedAtKey:   {deletedAt.Format(time.RFC3339)},
				},
			}
			var putCount atomic.Int32

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if strings.HasSuffix(req.URL.Path, tokenEndpointSuffix) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"access_token":"test-token","expires_in":300,"token_type":"Bearer"}`))
					return
				}
				if req.Method == http.MethodPut {
					if err := json.NewDecoder(req.Body).Decode(&organization); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					putCount.Add(1)
					w.WriteHeader(http.StatusNoContent)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode([]KeycloakOrganization{organization})
			}))
			defer srv.Close()

			r := newTestRestKC(srv.URL)
			got, err := r.UpdateOrganization(context.Background(), "realm", "org_123", tc.update)

			require.NoError(t, err)
			assert.Equal(t, tc.wantName, got.Name)
			assert.Equal(t, &deletedAt, got.Status.DeletedAt)
			assert.Equal(t, []string{tc.wantName}, organization.Attributes[OrganizationDisplayNameKey])
			assert.Equal(t, []string{deletedAt.Format(time.RFC3339)}, organization.Attributes[OrganizationDeletedAtKey])
			assert.Equal(t, tc.wantPuts, putCount.Load())
		})
	}
}

func TestUpdateOrganizationBillingCollectionMethod(t *testing.T) {
	organization := KeycloakOrganization{
		ID:    "keycloak-id",
		Name:  "org_123",
		Alias: "org_123",
		Attributes: map[string][]string{
			OrganizationDisplayNameKey:             {"Acme"},
			OrganizationBillingCollectionMethodKey: {string(OrganizationBillingCollectionMethodBankTransfer)},
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, tokenEndpointSuffix) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"test-token","expires_in":300,"token_type":"Bearer"}`))
			return
		}
		if req.Method == http.MethodPut {
			if err := json.NewDecoder(req.Body).Decode(&organization); err != nil {
				t.Errorf("decode organization: %v", err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode([]KeycloakOrganization{organization}); err != nil {
			t.Errorf("encode organization: %v", err)
		}
	}))
	defer srv.Close()

	r := newTestRestKC(srv.URL)
	name := "Updated Acme"
	got, err := r.UpdateOrganization(context.Background(), "realm", "org_123", OrganizationUpdate{Name: &name})
	require.NoError(t, err)
	assert.Equal(t, OrganizationBillingCollectionMethodBankTransfer, got.BillingCollectionMethod)
	assert.Equal(t, string(OrganizationBillingCollectionMethodBankTransfer), organization.Attributes[OrganizationBillingCollectionMethodKey][0])

	method := OrganizationBillingCollectionMethodMarketplace
	_, err = r.UpdateOrganization(context.Background(), "realm", "org_123", OrganizationUpdate{BillingCollectionMethod: &method})
	require.EqualError(t, err, "marketplace billing collection method requires a marketplace organization")

	organization.Attributes[OrganizationMarketplaceKey] = []string{AWSMarketplaceProviderName}
	got, err = r.UpdateOrganization(context.Background(), "realm", "org_123", OrganizationUpdate{BillingCollectionMethod: &method})
	require.NoError(t, err)
	assert.Equal(t, OrganizationBillingCollectionMethodMarketplace, got.BillingCollectionMethod)
	assert.Equal(t, string(OrganizationBillingCollectionMethodMarketplace), organization.Attributes[OrganizationBillingCollectionMethodKey][0])

	method = OrganizationBillingCollectionMethodStripePaymentMethod
	got, err = r.UpdateOrganization(context.Background(), "realm", "org_123", OrganizationUpdate{BillingCollectionMethod: &method})
	require.NoError(t, err)
	assert.Equal(t, OrganizationBillingCollectionMethodStripePaymentMethod, got.BillingCollectionMethod)
	assert.Equal(t, string(OrganizationBillingCollectionMethodStripePaymentMethod), organization.Attributes[OrganizationBillingCollectionMethodKey][0])
}

func TestUpdateOrganizationForceBillingStatusOk(t *testing.T) {
	testCases := map[string]bool{"enable": true, "disable": false}
	for name, want := range testCases {
		t.Run(name, func(t *testing.T) {
			organization := KeycloakOrganization{
				ID: "keycloak-id", Name: "org_123", Alias: "org_123",
				Attributes: map[string][]string{OrganizationForceBillingStatusOkKey: {strconv.FormatBool(!want)}},
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if strings.HasSuffix(req.URL.Path, tokenEndpointSuffix) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"access_token":"test-token","expires_in":300,"token_type":"Bearer"}`))
					return
				}
				if req.Method == http.MethodPut {
					if err := json.NewDecoder(req.Body).Decode(&organization); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					w.WriteHeader(http.StatusNoContent)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode([]KeycloakOrganization{organization})
			}))
			defer srv.Close()

			got, err := newTestRestKC(srv.URL).UpdateOrganization(t.Context(), "realm", "org_123", OrganizationUpdate{ForceBillingStatusOk: &want})

			require.NoError(t, err)
			require.Equal(t, want, got.ForceBillingStatusOk)
			require.Equal(t, []string{strconv.FormatBool(want)}, organization.Attributes[OrganizationForceBillingStatusOkKey])
		})
	}
}

func TestOrganizationWritesKeepEnabled(t *testing.T) {
	rename := func(r *restKC) error {
		name := "Renamed"
		_, err := r.UpdateOrganization(context.Background(), "xata", "abc123", OrganizationUpdate{Name: &name})
		return err
	}
	deleteOrganization := func(r *restKC) error {
		return r.DeleteOrganization(context.Background(), "xata", "abc123")
	}

	tests := map[string]struct {
		enabled string
		write   func(r *restKC) error
		want    any
	}{
		"rename keeps a disabled organization disabled": {
			enabled: "false",
			write:   rename,
			want:    false,
		},
		"deletion keeps a disabled organization disabled": {
			enabled: "false",
			write:   deleteOrganization,
			want:    false,
		},
		"rename keeps an enabled organization enabled": {
			enabled: "true",
			write:   rename,
			want:    true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			bodies := make(chan map[string]any, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch {
				case strings.HasSuffix(req.URL.Path, tokenEndpointSuffix):
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"access_token":"test-token","expires_in":300,"token_type":"Bearer"}`))
				case req.Method == http.MethodPut:
					var body map[string]any
					if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					bodies <- body
					w.WriteHeader(http.StatusNoContent)
				default:
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`[{"id":"internal-1","name":"abc123","alias":"abc123","enabled":` + tt.enabled +
						`,"attributes":{"displayName":["Acme"]}}]`))
				}
			}))
			defer srv.Close()

			require.NoError(t, tt.write(newTestRestKC(srv.URL)))

			require.Len(t, bodies, 1)
			got := <-bodies
			require.Equal(t, tt.want, got["enabled"])
		})
	}
}

func TestConvertToOrganization_AWSMarketplace(t *testing.T) {
	t.Parallel()

	r := &restKC{}
	org := r.buildCreateOrganizationPayload("org_123", OrganizationCreate{
		Name:          "Acme",
		UsageTier:     OrganizationUsageTierT2,
		BillingStatus: OrganizationBillingStatusOK,
		BillingReason: "Organization enabled with marketplace billing",
		Marketplace: AWSMarketplace{
			CustomerID: "cust-1",
			ProductID:  "prod-1",
			AccountID:  "acct-1",
		},
	})

	converted := r.convertToOrganization(org)

	require.NotNil(t, converted.Marketplace)
	require.NotNil(t, converted.AWSMarketplace)
	assert.Equal(t, OrganizationMarketplaceProviderAWS, *converted.Marketplace)
	assert.Equal(t, "cust-1", converted.AWSMarketplace.CustomerID)
	assert.Equal(t, "prod-1", converted.AWSMarketplace.ProductID)
	assert.Equal(t, "acct-1", converted.AWSMarketplace.AccountID)
	assert.Equal(t, OrganizationBillingStatusOK, converted.Status.BillingStatus)
	assert.Equal(t, OrganizationStateEnabled, converted.Status.EffectiveState())
}

func TestConvertToOrganization_VercelMarketplace(t *testing.T) {
	t.Parallel()

	r := &restKC{}
	org := r.buildCreateOrganizationPayload("org_456", OrganizationCreate{
		Name:          "Acme",
		UsageTier:     OrganizationUsageTierT2,
		BillingStatus: OrganizationBillingStatusOK,
		BillingReason: "Organization enabled with marketplace billing",
		Marketplace: VercelMarketplace{
			InstallationID: "icfg_1",
			AccountID:      "acc_1",
			Email:          "ops@acme.example",
		},
	})

	// The attribute keys are the on-the-wire contract with Keycloak; assert
	// them explicitly so a rename can't silently break round-tripping.
	assert.Equal(t, VercelMarketplaceProviderName, org.Attributes[OrganizationMarketplaceKey][0])
	assert.Equal(t, "icfg_1", org.Attributes[OrganizationVercelInstallationIDKey][0])
	assert.Equal(t, "acc_1", org.Attributes[OrganizationVercelAccountIDKey][0])
	assert.Equal(t, "ops@acme.example", org.Attributes[OrganizationVercelAccountEmailKey][0])

	converted := r.convertToOrganization(org)

	require.NotNil(t, converted.Marketplace)
	require.NotNil(t, converted.VercelMarketplace)
	assert.Equal(t, OrganizationMarketplaceProviderVercel, *converted.Marketplace)
	assert.Equal(t, "icfg_1", converted.VercelMarketplace.InstallationID)
	assert.Equal(t, "acc_1", converted.VercelMarketplace.AccountID)
	assert.Equal(t, "ops@acme.example", converted.VercelMarketplace.Email)
	assert.Equal(t, OrganizationBillingStatusOK, converted.Status.BillingStatus)
	assert.Equal(t, OrganizationStateEnabled, converted.Status.EffectiveState())
}

func TestBuildCreateOrganizationPayload_BillingStatus(t *testing.T) {
	t.Parallel()

	fixedID := "org_123"

	t.Run("no_payment_method", func(t *testing.T) {
		r := &restKC{}

		org := r.buildCreateOrganizationPayload(fixedID, OrganizationCreate{
			Name:          "Acme",
			UsageTier:     OrganizationUsageTierT1,
			BillingStatus: OrganizationBillingStatusNoPaymentMethod,
			BillingReason: "Organization created, no payment method set",
		})

		require.NotNil(t, org.Attributes)
		assert.Equal(t, string(OrganizationBillingStatusNoPaymentMethod), org.Attributes[OrganizationBillingStatusKey][0])
		assert.Equal(t, "Organization created, no payment method set", org.Attributes[OrganizationBillingReasonKey][0])

		// sanity checks
		assert.Equal(t, "Acme", org.Attributes["displayName"][0])
		assert.Equal(t, "false", org.Attributes[OrganizationDisabledByAdminKey][0])
		assert.Equal(t, fixedID, org.Name)
		assert.Equal(t, fixedID, org.Alias)

		lu := org.Attributes[OrganizationLastUpdatedKey][0]
		_, err := time.Parse(time.RFC3339, lu)
		assert.NoError(t, err)

		converted := r.convertToOrganization(org)
		assert.Equal(t, fixedID, converted.ID)
		assert.Equal(t, "Acme", converted.Name)
		assert.Equal(t, OrganizationBillingStatusNoPaymentMethod, converted.Status.BillingStatus)
		assert.Equal(t, OrganizationStateDisabled, converted.Status.EffectiveState())
		assert.Equal(t, OrganizationUsageTierT1, converted.Status.UsageTier)
		assert.False(t, converted.Status.LastUpdated.IsZero())
		require.NotNil(t, converted.Status.CreatedAt)
		assert.False(t, converted.Status.CreatedAt.IsZero())
	})

	t.Run("ok", func(t *testing.T) {
		r := &restKC{}

		org := r.buildCreateOrganizationPayload(fixedID, OrganizationCreate{
			Name:          "Acme",
			UsageTier:     OrganizationUsageTierT1,
			BillingStatus: OrganizationBillingStatusOK,
			BillingReason: "Organization enabled by default since billing is not required",
		})

		require.NotNil(t, org.Attributes)
		assert.Equal(t, string(OrganizationBillingStatusOK), org.Attributes[OrganizationBillingStatusKey][0])
		assert.Equal(t, "Organization enabled by default since billing is not required", org.Attributes[OrganizationBillingReasonKey][0])

		lu := org.Attributes[OrganizationLastUpdatedKey][0]
		_, err := time.Parse(time.RFC3339, lu)
		assert.NoError(t, err)

		converted := r.convertToOrganization(org)
		assert.Equal(t, fixedID, converted.ID)
		assert.Equal(t, "Acme", converted.Name)
		assert.Equal(t, OrganizationBillingStatusOK, converted.Status.BillingStatus)
		assert.Equal(t, OrganizationStateEnabled, converted.Status.EffectiveState())
		assert.Equal(t, OrganizationUsageTierT1, converted.Status.UsageTier)
		assert.False(t, converted.Status.LastUpdated.IsZero())
		require.NotNil(t, converted.Status.CreatedAt)
		assert.False(t, converted.Status.CreatedAt.IsZero())
	})
}

func TestGetIdentityProviderToken(t *testing.T) {
	tests := map[string]struct {
		status      int
		body        string
		wantToken   string
		wantErr     error
		wantErrText string
	}{
		"json response": {
			status:    http.StatusOK,
			body:      `{"access_token":"gh-user-token","token_type":"bearer","scope":""}`,
			wantToken: "gh-user-token",
		},
		"form encoded response": {
			status:    http.StatusOK,
			body:      `access_token=gh-user-token&scope=&token_type=bearer`,
			wantToken: "gh-user-token",
		},
		"missing access token": {
			status:      http.StatusOK,
			body:        `{"token_type":"bearer"}`,
			wantErrText: "no access_token in response",
		},
		"identity not linked": {
			status:  http.StatusBadRequest,
			body:    `{"errorMessage":"Identity Provider [github] does not exist or is not linked."}`,
			wantErr: ErrIdentityProviderNotLinked{Provider: "github"},
		},
		"no stored token": {
			status:  http.StatusNotFound,
			wantErr: ErrIdentityProviderNotLinked{Provider: "github"},
		},
		"missing broker read-token role": {
			status:  http.StatusForbidden,
			wantErr: ErrIdentityProviderTokenForbidden{Provider: "github"},
		},
		"server error": {
			status:      http.StatusInternalServerError,
			wantErrText: "status 500",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var gotPath, gotAuth string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				gotPath = req.URL.Path
				gotAuth = req.Header.Get("Authorization")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			r := newTestRestKC(srv.URL)

			got, err := r.GetIdentityProviderToken(context.Background(), "test-realm", "github", "user-token")

			assert.Equal(t, "/realms/test-realm/broker/github/token", gotPath)
			assert.Equal(t, "Bearer user-token", gotAuth, "request must use the user's token, not the admin token")

			switch {
			case tc.wantErr != nil:
				require.ErrorIs(t, err, tc.wantErr)
			case tc.wantErrText != "":
				require.ErrorContains(t, err, tc.wantErrText)
			default:
				require.NoError(t, err)
				assert.Equal(t, tc.wantToken, got)
			}
		})
	}
}

func TestInvitationOperations(t *testing.T) {
	const invitationPath = "/admin/realms/test-realm/organizations/internal-1/invitations/"

	tests := map[string]struct {
		status     int
		body       string
		wantMethod string
		wantPath   string
		run        func(t *testing.T, kc KeyCloak)
	}{
		"get returns the invitation": {
			status:     http.StatusOK,
			body:       `{"id":"inv-1","organizationId":"internal-1","email":"a@b.com","status":"PENDING"}`,
			wantMethod: http.MethodGet,
			wantPath:   invitationPath + "inv-1",
			run: func(t *testing.T, kc KeyCloak) {
				invitation, err := kc.GetInvitation(context.Background(), "test-realm", "org-alias", "inv-1")
				require.NoError(t, err)
				assert.Equal(t, "inv-1", invitation.ID)
				assert.Equal(t, "a@b.com", invitation.Email)
			},
		},
		"get maps 404 to ErrInvitationNotFound": {
			status:     http.StatusNotFound,
			wantMethod: http.MethodGet,
			wantPath:   invitationPath + "missing",
			run: func(t *testing.T, kc KeyCloak) {
				_, err := kc.GetInvitation(context.Background(), "test-realm", "org-alias", "missing")
				require.ErrorIs(t, err, ErrInvitationNotFound{ID: "missing"})
			},
		},
		"resend succeeds": {
			status:     http.StatusNoContent,
			wantMethod: http.MethodPost,
			wantPath:   invitationPath + "inv-1/resend",
			run: func(t *testing.T, kc KeyCloak) {
				require.NoError(t, kc.ResendInvitation(context.Background(), "test-realm", "org-alias", "inv-1"))
			},
		},
		"resend maps 404 to ErrInvitationNotFound": {
			status:     http.StatusNotFound,
			wantMethod: http.MethodPost,
			wantPath:   invitationPath + "missing/resend",
			run: func(t *testing.T, kc KeyCloak) {
				err := kc.ResendInvitation(context.Background(), "test-realm", "org-alias", "missing")
				require.ErrorIs(t, err, ErrInvitationNotFound{ID: "missing"})
			},
		},
		"delete succeeds": {
			status:     http.StatusNoContent,
			wantMethod: http.MethodDelete,
			wantPath:   invitationPath + "inv-1",
			run: func(t *testing.T, kc KeyCloak) {
				require.NoError(t, kc.DeleteInvitation(context.Background(), "test-realm", "org-alias", "inv-1"))
			},
		},
		"delete is idempotent on 404": {
			status:     http.StatusNotFound,
			wantMethod: http.MethodDelete,
			wantPath:   invitationPath + "already-deleted",
			run: func(t *testing.T, kc KeyCloak) {
				require.NoError(t, kc.DeleteInvitation(context.Background(), "test-realm", "org-alias", "already-deleted"))
			},
		},
		"delete surfaces other errors": {
			status:     http.StatusInternalServerError,
			wantMethod: http.MethodDelete,
			wantPath:   invitationPath + "inv-1",
			run: func(t *testing.T, kc KeyCloak) {
				err := kc.DeleteInvitation(context.Background(), "test-realm", "org-alias", "inv-1")
				require.ErrorContains(t, err, "unexpected status code: 500")
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var gotMethod, gotPath string
			srv := orgAdminTestServer(t, func(w http.ResponseWriter, req *http.Request) {
				gotMethod, gotPath = req.Method, req.URL.Path
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			defer srv.Close()

			tc.run(t, newTestRestKC(srv.URL))

			assert.Equal(t, tc.wantMethod, gotMethod)
			assert.Equal(t, tc.wantPath, gotPath)
		})
	}
}

type memberPageRequest struct {
	path, first, max string
}

func honourPaging(ids []string, first, limit int) (int, []string) {
	return http.StatusOK, ids[min(first, len(ids)):min(first+limit, len(ids))]
}

func TestListMembersPaging(t *testing.T) {
	targets := map[string]struct {
		path string
		list func(kc KeyCloak) ([]OrganizationMember, error)
	}{
		"organization members": {
			path: "/admin/realms/test-realm/organizations/internal-1/members",
			list: func(kc KeyCloak) ([]OrganizationMember, error) {
				return kc.ListMembers(context.Background(), "test-realm", "org-alias")
			},
		},
		"group members": {
			path: "/admin/realms/test-realm/organizations/internal-1/groups/g1/members",
			list: func(kc KeyCloak) ([]OrganizationMember, error) {
				return kc.ListGroupMembers(context.Background(), "test-realm", "org-alias", "g1")
			},
		},
	}

	everyPage := make([]int, maxMemberPages)
	for i := range everyPage {
		everyPage[i] = i * memberPageSize
	}

	tests := map[string]struct {
		total      int
		serve      func(ids []string, first, limit int) (int, []string)
		wantCount  int
		wantFirsts []int
		wantErr    bool
	}{
		"no members":       {total: 0, serve: honourPaging, wantCount: 0, wantFirsts: []int{0}},
		"one short page":   {total: 99, serve: honourPaging, wantCount: 99, wantFirsts: []int{0}},
		"exactly one page": {total: 100, serve: honourPaging, wantCount: 100, wantFirsts: []int{0, 100}},
		"one past a page":  {total: 101, serve: honourPaging, wantCount: 101, wantFirsts: []int{0, 100}},
		"several pages":    {total: 250, serve: honourPaging, wantCount: 250, wantFirsts: []int{0, 100, 200}},
		"error on page two": {
			total: 250,
			serve: func(ids []string, first, limit int) (int, []string) {
				if first > 0 {
					return http.StatusInternalServerError, nil
				}
				return honourPaging(ids, first, limit)
			},
			wantFirsts: []int{0, 100},
			wantErr:    true,
		},
		"a server ignoring first": {
			total: 250,
			serve: func(ids []string, _, limit int) (int, []string) {
				return honourPaging(ids, 0, limit)
			},
			wantFirsts: everyPage,
			wantErr:    true,
		},
		"a member repeated across pages": {
			total: 150,
			serve: func(ids []string, first, limit int) (int, []string) {
				if first > 0 {
					first--
				}
				return honourPaging(ids, first, limit)
			},
			wantCount:  150,
			wantFirsts: []int{0, 100},
		},
	}

	for targetName, target := range targets {
		for name, tt := range tests {
			t.Run(targetName+"/"+name, func(t *testing.T) {
				ids := make([]string, tt.total)
				for i := range ids {
					ids[i] = fmt.Sprintf("user-%d", i)
				}

				var mu sync.Mutex
				var got []memberPageRequest
				srv := orgAdminTestServer(t, func(w http.ResponseWriter, req *http.Request) {
					query := req.URL.Query()
					mu.Lock()
					got = append(got, memberPageRequest{path: req.URL.Path, first: query.Get("first"), max: query.Get("max")})
					mu.Unlock()

					first, firstErr := strconv.Atoi(query.Get("first"))
					limit, limitErr := strconv.Atoi(query.Get("max"))
					if firstErr != nil || limitErr != nil {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					status, page := tt.serve(ids, first, limit)
					if status != http.StatusOK {
						w.WriteHeader(status)
						return
					}
					users := make([]User, len(page))
					for i, id := range page {
						users[i] = User{ID: id}
					}
					_ = json.NewEncoder(w).Encode(users)
				})
				defer srv.Close()

				members, err := target.list(newTestRestKC(srv.URL))

				want := make([]memberPageRequest, len(tt.wantFirsts))
				for i, first := range tt.wantFirsts {
					want[i] = memberPageRequest{path: target.path, first: strconv.Itoa(first), max: "100"}
				}
				mu.Lock()
				require.Equal(t, want, got)
				mu.Unlock()

				if tt.wantErr {
					require.Error(t, err)
					require.Nil(t, members)
					return
				}
				require.NoError(t, err)
				require.Len(t, members, tt.wantCount)
				unique := map[string]struct{}{}
				for _, m := range members {
					unique[m.ID] = struct{}{}
				}
				require.Len(t, unique, tt.wantCount)
			})
		}
	}
}

func TestListAllOrganizations(t *testing.T) {
	type pageRequest struct {
		path, q, brief, first, max string
	}
	tests := map[string]struct {
		total       int
		deletedAt   map[int]string
		status      int
		ignoreFirst bool
		wantFirsts  []string
		wantCount   int
		wantErr     bool
	}{
		"no organizations": {wantFirsts: []string{"0"}},
		"deleted organizations are skipped across pages": {
			total:      250,
			deletedAt:  map[int]string{3: "2026-01-01T00:00:00Z", 210: "2026-01-01T00:00:00Z", 5: ""},
			wantFirsts: []string{"0", "200"},
			wantCount:  248,
		},
		"an error status fails": {
			total:      10,
			status:     http.StatusInternalServerError,
			wantFirsts: []string{"0"},
			wantErr:    true,
		},
		"a server ignoring first fails instead of looping": {
			total:       250,
			ignoreFirst: true,
			wantFirsts:  []string{"0", "200"},
			wantErr:     true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			orgs := make([]KeycloakOrganization, tt.total)
			for i := range orgs {
				orgs[i] = KeycloakOrganization{Alias: fmt.Sprintf("org-%d", i)}
				if deletedAt, ok := tt.deletedAt[i]; ok {
					orgs[i].Attributes = map[string][]string{OrganizationDeletedAtKey: {deletedAt}}
				}
			}

			var mu sync.Mutex
			var got []pageRequest
			srv := orgAdminTestServer(t, func(w http.ResponseWriter, req *http.Request) {
				query := req.URL.Query()
				mu.Lock()
				got = append(got, pageRequest{
					path: req.URL.Path, q: query.Get("q"), brief: query.Get("briefRepresentation"),
					first: query.Get("first"), max: query.Get("max"),
				})
				mu.Unlock()

				if tt.status != 0 {
					w.WriteHeader(tt.status)
					return
				}
				first, _ := strconv.Atoi(query.Get("first"))
				limit, _ := strconv.Atoi(query.Get("max"))
				if tt.ignoreFirst {
					first = 0
				}
				_ = json.NewEncoder(w).Encode(orgs[min(first, len(orgs)):min(first+limit, len(orgs))])
			})
			defer srv.Close()

			result, err := newTestRestKC(srv.URL).ListAllOrganizations(context.Background(), "test-realm")

			want := make([]pageRequest, len(tt.wantFirsts))
			for i, first := range tt.wantFirsts {
				want[i] = pageRequest{path: "/admin/realms/test-realm/organizations", brief: "false", first: first, max: "200"}
			}
			mu.Lock()
			require.Equal(t, want, got)
			mu.Unlock()

			if tt.wantErr {
				require.Error(t, err)
				require.Nil(t, result)
				return
			}
			require.NoError(t, err)
			require.Len(t, result, tt.wantCount)
			ids := make([]string, len(result))
			for i, org := range result {
				ids[i] = org.ID
			}
			for i, deletedAt := range tt.deletedAt {
				alias := fmt.Sprintf("org-%d", i)
				if deletedAt == "" {
					require.Contains(t, ids, alias)
					continue
				}
				require.NotContains(t, ids, alias)
			}
		})
	}
}

func TestCreateInvitationBindsFrontendClient(t *testing.T) {
	var gotClientID, gotFormClientID, gotEmail string
	srv := orgAdminTestServer(t, func(w http.ResponseWriter, req *http.Request) {
		require.NoError(t, req.ParseForm())
		gotClientID = req.URL.Query().Get("client_id")
		gotFormClientID = req.PostForm.Get("client_id")
		gotEmail = req.PostForm.Get("email")
		w.WriteHeader(http.StatusNoContent)
	})
	defer srv.Close()
	r := newTestRestKC(srv.URL)
	r.authConfig.FrontendClientID = "frontend"

	err := r.CreateInvitation(context.Background(), "test-realm", "org-alias", "a@b.com")

	require.NoError(t, err)
	assert.Equal(t, "frontend", gotClientID)
	assert.Empty(t, gotFormClientID)
	assert.Equal(t, "a@b.com", gotEmail)
}
