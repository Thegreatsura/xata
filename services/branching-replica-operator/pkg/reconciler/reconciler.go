package reconciler

import (
	"context"
	"fmt"
	"time"

	eksv1alpha1 "github.com/aws-controllers-k8s/eks-controller/apis/v1alpha1"
	walgv1beta1 "github.com/wal-g/cnpg-plugin-wal-g/api/v1beta1"
	apiv1 "github.com/xataio/xata-cnpg/api/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"xata/services/branching-replica-operator/api/v1alpha1"
	"xata/services/branching-replica-operator/pkg/reconciler/resources"
)

const (
	ReconcilerName = "branchingreplica"
	OperatorName   = "branching-replica-operator"
)

// +kubebuilder:rbac:groups=xata.io,resources=branchingreplicas,verbs=get;list;watch,namespace=xata-branching-replicas
// +kubebuilder:rbac:groups=xata.io,resources=branchingreplicas/status,verbs=patch,namespace=xata-branching-replicas
// +kubebuilder:rbac:groups=postgresql.cnpg.io,resources=clusters,verbs=get;list;watch;create;patch,namespace=xata-branching-replicas
// +kubebuilder:rbac:groups=cnpg-extensions.yandex.cloud,resources=backupconfigs,verbs=get;list;watch;create;update,namespace=xata-branching-replicas
// +kubebuilder:rbac:groups=eks.services.k8s.aws,resources=podidentityassociations,verbs=get;list;watch;create;patch,namespace=xata-branching-replicas
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch,namespace=xata-branching-replicas
// +kubebuilder:rbac:groups=xata.io,resources=xvols,verbs=get

// BranchingReplicaReconciler reconciles BranchingReplica resources
type BranchingReplicaReconciler struct {
	client.Client
	Tolerations      []corev1.Toleration
	ImagePullSecrets []string
	PodIdentity      *resources.PodIdentityConfig
}

// Reconcile reconciles a BranchingReplica resource
func (r *BranchingReplicaReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, err error) {
	log := ctrl.Log.WithName(OperatorName)

	var replica v1alpha1.BranchingReplica
	if err = r.Get(ctx, req.NamespacedName, &replica); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Don't reconcile a BranchingReplica that is being deleted
	if !replica.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	// Set the observed generation to the current generation
	replica.Status.ObservedGeneration = replica.Generation

	// Apply the status built up in memory once reconciliation is done, with
	// the Ready condition and last error taken from the returned error
	defer func() {
		setStatusConditionFromError(&replica, err)
		replica.Status.LastError = errorMessage(err)
		if applyErr := r.applyStatus(ctx, &replica); applyErr != nil {
			log.Error(applyErr, "updating BranchingReplica status")
		}
	}()

	// Reconcile the BackupConfig resource for the BranchingReplica
	if err = r.reconcileBackupConfig(ctx, &replica); err != nil {
		return ctrl.Result{}, fmt.Errorf("reconcile backup config: %w", err)
	}

	// Reconcile the PodIdentityAssociation resource for the BranchingReplica
	var (
		ready      bool
		retryAfter time.Duration
	)
	if ready, retryAfter, err = r.reconcilePodIdentityAssociation(ctx, &replica); err != nil {
		return ctrl.Result{}, fmt.Errorf("reconcile pod identity association: %w", err)
	}

	// Wait for the association to be ready before reconciling the Cluster
	if !ready {
		setReadyCondition(&replica, metav1.ConditionFalse, v1alpha1.AwaitingPodIdentityAssociationReason)
		return ctrl.Result{RequeueAfter: retryAfter}, nil
	}

	// Reconcile the Cluster resource for the BranchingReplica
	if err = r.reconcileCluster(ctx, &replica); err != nil {
		return ctrl.Result{}, fmt.Errorf("reconcile cluster: %w", err)
	}

	// Update the XVol status of the BranchingReplica
	if err = r.updateXVolStatus(ctx, &replica); err != nil {
		return ctrl.Result{}, fmt.Errorf("update xvol status: %w", err)
	}

	// The BranchingReplica is ready once the XVol backing its volume is known
	if replica.Status.PrimaryXVolName == "" {
		setReadyCondition(&replica, metav1.ConditionFalse, v1alpha1.AwaitingXVolReason)
		return ctrl.Result{}, nil
	}
	setReadyCondition(&replica, metav1.ConditionTrue, v1alpha1.ResourcesReadyReason)

	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager
func (r *BranchingReplicaReconciler) SetupWithManager(mgr ctrl.Manager) error {
	builder := ctrl.NewControllerManagedBy(mgr).
		Named(ReconcilerName).
		For(&v1alpha1.BranchingReplica{}).
		Owns(&apiv1.Cluster{}).
		Owns(&walgv1beta1.BackupConfig{})

	// The PodIdentityAssociation CRD only exists where ACK is installed
	if r.PodIdentity != nil {
		builder = builder.Owns(&eksv1alpha1.PodIdentityAssociation{})
	}

	return builder.Complete(r)
}
