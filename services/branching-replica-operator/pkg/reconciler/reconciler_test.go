package reconciler_test

import (
	"context"
	"testing"

	eksv1alpha1 "github.com/aws-controllers-k8s/eks-controller/apis/v1alpha1"
	"github.com/stretchr/testify/require"
	walgv1beta1 "github.com/wal-g/cnpg-plugin-wal-g/api/v1beta1"
	apiv1 "github.com/xataio/xata-cnpg/api/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"xata/internal/envtestutil"
	"xata/services/branching-replica-operator/api/v1alpha1"
	"xata/services/branching-replica-operator/pkg/reconciler/resources"
)

func TestResourceCreation(t *testing.T) {
	t.Parallel()

	t.Run("backup config and cluster are created for a branching replica", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()

		withBranchingReplica(ctx, t, baseReplicaSpec(), func(t *testing.T, replica *v1alpha1.BranchingReplica) {
			// Expect the BackupConfig to be created with the name of the
			// BranchingReplica
			var backupConfig walgv1beta1.BackupConfig
			envtestutil.RequireEventuallyNoErr(t, func() error {
				return getK8SObject(ctx, replica.Name, &backupConfig)
			})

			// Expect the BackupConfig to be owned by the BranchingReplica
			requireControlledBy(t, &backupConfig, replica)
			require.Equal(t, replica.Name, backupConfig.Labels["xata.io/branching-replica"])

			// Expect the BackupConfig to describe the source's archive
			require.Equal(t, resources.BackupConfigSpec(replica, &testPodIdentity).Storage, backupConfig.Spec.Storage)
			require.True(t, backupConfig.Spec.Retention.IgnoreForBackupConfigDeletion)

			// Expect the Cluster to be created with the name of the
			// BranchingReplica
			var cluster apiv1.Cluster
			envtestutil.RequireEventuallyNoErr(t, func() error {
				return getK8SObject(ctx, replica.Name, &cluster)
			})

			// Expect the Cluster to be owned by the BranchingReplica
			requireControlledBy(t, &cluster, replica)
			require.Equal(t, replica.Name, cluster.Labels["xata.io/branching-replica"])
			require.Equal(t, "enabled", cluster.Annotations["cnpg.io/skipWalArchiving"])

			// Expect the Cluster to be a replica cluster that uses the
			// BackupConfig
			require.Equal(t, testImage, cluster.Spec.ImageName)
			require.NotNil(t, cluster.Spec.ReplicaCluster)
			require.NotNil(t, cluster.Spec.ReplicaCluster.Enabled)
			require.True(t, *cluster.Spec.ReplicaCluster.Enabled)
			require.Len(t, cluster.Spec.Plugins, 1)
			require.Equal(t, replica.Name, cluster.Spec.Plugins[0].Parameters["backupConfig"])

			// Expect the Cluster to carry the reconciler's tolerations and
			// image pull secrets
			require.Equal(t, testTolerations, cluster.Spec.Affinity.Tolerations)
			require.Equal(t,
				[]apiv1.LocalObjectReference{{Name: testImagePullSecret}},
				cluster.Spec.ImagePullSecrets)
		})
	})

	t.Run("backup config of a branching replica without credentials uses the empty credentials secret", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()

		// Leave the credentials out of the BranchingReplica
		spec := baseReplicaSpec()
		spec.Source.S3.AccessKeyIDRef = nil
		spec.Source.S3.AccessKeySecretRef = nil

		withBranchingReplica(ctx, t, spec, func(t *testing.T, replica *v1alpha1.BranchingReplica) {
			// Expect the BackupConfig to be created
			var backupConfig walgv1beta1.BackupConfig
			envtestutil.RequireEventuallyNoErr(t, func() error {
				return getK8SObject(ctx, replica.Name, &backupConfig)
			})

			// Expect the BackupConfig to reference the reconciler's empty
			// credentials Secret
			require.Equal(t, &corev1.SecretKeySelector{
				Name: testPodIdentity.EmptyCredentialsSecret,
				Key:  "AWS_ACCESS_KEY_ID",
			}, backupConfig.Spec.Storage.S3.AccessKeyIDRef)
			require.Equal(t, &corev1.SecretKeySelector{
				Name: testPodIdentity.EmptyCredentialsSecret,
				Key:  "AWS_SECRET_ACCESS_KEY",
			}, backupConfig.Spec.Storage.S3.AccessKeySecretRef)
		})
	})

	t.Run("pod identity association is created for a branching replica", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()

		withBranchingReplica(ctx, t, baseReplicaSpec(), func(t *testing.T, replica *v1alpha1.BranchingReplica) {
			// Expect the PodIdentityAssociation to be created with the name of the
			// BranchingReplica
			var association eksv1alpha1.PodIdentityAssociation
			envtestutil.RequireEventuallyNoErr(t, func() error {
				return getK8SObject(ctx, replica.Name, &association)
			})

			// Expect the PodIdentityAssociation to be owned by the
			// BranchingReplica
			requireControlledBy(t, &association, replica)
			require.Equal(t, replica.Name, association.Labels["xata.io/branching-replica"])

			// Expect the association to be for the ServiceAccount of the
			// Cluster, with the reconciler's EKS cluster and roles
			require.Equal(t, eksv1alpha1.PodIdentityAssociationSpec{
				ClusterName:    new(testPodIdentity.ClusterName),
				Namespace:      new(TestNamespace),
				ServiceAccount: new(replica.Name),
				RoleARN:        new(testPodIdentity.RoleARN),
				TargetRoleARN:  new(testPodIdentity.TargetRoleARN),
			}, association.Spec)
		})
	})

	t.Run("cluster is created once the pod identity association is synced", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()

		withUnsyncedBranchingReplica(ctx, t, baseReplicaSpec(), func(t *testing.T, replica *v1alpha1.BranchingReplica) {
			// Expect the Ready condition of the BranchingReplica to be False,
			// awaiting the PodIdentityAssociation
			envtestutil.RequireEventuallyTrue(t, func() bool {
				err := getK8SObject(ctx, replica.Name, replica)
				if err != nil {
					return false
				}
				c := meta.FindStatusCondition(replica.Status.Conditions, v1alpha1.BranchingReplicaReadyConditionType)
				if c == nil {
					return false
				}
				return c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.AwaitingPodIdentityAssociationReason
			})

			// Expect no error to be recorded, as awaiting the PodIdentityAssociation
			// is not a failure
			require.Empty(t, replica.Status.LastError)

			// Expect the Cluster not to be created yet
			var cluster apiv1.Cluster
			err := getK8SObject(ctx, replica.Name, &cluster)
			require.True(t, apierrors.IsNotFound(err))

			// Mark the PodIdentityAssociation as synced, as ACK would
			setPodIdentityAssociationSynced(ctx, t, replica.Name)

			// Expect the Cluster to be created
			envtestutil.RequireEventuallyNoErr(t, func() error {
				return getK8SObject(ctx, replica.Name, &cluster)
			})
		})
	})
}

