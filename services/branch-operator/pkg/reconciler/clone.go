package reconciler

import (
	"context"
	"fmt"

	"xata/services/branch-operator/api/v1alpha1"
	replicav1alpha1 "xata/services/branching-replica-operator/api/v1alpha1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// reconcileXVolClone ensures that the cloned XVol exists for the given Branch
// if its Restore clones the XVol of a parent Branch or of a BranchingReplica
func (r *BranchReconciler) reconcileXVolClone(ctx context.Context,
	branch *v1alpha1.Branch,
) (controllerutil.OperationResult, error) {
	// If the Branch does not restore from an XVol clone there is nothing to do
	if !branch.Spec.Restore.IsXVolCloneType() {
		return controllerutil.OperationResultNone, nil
	}

	// Construct the expected name of the cloned XVol based on the names of the
	// restore source and the Branch
	cloneName := v1alpha1.XVolCloneName(branch.Spec.Restore.Name, branch.Name)

	// Try to get the cloned XVol
	xvol := &unstructured.Unstructured{}
	xvol.SetGroupVersionKind(xvolGVK)
	err := r.Get(ctx, types.NamespacedName{Name: cloneName}, xvol)
	if err != nil && !apierrors.IsNotFound(err) {
		return controllerutil.OperationResultNone, err
	}

	// If the clone doesn't exist, create it
	if apierrors.IsNotFound(err) {
		return r.createClonedXVol(ctx, branch, cloneName)
	}

	// If the cloned XVol exists there is nothing to do
	return controllerutil.OperationResultNone, nil
}

// createClonedXVol creates the cloned XVol for the given Branch, as a clone of
// the XVol of the Branch's restore source
func (r *BranchReconciler) createClonedXVol(
	ctx context.Context,
	branch *v1alpha1.Branch,
	cloneName string,
) (controllerutil.OperationResult, error) {
	// Get the name of the XVol to clone
	sourceXVolName, err := r.cloneSourceXVolName(ctx, branch)
	if err != nil {
		return controllerutil.OperationResultNone, err
	}

	// Build the desired XVol
	xvol := &unstructured.Unstructured{}
	xvol.SetGroupVersionKind(xvolGVK)
	xvol.SetName(cloneName)

	// Set the labels on the cloned XVol
	ensureLabels(xvol, branch.Spec.InheritedMetadata)

	// Set the source volume on the cloned XVol to be the restore source's XVol
	if err := unstructured.SetNestedField(xvol.Object, sourceXVolName, "spec", "source", "volume"); err != nil {
		return controllerutil.OperationResultNone, err
	}

	// Set the reclaim policy on the cloned XVol to Retain
	if err := unstructured.SetNestedField(xvol.Object, "Retain", "spec", "xvolReclaimPolicy"); err != nil {
		return controllerutil.OperationResultNone, err
	}

	// The XVol controller needs the Branch's VAC before marking the clone available
	if vac := branch.Spec.ClusterSpec.Storage.VolumeAttributesClass; vac != nil {
		if err := unstructured.SetNestedField(xvol.Object, *vac, "spec", "volumeAttributesClassName"); err != nil {
			return controllerutil.OperationResultNone, err
		}
	}

	// Set the owner reference on the cloned XVol to be the Branch
	if err := controllerutil.SetOwnerReference(branch, xvol, r.Scheme); err != nil {
		return controllerutil.OperationResultNone, err
	}

	// Create the cloned XVol
	if err := r.Create(ctx, xvol); err != nil && !apierrors.IsAlreadyExists(err) {
		return controllerutil.OperationResultNone, err
	}

	return controllerutil.OperationResultCreated, nil
}

// cloneSourceXVolName returns the name of the XVol that the given Branch
// clones. Depending on the restore type, that is the primary XVol of a
// BranchingReplica or of the parent Branch.
func (r *BranchReconciler) cloneSourceXVolName(ctx context.Context, branch *v1alpha1.Branch) (string, error) {
	if branch.Spec.Restore.IsBranchingReplicaXVolCloneType() {
		return r.branchingReplicaXVolName(ctx, branch.Spec.Restore.Name)
	}
	return r.parentBranchXVolName(ctx, branch.Spec.Restore.Name)
}

// parentBranchXVolName returns the name of the primary XVol of the named
// parent Branch
func (r *BranchReconciler) parentBranchXVolName(ctx context.Context, name string) (string, error) {
	// Fetch the parent Branch resource
	parentBranch := v1alpha1.Branch{}
	err := r.Get(ctx, types.NamespacedName{Name: name}, &parentBranch)
	if apierrors.IsNotFound(err) {
		return "", &ConditionError{
			ConditionType:   v1alpha1.BranchReadyConditionType,
			ConditionReason: v1alpha1.ParentBranchNotFoundReason,
			Err:             err,
		}
	}
	if err != nil {
		return "", err
	}

	// Get the parent Branch's primary XVol name from its status
	xvolName := parentBranch.Status.PrimaryXVolName
	if xvolName == "" {
		return "", &ConditionError{
			ConditionType:   v1alpha1.BranchReadyConditionType,
			ConditionReason: v1alpha1.ParentBranchHasNoXVolReason,
			Err:             fmt.Errorf("parent branch %q has no XVol", name),
		}
	}

	return xvolName, nil
}

// branchingReplicaXVolName returns the name of the primary XVol of the named
// BranchingReplica in the branching replicas namespace
func (r *BranchReconciler) branchingReplicaXVolName(ctx context.Context, name string) (string, error) {
	// Fetch the BranchingReplica resource
	replica := replicav1alpha1.BranchingReplica{}
	err := r.Get(ctx, types.NamespacedName{
		Name:      name,
		Namespace: r.BranchingReplicasNamespace,
	}, &replica)
	if apierrors.IsNotFound(err) {
		return "", &ConditionError{
			ConditionType:   v1alpha1.BranchReadyConditionType,
			ConditionReason: v1alpha1.BranchingReplicaNotFoundReason,
			Err:             err,
		}
	}
	if err != nil {
		return "", err
	}

	// Get the BranchingReplica's primary XVol name from its status
	xvolName := replica.Status.PrimaryXVolName
	if xvolName == "" {
		return "", &ConditionError{
			ConditionType:   v1alpha1.BranchReadyConditionType,
			ConditionReason: v1alpha1.BranchingReplicaHasNoXVolReason,
			Err:             fmt.Errorf("branching replica %q has no XVol", name),
		}
	}

	return xvolName, nil
}
