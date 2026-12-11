package branchingreplicaoperator

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"xata/services/branching-replica-operator/pkg/reconciler/resources"
)

func TestConfigValidate(t *testing.T) {
	tests := map[string]struct {
		config  Config
		wantErr bool
	}{
		"no pod identity settings": {
			config: Config{},
		},
		"all pod identity settings": {
			config: Config{
				EKSClusterName:           "cell-1",
				PodIdentityRoleARN:       "arn:aws:iam::111111111111:role/replicas",
				PodIdentityTargetRoleARN: "arn:aws:iam::222222222222:role/archive-reader",
				EmptyCredentialsSecret:   "empty-credentials",
			},
		},
		"cluster name only": {
			config:  Config{EKSClusterName: "cell-1"},
			wantErr: true,
		},
		"target role missing": {
			config: Config{
				EKSClusterName:         "cell-1",
				PodIdentityRoleARN:     "arn:aws:iam::111111111111:role/replicas",
				EmptyCredentialsSecret: "empty-credentials",
			},
			wantErr: true,
		},
		"empty credentials secret missing": {
			config: Config{
				EKSClusterName:           "cell-1",
				PodIdentityRoleARN:       "arn:aws:iam::111111111111:role/replicas",
				PodIdentityTargetRoleARN: "arn:aws:iam::222222222222:role/archive-reader",
			},
			wantErr: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			err := tt.config.validate()
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestConfigPodIdentity(t *testing.T) {
	tests := map[string]struct {
		config Config
		want   *resources.PodIdentityConfig
	}{
		"not configured": {
			config: Config{},
			want:   nil,
		},
		"configured": {
			config: Config{
				EKSClusterName:           "cell-1",
				PodIdentityRoleARN:       "arn:aws:iam::111111111111:role/replicas",
				PodIdentityTargetRoleARN: "arn:aws:iam::222222222222:role/archive-reader",
				EmptyCredentialsSecret:   "empty-credentials",
				PodIdentitySettlePeriod:  5 * time.Second,
			},
			want: &resources.PodIdentityConfig{
				ClusterName:            "cell-1",
				RoleARN:                "arn:aws:iam::111111111111:role/replicas",
				TargetRoleARN:          "arn:aws:iam::222222222222:role/archive-reader",
				EmptyCredentialsSecret: "empty-credentials",
				SettlePeriod:           5 * time.Second,
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got := tt.config.podIdentity()

			require.Equal(t, tt.want, got)
		})
	}
}
