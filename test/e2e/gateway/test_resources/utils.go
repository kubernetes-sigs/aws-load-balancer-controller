package test_resources

import (
	"context"
	"fmt"
	"time"

	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/utils"
)

const (
	specTimeout    = 30 * time.Minute
	cleanupTimeout = 10 * time.Minute
)

// NewSpecContext bounds a gateway spec so a wait that can never finish fails the spec instead of running into the suite timeout.
func NewSpecContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), specTimeout)
}

// NewCleanupContext is independent of the spec context, which may already be expired when AfterEach runs.
func NewCleanupContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), cleanupTimeout)
}

// GenerateOIDCCredentials Helper function to generate random OIDC credentials
func GenerateOIDCCredentials() (clientID string, clientSecret string) {
	clientID = fmt.Sprintf("test-client-%s", utils.RandomDNS1123Label(12))
	clientSecret = fmt.Sprintf("%s%s", utils.RandomDNS1123Label(16), utils.RandomDNS1123Label(16))
	return clientID, clientSecret
}

// GetNamespaceLabels generates a string map of namespace labels.
func GetNamespaceLabels(podReadinessEnabled bool) map[string]string {
	namespaceLabels := map[string]string{}
	if podReadinessEnabled {
		namespaceLabels["elbv2.k8s.aws/pod-readiness-gate-inject"] = "true"
	}
	return namespaceLabels
}
