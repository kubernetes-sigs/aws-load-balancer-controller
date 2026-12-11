package service

import (
	"context"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework"
)

// QuicCidKeyDeliveryNamespaceBaseName is the namespace base name used by the QUIC CID key
// delivery specs. Namespaces are generated as "<baseName>-<random>", so this prefix is what the
// IAM trust policy for the key-reader role must wildcard on:
//
//	StringLike "<oidc>:sub": "system:serviceaccount:quic-cid-e2e-*:quic-key-reader"
//
// It is deliberately NOT the "service-ip-e2e" base name used by NLBIPTestStack. Sharing that
// prefix would extend secret-read permission to every other Service IP spec's namespaces, which
// is a far wider grant than these specs need.
const QuicCidKeyDeliveryNamespaceBaseName = "quic-cid-e2e"

// QuicCidKeyDeliveryTestStack deploys an NLB-backed Service whose pods mount the QUIC CID
// encryption key through the Secrets Store CSI driver. It differs from NLBIPTestStack in exactly
// two ways, both required by key delivery: its own namespace base name (see above), and a
// ServiceAccount created ahead of the deployment to carry the pods' IAM identity.
type QuicCidKeyDeliveryTestStack struct {
	resourceStack  *ResourceStack
	serviceDeleted bool
}

func (s *QuicCidKeyDeliveryTestStack) Deploy(ctx context.Context, f *framework.Framework, svc *corev1.Service,
	dp *appsv1.Deployment, sa *corev1.ServiceAccount, namespaceLabels map[string]string) error {
	s.resourceStack = NewResourceStack(dp, svc, nil, nil,
		QuicCidKeyDeliveryNamespaceBaseName, namespaceLabels).WithServiceAccount(sa)
	return s.resourceStack.Deploy(ctx, f)
}

func (s *QuicCidKeyDeliveryTestStack) Cleanup(ctx context.Context, f *framework.Framework) error {
	if s.resourceStack == nil {
		return nil
	}
	if s.serviceDeleted {
		// A spec already deleted the Service. ResourceStack.Cleanup deletes it unconditionally
		// and would fail on NotFound, so drop straight to the namespace delete, which removes
		// the deployment and everything else left in it.
		return s.resourceStack.deleteNamespace(ctx, f)
	}
	return s.resourceStack.Cleanup(ctx, f)
}

func (s *QuicCidKeyDeliveryTestStack) GetLoadBalancerIngressHostName() string {
	return s.resourceStack.GetLoadBalancerIngressHostname()
}

func (s *QuicCidKeyDeliveryTestStack) GetNamespace() string {
	return s.resourceStack.GetNamespace()
}

// ScaleDeployment scales the workload and waits for it to become ready. Key delivery specs deploy
// at zero replicas and scale up only once the Service and its SecretProviderClass exist; see the
// ordering note in nlb_quic_cid_key_delivery_test.go.
func (s *QuicCidKeyDeliveryTestStack) ScaleDeployment(ctx context.Context, f *framework.Framework, numReplicas int32) error {
	return s.resourceStack.ScaleDeployment(ctx, f, numReplicas)
}

// DeleteService deletes only the load balancer type Service, leaving the namespace and the
// deployment in place. The garbage collection spec needs this: deleting the Service is what
// removes the TargetGroupBinding, and the SecretProviderClass should then follow by owner
// reference. Cleanup's full teardown would delete the namespace too, destroying the evidence.
func (s *QuicCidKeyDeliveryTestStack) DeleteService(ctx context.Context, f *framework.Framework) error {
	if err := s.resourceStack.deleteService(ctx, f); err != nil {
		return err
	}
	s.serviceDeleted = true
	return nil
}
