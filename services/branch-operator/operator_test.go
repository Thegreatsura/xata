package branchoperator

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakediscovery "k8s.io/client-go/discovery/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestHasAPIResource(t *testing.T) {
	t.Parallel()

	errUnavailable := errors.New("the server is currently unable to handle the request")
	tests := map[string]struct {
		discoveryErr error
		wantErr      error
	}{
		"group not served": {
			discoveryErr: apierrors.NewNotFound(schema.GroupResource{Group: xvolGVK.Group}, xvolGVK.Version),
		},
		"discovery error": {
			discoveryErr: errUnavailable,
			wantErr:      errUnavailable,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := &fakediscovery.FakeDiscovery{Fake: &k8stesting.Fake{}}
			client.AddReactor("get", "resource", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, tt.discoveryErr
			})

			served, err := hasAPIResource(client, xvolGVK)

			require.ErrorIs(t, err, tt.wantErr)
			require.False(t, served)
		})
	}
}
