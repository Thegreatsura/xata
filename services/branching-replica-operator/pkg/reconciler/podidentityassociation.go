package reconciler

import (
	"cmp"
	"context"
	"slices"
	"time"

	eksv1alpha1 "github.com/aws-controllers-k8s/eks-controller/apis/v1alpha1"
	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"xata/services/branching-replica-operator/api/v1alpha1"
	"xata/services/branching-replica-operator/pkg/reconciler/resources"
)

// reconcilePodIdentityAssociation creates or patches the
// PodIdentityAssociation for the given BranchingReplica, which ACK turns into
// an EKS Pod Identity association. It returns whether the association is ready
// for the replica's pods to use. If it is not ready, and it is known when it
// will be, it also returns how long to wait. If pod identity is not configured
// it does nothing and returns true.
func (r *BranchingReplicaReconciler) reconcilePodIdentityAssociation(ctx context.Context, replica *v1alpha1.BranchingReplica) (bool, time.Duration, error) {
	// If pod identity is not configured there is nothing to do
	if r.PodIdentity == nil {
		return true, 0, nil
	}

	association := &eksv1alpha1.PodIdentityAssociation{
		Name:      replica.Name,
		Namespace: replica.Namespace,
	}

	// Create or Patch the PodIdentityAssocation; the ACK controller also writes
	// to the PodIdentityAssociation's spec so don't do a full Update or we risk
	// overwriting spec fields it sets
	_, err := controllerutil.CreateOrPatch(ctx, r.Client, association, func() error {
		// Ensure the owner reference is set on the PodIdentityAssociation
		if err := controllerutil.SetControllerReference(replica, association, r.Scheme()); err != nil {
			return err
		}

		// Ensure labels are set on the PodIdentityAssociation
		metav1.SetMetaDataLabel(&association.ObjectMeta, resources.BranchingReplicaLabel, replica.Name)

		// Set the fields of the spec that the operator owns
		resources.SetPodIdentityAssociationSpec(&association.Spec, replica, *r.PodIdentity)

		return nil
	})
	if err != nil {
		return false, 0, err
	}

	// ACK has not synced the association yet
	if !podIdentityAssociationSynced(association) {
		return false, 0, nil
	}

	// The association is synced, but EKS may not be acting on it yet
	if wait := podIdentityAssociationSettleTime(association, r.PodIdentity.SettlePeriod); wait > 0 {
		return false, wait, nil
	}

	return true, 0, nil
}

// podIdentityAssociationSynced reports whether ACK has synced the current
// generation of the PodIdentityAssociation to EKS
func podIdentityAssociationSynced(association *eksv1alpha1.PodIdentityAssociation) bool {
	return slices.ContainsFunc(association.Status.Conditions, func(cond *ackv1alpha1.Condition) bool {
		return cond.Type == ackv1alpha1.ConditionTypeResourceSynced &&
			cond.Status == corev1.ConditionTrue &&
			cond.ObservedGeneration == association.Generation
	})
}

// podIdentityAssociationSettleTime returns how much of the settle period of
// the PodIdentityAssociation remains, measured from its last change in EKS
func podIdentityAssociationSettleTime(association *eksv1alpha1.PodIdentityAssociation, settlePeriod time.Duration) time.Duration {
	changedAt := cmp.Or(association.Status.ModifiedAt, association.Status.CreatedAt)
	if changedAt == nil {
		return 0
	}

	return max(settlePeriod-time.Since(changedAt.Time), 0)
}
