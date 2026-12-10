package reconciler

import (
	"context"

	walgv1beta1 "github.com/wal-g/cnpg-plugin-wal-g/api/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"xata/services/branching-replica-operator/api/v1alpha1"
	"xata/services/branching-replica-operator/pkg/reconciler/resources"
)

// reconcileBackupConfig creates or updates the BackupConfig for the given
// BranchingReplica
func (r *BranchingReplicaReconciler) reconcileBackupConfig(
	ctx context.Context,
	replica *v1alpha1.BranchingReplica,
) error {
	backupConfig := &walgv1beta1.BackupConfig{
		Name:      replica.Name,
		Namespace: replica.Namespace,
	}

	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, backupConfig, func() error {
		// Ensure the owner reference is set on the BackupConfig
		if err := controllerutil.SetControllerReference(replica, backupConfig, r.Scheme()); err != nil {
			return err
		}

		// Ensure labels are set on the BackupConfig
		metav1.SetMetaDataLabel(&backupConfig.ObjectMeta, resources.BranchingReplicaLabel, replica.Name)

		// Set the spec for the BackupConfig
		backupConfig.Spec = resources.BackupConfigSpec(replica, r.PodIdentity)

		return nil
	})

	return err
}
