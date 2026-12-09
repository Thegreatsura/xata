package resources_test

import (
	"testing"

	eksv1alpha1 "github.com/aws-controllers-k8s/eks-controller/apis/v1alpha1"
	"github.com/stretchr/testify/require"

	"xata/services/branching-replica-operator/api/v1alpha1"
	"xata/services/branching-replica-operator/pkg/reconciler/resources"
)

func TestSetPodIdentityAssociationSpec(t *testing.T) {
	t.Parallel()

	cfg := resources.PodIdentityConfig{
		ClusterName:   "test-cluster",
		RoleARN:       "arn:aws:iam::111111111111:role/test-replicas",
		TargetRoleARN: "arn:aws:iam::222222222222:role/test-archive-reader",
	}

	tests := map[string]struct {
		spec eksv1alpha1.PodIdentityAssociationSpec
		want eksv1alpha1.PodIdentityAssociationSpec
	}{
		"empty spec": {
			spec: eksv1alpha1.PodIdentityAssociationSpec{},
			want: eksv1alpha1.PodIdentityAssociationSpec{
				ClusterName:    new("test-cluster"),
				Namespace:      new("test-namespace"),
				ServiceAccount: new("test-replica"),
				RoleARN:        new("arn:aws:iam::111111111111:role/test-replicas"),
				TargetRoleARN:  new("arn:aws:iam::222222222222:role/test-archive-reader"),
			},
		},
		"fields set by ACK are kept": {
			spec: eksv1alpha1.PodIdentityAssociationSpec{
				DisableSessionTags: new(false),
			},
			want: eksv1alpha1.PodIdentityAssociationSpec{
				ClusterName:        new("test-cluster"),
				Namespace:          new("test-namespace"),
				ServiceAccount:     new("test-replica"),
				RoleARN:            new("arn:aws:iam::111111111111:role/test-replicas"),
				TargetRoleARN:      new("arn:aws:iam::222222222222:role/test-archive-reader"),
				DisableSessionTags: new(false),
			},
		},
		"stale values are replaced": {
			spec: eksv1alpha1.PodIdentityAssociationSpec{
				ClusterName:   new("old-cluster"),
				RoleARN:       new("arn:aws:iam::111111111111:role/old-replicas"),
				TargetRoleARN: new("arn:aws:iam::222222222222:role/old-archive-reader"),
			},
			want: eksv1alpha1.PodIdentityAssociationSpec{
				ClusterName:    new("test-cluster"),
				Namespace:      new("test-namespace"),
				ServiceAccount: new("test-replica"),
				RoleARN:        new("arn:aws:iam::111111111111:role/test-replicas"),
				TargetRoleARN:  new("arn:aws:iam::222222222222:role/test-archive-reader"),
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			replica := &v1alpha1.BranchingReplica{
				Name:      "test-replica",
				Namespace: "test-namespace",
			}

			got := tt.spec
			resources.SetPodIdentityAssociationSpec(&got, replica, cfg)

			require.Equal(t, tt.want, got)
		})
	}
}
