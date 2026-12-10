package resources

import (
	walgv1beta1 "github.com/wal-g/cnpg-plugin-wal-g/api/v1beta1"
	corev1 "k8s.io/api/core/v1"

	"xata/services/branching-replica-operator/api/v1alpha1"
)

// Keys of the Secret with empty values that podIdentity names
const (
	awsAccessKeyIDKey     = "AWS_ACCESS_KEY_ID"
	awsSecretAccessKeyKey = "AWS_SECRET_ACCESS_KEY" //nolint:gosec
)

// BackupConfigSpec generates the WAL-G plugin BackupConfig spec for a
// BranchingReplica. podIdentity is nil if pod identity is not configured.
func BackupConfigSpec(replica *v1alpha1.BranchingReplica, podIdentity *PodIdentityConfig) walgv1beta1.BackupConfigSpec {
	s3 := replica.Spec.Source.S3

	accessKeyIDRef, accessKeySecretRef := archiveCredentials(s3, podIdentity)

	spec := walgv1beta1.BackupConfigSpec{
		Storage: walgv1beta1.StorageConfig{
			StorageType: walgv1beta1.StorageTypeS3,
			S3: &walgv1beta1.S3StorageConfig{
				Prefix:             s3.Prefix,
				Region:             s3.Region,
				EndpointURL:        s3.EndpointURL,
				ForcePathStyle:     s3.ForcePathStyle,
				AccessKeyIDRef:     accessKeyIDRef,
				AccessKeySecretRef: accessKeySecretRef,
			},
		},
		Retention: walgv1beta1.BackupRetentionConfig{
			IgnoreForBackupConfigDeletion: true,
		},
	}

	if walg := replica.Spec.WALG; walg != nil {
		spec.DownloadConcurrency = walg.DownloadConcurrency
		spec.Resources = *walg.Resources.DeepCopy()
	}

	return spec
}

// archiveCredentials returns the references to the credentials that WAL-G
// reads the archive with. A BranchingReplica without credentials reads the
// archive with the identity of its pods. The WAL-G plugin requires the
// references all the same, so they point at a Secret whose values are empty.
func archiveCredentials(s3 v1alpha1.S3Spec, podIdentity *PodIdentityConfig) (*corev1.SecretKeySelector, *corev1.SecretKeySelector) {
	if s3.AccessKeyIDRef != nil || podIdentity == nil {
		return s3.AccessKeyIDRef, s3.AccessKeySecretRef
	}

	accessKeyIDRef := &corev1.SecretKeySelector{
		Name: podIdentity.EmptyCredentialsSecret,
		Key:  awsAccessKeyIDKey,
	}
	accessKeySecretRef := &corev1.SecretKeySelector{
		Name: podIdentity.EmptyCredentialsSecret,
		Key:  awsSecretAccessKeyKey,
	}

	return accessKeyIDRef, accessKeySecretRef
}
