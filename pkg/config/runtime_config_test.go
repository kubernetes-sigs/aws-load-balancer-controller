package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestBuildRuntimeOptionsReleasesLeaderLeaseOnCancel(t *testing.T) {
	rtCfg := RuntimeConfig{
		EnableLeaderElection:    true,
		LeaderElectionID:        "aws-load-balancer-controller-leader",
		LeaderElectionNamespace: "kube-system",
	}

	opts, err := BuildRuntimeOptions(rtCfg, runtime.NewScheme())
	require.NoError(t, err)

	assert.True(t, opts.LeaderElection)
	assert.True(t, opts.LeaderElectionReleaseOnCancel)
	assert.Equal(t, "aws-load-balancer-controller-leader", opts.LeaderElectionID)
	assert.Equal(t, "kube-system", opts.LeaderElectionNamespace)
}
