package reconciler

import (
	"context"

	eksv1alpha1 "github.com/aws-controllers-k8s/eks-controller/apis/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"xata/services/branching-replica-operator/api/v1alpha1"
	"xata/services/branching-replica-operator/pkg/reconciler/resources"
)

// reconcilePodIdentityAssociation creates or patches the
// PodIdentityAssociation for the given BranchingReplica, which ACK turns into
// an EKS Pod Identity association. It does nothing if pod identity is not
// configured.
func (r *BranchingReplicaReconciler) reconcilePodIdentityAssociation(ctx context.Context, replica *v1alpha1.BranchingReplica) error {
	// If pod identity is not configured there is nothing to do
	if r.PodIdentity == nil {
		return nil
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

	return err
}