func TestResourceUpdates(t *testing.T) {
	t.Parallel()

	t.Run("postgres parameters change is applied to the cluster", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()

		withBranchingReplica(ctx, t, baseReplicaSpec(), func(t *testing.T, replica *v1alpha1.BranchingReplica) {
			// Expect the Cluster to be created
			var cluster apiv1.Cluster
			envtestutil.RequireEventuallyNoErr(t, func() error {
				return getK8SObject(ctx, replica.Name, &cluster)
			})

			// Set a PostgreSQL parameter on the BranchingReplica
			err := envtestutil.RetryOnConflict(ctx, k8sClient, replica,
				func(r *v1alpha1.BranchingReplica) {
					r.Spec.Postgres.Parameters = map[string]string{
						"max_connections": "500",
					}
				})
			require.NoError(t, err)

			// Expect the parameter to be set on the Cluster
			envtestutil.RequireEventuallyTrue(t, func() bool {
				err := getK8SObject(ctx, replica.Name, &cluster)
				return err == nil &&
					cluster.Spec.PostgresConfiguration.Parameters["max_connections"] == "500"
			})
		})
	})

	t.Run("sidecar download concurrency change is applied to the backup config", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()

		withBranchingReplica(ctx, t, baseReplicaSpec(), func(t *testing.T, replica *v1alpha1.BranchingReplica) {
			// Expect the BackupConfig to be created
			var backupConfig walgv1beta1.BackupConfig
			envtestutil.RequireEventuallyNoErr(t, func() error {
				return getK8SObject(ctx, replica.Name, &backupConfig)
			})

			// Set the download concurrency on the BranchingReplica
			err := envtestutil.RetryOnConflict(ctx, k8sClient, replica,
				func(r *v1alpha1.BranchingReplica) {
					r.Spec.WALG = &v1alpha1.WALGSpec{
						DownloadConcurrency: new(4),
					}
				})
			require.NoError(t, err)

			// Expect the download concurrency to be set on the BackupConfig
			envtestutil.RequireEventuallyTrue(t, func() bool {
				err := getK8SObject(ctx, replica.Name, &backupConfig)
				return err == nil &&
					backupConfig.Spec.DownloadConcurrency != nil &&
					*backupConfig.Spec.DownloadConcurrency == 4
			})
		})
	})

	t.Run("changes to the pod identity association are reverted", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()

		withBranchingReplica(ctx, t, baseReplicaSpec(), func(t *testing.T, replica *v1alpha1.BranchingReplica) {
			// Expect the PodIdentityAssociation to be created
			var association eksv1alpha1.PodIdentityAssociation
			envtestutil.RequireEventuallyNoErr(t, func() error {
				return getK8SObject(ctx, replica.Name, &association)
			})

			// Change the role on the PodIdentityAssociation
			err := envtestutil.RetryOnConflict(ctx, k8sClient, &association, func(a *eksv1alpha1.PodIdentityAssociation) {
				a.Spec.RoleARN = new("arn:aws:iam::111111111111:role/other")
			})
			require.NoError(t, err)

			// Expect the role to be set back to the reconciler's role
			envtestutil.RequireEventuallyTrue(t, func() bool {
				err := getK8SObject(ctx, replica.Name, &association)
				return err == nil && association.Spec.RoleARN != nil && *association.Spec.RoleARN == testPodIdentity.RoleARN
			})
		})
	})
}
