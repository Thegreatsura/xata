package resources

import (
	"time"

	eksv1alpha1 "github.com/aws-controllers-k8s/eks-controller/apis/v1alpha1"

	"xata/services/branching-replica-operator/api/v1alpha1"
)

// PodIdentityConfig defines the EKS cluster and the IAM roles of the EKS Pod
// Identity association that each BranchingReplica gets
type PodIdentityConfig struct {
	ClusterName   string
	RoleARN       string
	TargetRoleARN string

	// EmptyCredentialsSecret is the name of a Secret with empty AWS access
	// key values, for BranchingReplicas that set no credentials
	EmptyCredentialsSecret string

	// SettlePeriod is how long to wait after the association last changed in
	// EKS before relying on it
	SettlePeriod time.Duration
}

// SetPodIdentityAssociationSpec sets the fields of the PodIdentityAssociation
// spec that the operator owns. Fields that ACK sets on the spec are left as
// they are.
func SetPodIdentityAssociationSpec(spec *eksv1alpha1.PodIdentityAssociationSpec, replica *v1alpha1.BranchingReplica, cfg PodIdentityConfig) {
	spec.ClusterName = new(cfg.ClusterName)
	spec.Namespace = new(replica.Namespace)
	spec.ServiceAccount = new(replica.Name)
	spec.RoleARN = new(cfg.RoleARN)
	spec.TargetRoleARN = new(cfg.TargetRoleARN)
}
