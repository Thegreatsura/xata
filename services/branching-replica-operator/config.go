package branchingreplicaoperator

import (
	"errors"
	"slices"
	"time"

	"xata/internal/envcfg"
	"xata/services/branching-replica-operator/pkg/reconciler/resources"
)

type Config struct {
	ReplicasNamespace string                     `env:"XATA_BRANCHING_REPLICAS_NAMESPACE" env-default:"xata-branching-replicas" env-description:"namespace the operator watches for BranchingReplica resources and creates managed resources in"`
	Tolerations       envcfg.TolerationListField `env:"XATA_CLUSTERS_TOLERATIONS" env-default:"xata.io/workload=dataplane:NoSchedule" env-description:"tolerations for cluster pods in the format key=value:effect"`
	ImagePullSecrets  []string                   `env:"XATA_IMAGE_SECRETS" env-default:"ghcr-secret" env-description:"image pull secrets for private PostgreSQL images"`

	EKSClusterName           string        `env:"XATA_BRANCHING_REPLICAS_EKS_CLUSTER_NAME" env-description:"name of the EKS cluster the operator runs in; set with both pod identity role ARNs to give each replica an EKS Pod Identity association"`
	PodIdentityRoleARN       string        `env:"XATA_BRANCHING_REPLICAS_POD_IDENTITY_ROLE_ARN" env-description:"IAM role in the cluster's account that EKS Pod Identity assumes first for replica pods"`
	PodIdentityTargetRoleARN string        `env:"XATA_BRANCHING_REPLICAS_POD_IDENTITY_TARGET_ROLE_ARN" env-description:"IAM role in the account that owns the archive buckets, whose credentials replica pods receive"`
	EmptyCredentialsSecret   string        `env:"XATA_BRANCHING_REPLICAS_EMPTY_CREDENTIALS_SECRET" env-description:"Secret in the replicas namespace with empty AWS access key values, used for replicas that set no archive credentials"`
	PodIdentitySettlePeriod  time.Duration `env:"XATA_BRANCHING_REPLICAS_POD_IDENTITY_SETTLE_PERIOD" env-default:"5s" env-description:"how long to wait after an EKS Pod Identity association last changed before relying on it"`
}

// validate checks that the pod identity settings are all set or all unset
func (c Config) validate() error {
	settings := []string{
		c.EKSClusterName,
		c.PodIdentityRoleARN,
		c.PodIdentityTargetRoleARN,
		c.EmptyCredentialsSecret,
	}

	anyUnset := slices.Contains(settings, "")
	anySet := slices.ContainsFunc(settings, func(s string) bool { return s != "" })

	if anySet && anyUnset {
		return errors.New("pod identity: EKS cluster name, role ARN, target role ARN and empty credentials secret must be set together")
	}

	return nil
}

// podIdentity returns the pod identity settings for the reconciler, or nil if
// pod identity is not configured
func (c Config) podIdentity() *resources.PodIdentityConfig {
	if c.EKSClusterName == "" {
		return nil
	}

	return &resources.PodIdentityConfig{
		ClusterName:            c.EKSClusterName,
		RoleARN:                c.PodIdentityRoleARN,
		TargetRoleARN:          c.PodIdentityTargetRoleARN,
		EmptyCredentialsSecret: c.EmptyCredentialsSecret,
		SettlePeriod:           c.PodIdentitySettlePeriod,
	}
}
