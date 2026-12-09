package branchingreplicaoperator

import (
	"testing"

	"github.com/stretchr/testify/require"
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
			},
		},
		"cluster name only": {
			config:  Config{EKSClusterName: "cell-1"},
			wantErr: true,
		},
		"target role missing": {
			config: Config{
				EKSClusterName:     "cell-1",
				PodIdentityRoleARN: "arn:aws:iam::111111111111:role/replicas",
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
