package core

import (
	"context"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/inject/quic"
	lbcmetrics "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/metrics/lbc"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/webhook"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const (
	apiPathMutatePodQuicCid = "/mutate-v1-pod-quic-cid"
)

// NewPodQuicCidMutator returns a pod QUIC CID key-mount mutator.
func NewPodQuicCidMutator(cidKeyMountInjector quic.QUICCidKeyMountInjector, metricsCollector lbcmetrics.MetricCollector) *QuicCidMutator {
	return &QuicCidMutator{
		cidKeyMountInjector: cidKeyMountInjector,
		metricsCollector:    metricsCollector,
	}
}

var _ webhook.Mutator = &QuicCidMutator{}

type QuicCidMutator struct {
	cidKeyMountInjector quic.QUICCidKeyMountInjector
	metricsCollector    lbcmetrics.MetricCollector
}

func (m *QuicCidMutator) Prototype(_ admission.Request) (runtime.Object, error) {
	return &corev1.Pod{}, nil
}

func (m *QuicCidMutator) MutateCreate(ctx context.Context, obj runtime.Object) (runtime.Object, error) {
	pod := obj.(*corev1.Pod)
	if err := m.cidKeyMountInjector.Mutate(ctx, pod); err != nil {
		m.metricsCollector.ObserveWebhookMutationError(apiPathMutatePodQuicCid, "cidKeyMountInjector")
		return pod, err
	}
	return pod, nil
}

func (m *QuicCidMutator) MutateUpdate(_ context.Context, obj runtime.Object, _ runtime.Object) (runtime.Object, error) {
	return obj, nil
}

// failurePolicy=Ignore: a pod without the key mount is safe (the QUIC server emits unencrypted
// connection IDs, which NLB always routes), so a webhook outage must never block pod creation.
// This differs from the server-id mutator (failurePolicy=Fail), where a missing server ID leaves a
// target unroutable.

// +kubebuilder:webhook:path=/mutate-v1-pod-quic-cid,mutating=true,failurePolicy=ignore,groups="",resources=pods,verbs=create,versions=v1,name=quiccidmount.elbv2.k8s.aws,sideEffects=None,webhookVersions=v1,admissionReviewVersions=v1

func (m *QuicCidMutator) SetupWithManager(mgr ctrl.Manager) {
	mgr.GetWebhookServer().Register(apiPathMutatePodQuicCid, webhook.MutatingWebhookForMutator(m, mgr.GetScheme()))
}
