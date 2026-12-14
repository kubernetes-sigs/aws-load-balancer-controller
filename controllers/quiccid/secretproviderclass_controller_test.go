/*


Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	secretsstorev1 "sigs.k8s.io/secrets-store-csi-driver/apis/v1"

	elbv2api "sigs.k8s.io/aws-load-balancer-controller/v3/apis/elbv2/v1beta1"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/config"
	lbcmetrics "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/metrics/lbc"
)

const testSecretArn = "arn:aws:secretsmanager:us-east-1:123456789012:secret:elasticloadbalancing-nlb!q57cfe718223e1c9f-rML3rD"

// execMetricsCollector runs the wrapped fn like the real collector does (the mock drops it), so
// unit tests exercise the actual reconcile work wrapped in ObserveControllerReconcileLatency.
type execMetricsCollector struct{ lbcmetrics.MetricCollector }

func (e execMetricsCollector) ObserveControllerReconcileLatency(_ string, _ string, fn func()) {
	fn()
}

func lbcManagedTGB() *elbv2api.TargetGroupBinding {
	return &elbv2api.TargetGroupBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "my-tgb", Namespace: "ns", UID: "uid-1"},
		Spec: elbv2api.TargetGroupBindingSpec{
			ServiceRef: elbv2api.ServiceReference{Name: "my-svc", Port: intstr.FromInt(443)},
		},
		Status: elbv2api.TargetGroupBindingStatus{
			QuicCidEncryption: &elbv2api.TargetGroupBindingQuicCidEncryption{SecretArn: testSecretArn},
		},
	}
}

// lbcManagedService is the backing Service referenced by lbcManagedTGB()'s ServiceRef
// ("my-svc", port 443). managedSecretProviderClassName resolves ServiceRef against a live
// Service (so it correctly handles a named ServiceRef.Port), so every reconcile test needs this
// seeded in the fake client alongside the TGB -- without it, reconcile fails with "Service ...
// not found" before it ever gets to the SecretProviderClass logic.
func lbcManagedService() *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "my-svc", Namespace: "ns"},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{Port: 443}},
		},
	}
}

func Test_effectiveKeyDeliveryMode(t *testing.T) {
	tests := []struct {
		name string
		kd   *elbv2api.QuicCidEncryptionKeyDelivery
		want elbv2api.QuicCidEncryptionKeyDeliveryMode
	}{
		{name: "nil block defaults to LBCManaged", kd: nil, want: elbv2api.QuicCidEncryptionKeyDeliveryModeLBCManaged},
		{name: "empty mode defaults to LBCManaged", kd: &elbv2api.QuicCidEncryptionKeyDelivery{}, want: elbv2api.QuicCidEncryptionKeyDeliveryModeLBCManaged},
		{name: "explicit LBCManaged", kd: &elbv2api.QuicCidEncryptionKeyDelivery{Mode: elbv2api.QuicCidEncryptionKeyDeliveryModeLBCManaged}, want: elbv2api.QuicCidEncryptionKeyDeliveryModeLBCManaged},
		{name: "explicit CustomerManaged", kd: &elbv2api.QuicCidEncryptionKeyDelivery{Mode: elbv2api.QuicCidEncryptionKeyDeliveryModeCustomerManaged}, want: elbv2api.QuicCidEncryptionKeyDeliveryModeCustomerManaged},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tgb := &elbv2api.TargetGroupBinding{Spec: elbv2api.TargetGroupBindingSpec{QuicCidEncryptionKeyDelivery: tt.kd}}
			assert.Equal(t, tt.want, effectiveKeyDeliveryMode(tgb))
		})
	}
}

func Test_needsManagedSecretProviderClass(t *testing.T) {
	tests := []struct {
		name string
		tgb  *elbv2api.TargetGroupBinding
		want bool
	}{
		{
			name: "lbc managed with secret arn",
			tgb:  lbcManagedTGB(),
			want: true,
		},
		{
			name: "no secret arn (encryption disabled)",
			tgb:  &elbv2api.TargetGroupBinding{},
			want: false,
		},
		{
			name: "customer managed mode",
			tgb: &elbv2api.TargetGroupBinding{
				Spec:   elbv2api.TargetGroupBindingSpec{QuicCidEncryptionKeyDelivery: &elbv2api.QuicCidEncryptionKeyDelivery{Mode: elbv2api.QuicCidEncryptionKeyDeliveryModeCustomerManaged}},
				Status: elbv2api.TargetGroupBindingStatus{QuicCidEncryption: &elbv2api.TargetGroupBindingQuicCidEncryption{SecretArn: testSecretArn}},
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, needsManagedSecretProviderClass(tt.tgb))
		})
	}
}

func newTestScheme(t *testing.T) *runtime.Scheme {
	scheme := runtime.NewScheme()
	assert.NoError(t, clientgoscheme.AddToScheme(scheme))
	assert.NoError(t, elbv2api.AddToScheme(scheme))
	assert.NoError(t, secretsstorev1.AddToScheme(scheme))
	return scheme
}

// restMapperWithSPC returns a RESTMapper that knows about the SecretProviderClass CRD when present
// is true, and an empty mapper (CRD absent) otherwise.
func restMapperWithSPC(present bool) meta.RESTMapper {
	if !present {
		return meta.NewDefaultRESTMapper(nil)
	}
	rm := meta.NewDefaultRESTMapper([]schema.GroupVersion{secretProviderClassGVK.GroupVersion()})
	rm.Add(secretProviderClassGVK, meta.RESTScopeNamespace)
	return rm
}

func reconcileTGB(t *testing.T, scheme *runtime.Scheme, rm meta.RESTMapper, tgb *elbv2api.TargetGroupBinding) (*secretProviderClassReconciler, error) {
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(rm).WithObjects(tgb, lbcManagedService()).Build()
	r := NewSecretProviderClassReconciler(k8sClient, record.NewFakeRecorder(10), rm, scheme, config.ControllerConfig{}, "us-east-1", logr.Discard(), execMetricsCollector{lbcmetrics.NewMockCollector()})
	err := r.reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: tgb.Namespace, Name: tgb.Name}})
	return r, err
}

func getSPC(t *testing.T, r *secretProviderClassReconciler, namespace, name string) (*secretsstorev1.SecretProviderClass, error) {
	spc := &secretsstorev1.SecretProviderClass{}
	err := r.k8sClient.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, spc)
	return spc, err
}

func Test_reconcile_appliesSecretProviderClass(t *testing.T) {
	scheme := newTestScheme(t)
	tgb := lbcManagedTGB()
	r, err := reconcileTGB(t, scheme, restMapperWithSPC(true), tgb)
	assert.NoError(t, err)

	spc, err := getSPC(t, r, "ns", "my-svc-443-quic-cid")
	assert.NoError(t, err)
	assert.EqualValues(t, "aws", spc.Spec.Provider)
	assert.Contains(t, spc.Spec.Parameters["objects"], testSecretArn)
	assert.Equal(t, "us-east-1", spc.Spec.Parameters["region"])
	assert.Equal(t, "false", spc.Spec.Parameters["usePodIdentity"])
	// owner reference points back to the TGB for garbage collection.
	owners := spc.GetOwnerReferences()
	assert.Len(t, owners, 1)
	assert.Equal(t, "my-tgb", owners[0].Name)

	// A create is a real change, so a success event is emitted. The no-op steady-state case
	// (SSA does not bump resourceVersion, so no event fires) cannot be faithfully unit-tested:
	// the fake client bumps resourceVersion on every apply, unlike the apiserver.
	rec := r.eventRecorder.(*record.FakeRecorder)
	select {
	case ev := <-rec.Events:
		assert.Contains(t, ev, "SuccessfullyReconciledSecretProviderClass")
	default:
		t.Fatal("expected a success event on create")
	}
}

func Test_reconcile_failOpenWhenCRDMissing(t *testing.T) {
	scheme := newTestScheme(t)
	tgb := lbcManagedTGB()
	r, err := reconcileTGB(t, scheme, restMapperWithSPC(false), tgb)
	assert.NoError(t, err) // fail-open: no error even though the CRD is absent

	_, err = getSPC(t, r, "ns", "my-svc-443-quic-cid")
	assert.Error(t, err) // nothing was created

	// Fail-open must surface an actionable Warning event so operators learn the CSI driver is
	// missing and targets will serve unencrypted connection IDs until it is installed.
	rec := r.eventRecorder.(*record.FakeRecorder)
	select {
	case ev := <-rec.Events:
		assert.Contains(t, ev, "Warning")
		assert.Contains(t, ev, "SecretsStoreCSIDriverMissing")
	default:
		t.Fatal("expected a SecretsStoreCSIDriverMissing warning event when the CRD is absent")
	}
}

func Test_reconcile_customerManagedSkips(t *testing.T) {
	scheme := newTestScheme(t)
	tgb := lbcManagedTGB()
	tgb.Spec.QuicCidEncryptionKeyDelivery = &elbv2api.QuicCidEncryptionKeyDelivery{Mode: elbv2api.QuicCidEncryptionKeyDeliveryModeCustomerManaged}
	r, err := reconcileTGB(t, scheme, restMapperWithSPC(true), tgb)
	assert.NoError(t, err)

	_, err = getSPC(t, r, "ns", "my-svc-443-quic-cid")
	assert.Error(t, err) // no SPC generated for CustomerManaged
}

func Test_reconcile_deletesOwnedSecretProviderClassWhenNoLongerNeeded(t *testing.T) {
	scheme := newTestScheme(t)
	tgb := lbcManagedTGB()
	spc := &secretsstorev1.SecretProviderClass{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "my-svc-443-quic-cid"},
	}
	assert.NoError(t, controllerutil.SetControllerReference(tgb, spc, scheme))

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(restMapperWithSPC(true)).WithObjects(tgb, spc, lbcManagedService()).Build()
	r := NewSecretProviderClassReconciler(k8sClient, record.NewFakeRecorder(10), restMapperWithSPC(true), scheme, config.ControllerConfig{}, "us-east-1", logr.Discard(), execMetricsCollector{lbcmetrics.NewMockCollector()})

	// Encryption disabled -> the TGB no longer needs an LBC-managed SPC, so the one it owns
	// should be deleted.
	tgb.Status.QuicCidEncryption = nil
	assert.NoError(t, k8sClient.Update(context.Background(), tgb))

	err := r.reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "my-tgb"}})
	assert.NoError(t, err)

	_, err = getSPC(t, r, "ns", "my-svc-443-quic-cid")
	assert.True(t, apierrors.IsNotFound(err), "the TGB-owned SecretProviderClass should be deleted")
}

func Test_reconcile_doesNotDeleteCustomerOwnedSecretProviderClassWithSameName(t *testing.T) {
	scheme := newTestScheme(t)
	tgb := lbcManagedTGB()

	// A customer-created SPC that happens to collide with the deterministic managed name, but is
	// NOT owned by this TGB (no controller owner reference) -- e.g. the customer set up their own
	// CustomerManaged delivery before this reconciler ever ran.
	customerSPC := &secretsstorev1.SecretProviderClass{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "my-svc-443-quic-cid"},
		Spec:       secretsstorev1.SecretProviderClassSpec{Provider: "aws"},
	}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(restMapperWithSPC(true)).WithObjects(tgb, customerSPC, lbcManagedService()).Build()
	r := NewSecretProviderClassReconciler(k8sClient, record.NewFakeRecorder(10), restMapperWithSPC(true), scheme, config.ControllerConfig{}, "us-east-1", logr.Discard(), execMetricsCollector{lbcmetrics.NewMockCollector()})

	// Switching to CustomerManaged means this reconciler no longer wants to manage an SPC for this
	// TGB -- it must NOT delete the customer's unowned, same-named object.
	tgb.Spec.QuicCidEncryptionKeyDelivery = &elbv2api.QuicCidEncryptionKeyDelivery{Mode: elbv2api.QuicCidEncryptionKeyDeliveryModeCustomerManaged}
	assert.NoError(t, k8sClient.Update(context.Background(), tgb))

	err := r.reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "my-tgb"}})
	assert.NoError(t, err)

	spc, err := getSPC(t, r, "ns", "my-svc-443-quic-cid")
	assert.NoError(t, err, "the customer-owned SecretProviderClass must survive")
	assert.Empty(t, spc.GetOwnerReferences(), "the surviving object is still unowned by this TGB")
}

func Test_quicCidRelevantChanged(t *testing.T) {
	withArn := func(arn string) *elbv2api.TargetGroupBinding {
		return &elbv2api.TargetGroupBinding{
			Status: elbv2api.TargetGroupBindingStatus{
				QuicCidEncryption: &elbv2api.TargetGroupBindingQuicCidEncryption{SecretArn: arn},
			},
		}
	}
	withMode := func(mode elbv2api.QuicCidEncryptionKeyDeliveryMode) *elbv2api.TargetGroupBinding {
		tgb := withArn(testSecretArn)
		tgb.Spec.QuicCidEncryptionKeyDelivery = &elbv2api.QuicCidEncryptionKeyDelivery{Mode: mode}
		return tgb
	}

	tests := []struct {
		name   string
		oldTGB *elbv2api.TargetGroupBinding
		newTGB *elbv2api.TargetGroupBinding
		want   bool
	}{
		{
			name:   "no change - both disabled",
			oldTGB: &elbv2api.TargetGroupBinding{},
			newTGB: &elbv2api.TargetGroupBinding{},
			want:   false,
		},
		{
			name:   "no change - same secret arn",
			oldTGB: withArn(testSecretArn),
			newTGB: withArn(testSecretArn),
			want:   false,
		},
		{
			name:   "endpoint-only churn (arn and mode unchanged)",
			oldTGB: withArn(testSecretArn),
			newTGB: withArn(testSecretArn),
			want:   false,
		},
		{
			name:   "encryption enabled - arn appears",
			oldTGB: &elbv2api.TargetGroupBinding{},
			newTGB: withArn(testSecretArn),
			want:   true,
		},
		{
			name:   "encryption disabled - arn removed",
			oldTGB: withArn(testSecretArn),
			newTGB: &elbv2api.TargetGroupBinding{},
			want:   true,
		},
		{
			name:   "secret arn rotated to a different secret",
			oldTGB: withArn(testSecretArn),
			newTGB: withArn(testSecretArn + "-v2"),
			want:   true,
		},
		{
			name:   "key-delivery mode flipped LBCManaged -> CustomerManaged",
			oldTGB: withMode(elbv2api.QuicCidEncryptionKeyDeliveryModeLBCManaged),
			newTGB: withMode(elbv2api.QuicCidEncryptionKeyDeliveryModeCustomerManaged),
			want:   true,
		},
		{
			name:   "nil vs explicit LBCManaged is not a change (both default to LBCManaged)",
			oldTGB: withArn(testSecretArn),
			newTGB: withMode(elbv2api.QuicCidEncryptionKeyDeliveryModeLBCManaged),
			want:   false,
		},
		{
			// Regression for PR #10 review comment #4: ServiceRef must be watched even when arn
			// and mode are unchanged, since managedSecretProviderClassName keys the SPC name off
			// ServiceRef. Missing this meant a TGB re-pointed at a different Service kept the old
			// SPC name forever - the reconciler would never create one for the new identity or
			// clean up the stale one for the old identity.
			name: "ServiceRef.Name changed, arn and mode unchanged",
			oldTGB: func() *elbv2api.TargetGroupBinding {
				tgb := withArn(testSecretArn)
				tgb.Spec.ServiceRef = elbv2api.ServiceReference{Name: "svc-a", Port: intstr.FromInt32(443)}
				return tgb
			}(),
			newTGB: func() *elbv2api.TargetGroupBinding {
				tgb := withArn(testSecretArn)
				tgb.Spec.ServiceRef = elbv2api.ServiceReference{Name: "svc-b", Port: intstr.FromInt32(443)}
				return tgb
			}(),
			want: true,
		},
		{
			name: "ServiceRef.Port changed from numeric to a different numeric, arn and mode unchanged",
			oldTGB: func() *elbv2api.TargetGroupBinding {
				tgb := withArn(testSecretArn)
				tgb.Spec.ServiceRef = elbv2api.ServiceReference{Name: "svc-a", Port: intstr.FromInt32(443)}
				return tgb
			}(),
			newTGB: func() *elbv2api.TargetGroupBinding {
				tgb := withArn(testSecretArn)
				tgb.Spec.ServiceRef = elbv2api.ServiceReference{Name: "svc-a", Port: intstr.FromInt32(8443)}
				return tgb
			}(),
			want: true,
		},
		{
			// Same numeric port, but referenced by name vs number - a different IntOrString value
			// even though it may resolve to the same Service port. quicCidRelevantChanged compares
			// the raw ServiceRef, not the resolved port, so this correctly counts as a change (the
			// resolution happens downstream in managedSecretProviderClassName).
			name: "ServiceRef.Port changed from numeric to named, arn and mode unchanged",
			oldTGB: func() *elbv2api.TargetGroupBinding {
				tgb := withArn(testSecretArn)
				tgb.Spec.ServiceRef = elbv2api.ServiceReference{Name: "svc-a", Port: intstr.FromInt32(443)}
				return tgb
			}(),
			newTGB: func() *elbv2api.TargetGroupBinding {
				tgb := withArn(testSecretArn)
				tgb.Spec.ServiceRef = elbv2api.ServiceReference{Name: "svc-a", Port: intstr.FromString("http3")}
				return tgb
			}(),
			want: true,
		},
		{
			name: "ServiceRef unchanged, only endpoint-irrelevant fields differ - no change",
			oldTGB: func() *elbv2api.TargetGroupBinding {
				tgb := withArn(testSecretArn)
				tgb.Spec.ServiceRef = elbv2api.ServiceReference{Name: "svc-a", Port: intstr.FromInt32(443)}
				return tgb
			}(),
			newTGB: func() *elbv2api.TargetGroupBinding {
				tgb := withArn(testSecretArn)
				tgb.Spec.ServiceRef = elbv2api.ServiceReference{Name: "svc-a", Port: intstr.FromInt32(443)}
				gen := int64(5)
				tgb.Status.ObservedGeneration = &gen
				return tgb
			}(),
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, quicCidRelevantChanged(tt.oldTGB, tt.newTGB))
		})
	}
}

func Test_quicCidRelevantPredicate_Update(t *testing.T) {
	p := quicCidRelevantPredicate()

	relevantOld := lbcManagedTGB()
	relevantNew := lbcManagedTGB()
	relevantNew.Status.QuicCidEncryption = nil // encryption removed -> relevant

	noopOld := lbcManagedTGB()
	noopNew := lbcManagedTGB()
	gen := int64(7)
	noopNew.Status.ObservedGeneration = &gen // non-QUIC status churn (analogous to endpoint updates)

	assert.True(t, p.Update(event.UpdateEvent{ObjectOld: relevantOld, ObjectNew: relevantNew}),
		"a QUIC-CID-relevant change should pass the predicate")
	assert.False(t, p.Update(event.UpdateEvent{ObjectOld: noopOld, ObjectNew: noopNew}),
		"endpoint-only churn should be filtered out")

	// Create and Delete always pass: a new TGB may need an SPC, and a pass-through delete is a
	// harmless no-op (owner-reference GC handles the real teardown).
	assert.True(t, p.Create(event.CreateEvent{Object: lbcManagedTGB()}))
	assert.True(t, p.Delete(event.DeleteEvent{Object: lbcManagedTGB()}))
}
