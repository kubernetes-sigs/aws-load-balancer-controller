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
	"fmt"
	"strconv"
	"time"

	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	secretsstorev1 "sigs.k8s.io/secrets-store-csi-driver/apis/v1"

	elbv2api "sigs.k8s.io/aws-load-balancer-controller/v3/apis/elbv2/v1beta1"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/config"
	ctrlerrors "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/error"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/k8s"
	lbcmetrics "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/metrics/lbc"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/quiccid"
	lbcruntime "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/runtime"
)

const (
	quicCidSPCControllerName = "quicCidSecretProviderClass"
	// quicCidSPCFieldOwner identifies this controller as the server-side-apply field manager for
	// the SecretProviderClass objects it generates.
	quicCidSPCFieldOwner = "elbv2.k8s.aws/quic-cid-spc"

	// Metric stage labels.
	metricStageFetchTargetGroupBinding = "fetch_targetGroupBinding"
	metricStageApplySPC                = "apply_secretProviderClass"
	metricStageDeleteSPC               = "delete_secretProviderClass"

	// Metric error categories.
	metricErrorBuildSPC  = "build_secretProviderClass_error"
	metricErrorApplySPC  = "apply_secretProviderClass_error"
	metricErrorDeleteSPC = "delete_secretProviderClass_error"
)

// secretProviderClassGVK is the GroupVersionKind of the Secrets Store CSI SecretProviderClass,
// used for dynamic CRD detection (fail-open) by the reconciler.
var secretProviderClassGVK = secretsstorev1.SchemeGroupVersion.WithKind("SecretProviderClass")

// NewSecretProviderClassReconciler constructs a reconciler that delivers the NLB-managed QUIC CID
// encryption key to target pods by generating a Secrets Store CSI SecretProviderClass per
// TargetGroupBinding. It reuses the TargetGroupBinding reconcile-tuning settings since it watches
// TargetGroupBindings.
func NewSecretProviderClassReconciler(k8sClient client.Client, eventRecorder record.EventRecorder,
	restMapper meta.RESTMapper, scheme *k8sruntime.Scheme, cfg config.ControllerConfig, region string,
	logger logr.Logger, metricsCollector lbcmetrics.MetricCollector) *secretProviderClassReconciler {
	return &secretProviderClassReconciler{
		k8sClient:                  k8sClient,
		eventRecorder:              eventRecorder,
		restMapper:                 restMapper,
		scheme:                     scheme,
		region:                     region,
		usePodIdentity:             cfg.QuicCidEncryptionUsePodIdentity,
		logger:                     logger,
		metricsCollector:           metricsCollector,
		maxConcurrentReconciles:    cfg.TargetGroupBindingMaxConcurrentReconciles,
		maxExponentialBackoffDelay: cfg.TargetGroupBindingMaxExponentialBackoffDelay,
	}
}

// secretProviderClassReconciler reconciles a SecretProviderClass for each QUIC-CID-encryption
// TargetGroupBinding using LBC-managed key delivery.
type secretProviderClassReconciler struct {
	k8sClient        client.Client
	eventRecorder    record.EventRecorder
	restMapper       meta.RESTMapper
	scheme           *k8sruntime.Scheme
	region           string
	usePodIdentity   bool
	logger           logr.Logger
	metricsCollector lbcmetrics.MetricCollector

	maxConcurrentReconciles    int
	maxExponentialBackoffDelay time.Duration
}

// This reconciler needs RBAC on secrets-store.csi.x-k8s.io/secretproviderclasses. The
// kubebuilder marker granting it lives alongside the TargetGroupBinding controller's
// markers, because controller-gen does not pick up markers from this package.
func (r *secretProviderClassReconciler) Reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	r.logger.V(1).Info("Reconcile request", "name", req.Name)
	return lbcruntime.HandleReconcileError(r.reconcile(ctx, req), r.logger)
}

func (r *secretProviderClassReconciler) reconcile(ctx context.Context, req reconcile.Request) error {
	tgb := &elbv2api.TargetGroupBinding{}
	var err error
	fetchFn := func() {
		err = r.k8sClient.Get(ctx, req.NamespacedName, tgb)
	}
	r.metricsCollector.ObserveControllerReconcileLatency(quicCidSPCControllerName, metricStageFetchTargetGroupBinding, fetchFn)
	if err != nil {
		return client.IgnoreNotFound(err)
	}

	// A generated SecretProviderClass is owned by the TargetGroupBinding, so Kubernetes garbage
	// collection removes it when the TGB is deleted; nothing to do here.
	if !tgb.DeletionTimestamp.IsZero() {
		return nil
	}

	// The TGB may no longer want an LBC-managed SPC (encryption disabled or CustomerManaged mode).
	// Remove any SPC we previously generated.
	if !needsManagedSecretProviderClass(tgb) {
		return r.deleteManagedSecretProviderClassIfPresent(ctx, tgb)
	}

	// Fail-open: the Secrets Store CSI driver is an optional prerequisite. If its CRD is not
	// installed we skip delivery rather than blocking; targets serve unencrypted connection IDs
	// until the driver is present.
	if !r.isSecretProviderClassCRDAvailable() {
		r.logger.Info("SecretProviderClass CRD not installed; skipping QUIC CID key delivery (fail-open)",
			"targetGroupBinding", k8s.NamespacedName(tgb))
		r.eventRecorder.Event(tgb, corev1.EventTypeWarning, "SecretsStoreCSIDriverMissing",
			"Secrets Store CSI driver (SecretProviderClass CRD) is not installed; skipping QUIC CID encryption key delivery. "+
				"Targets will serve unencrypted connection IDs until the driver is installed.")
		return nil
	}

	return r.reconcileManagedSecretProviderClass(ctx, tgb)
}

func (r *secretProviderClassReconciler) reconcileManagedSecretProviderClass(ctx context.Context, tgb *elbv2api.TargetGroupBinding) error {
	spcName, err := r.managedSecretProviderClassName(ctx, tgb)
	if err != nil {
		return ctrlerrors.NewErrorWithMetrics(quicCidSPCControllerName, metricErrorBuildSPC,
			errors.Wrapf(err, "failed to resolve Service port for %v", k8s.NamespacedName(tgb)), r.metricsCollector)
	}

	spc, err := quiccid.BuildSecretProviderClass(tgb.Namespace, spcName, tgb.Status.QuicCidEncryption.SecretArn, r.region, r.usePodIdentity)
	if err != nil {
		return ctrlerrors.NewErrorWithMetrics(quicCidSPCControllerName, metricErrorBuildSPC,
			errors.Wrapf(err, "failed to build SecretProviderClass for %v", k8s.NamespacedName(tgb)), r.metricsCollector)
	}
	if err := controllerutil.SetControllerReference(tgb, spc, r.scheme); err != nil {
		return ctrlerrors.NewErrorWithMetrics(quicCidSPCControllerName, metricErrorBuildSPC,
			errors.Wrapf(err, "failed to set owner reference on SecretProviderClass for %v", k8s.NamespacedName(tgb)), r.metricsCollector)
	}

	// Capture the current resourceVersion so we can tell whether the server-side apply actually
	// changed the object. Server-side apply is declarative and idempotent: a no-op apply does not
	// bump resourceVersion, so comparing before/after lets us gate the success event on a real
	// change (create or diff) and avoid emitting an identical Normal event on every TGB reconcile
	// (endpoint churn, status, resync). The apply itself stays unconditional.
	existingResourceVersion := ""
	existing := &secretsstorev1.SecretProviderClass{}
	if getErr := r.k8sClient.Get(ctx, client.ObjectKeyFromObject(spc), existing); getErr == nil {
		existingResourceVersion = existing.GetResourceVersion()
	} else if !apierrors.IsNotFound(getErr) {
		return ctrlerrors.NewErrorWithMetrics(quicCidSPCControllerName, metricErrorApplySPC,
			errors.Wrapf(getErr, "failed to get SecretProviderClass %s/%s", spc.GetNamespace(), spc.GetName()), r.metricsCollector)
	}

	applyFn := func() {
		err = r.k8sClient.Patch(ctx, spc, client.Apply, client.FieldOwner(quicCidSPCFieldOwner), client.ForceOwnership)
	}
	r.metricsCollector.ObserveControllerReconcileLatency(quicCidSPCControllerName, metricStageApplySPC, applyFn)
	if err != nil {
		r.eventRecorder.Event(tgb, corev1.EventTypeWarning, "FailedReconcileSecretProviderClass",
			fmt.Sprintf("Failed to apply SecretProviderClass due to %v", err))
		return ctrlerrors.NewErrorWithMetrics(quicCidSPCControllerName, metricErrorApplySPC,
			errors.Wrapf(err, "failed to apply SecretProviderClass %s/%s", spc.GetNamespace(), spc.GetName()), r.metricsCollector)
	}

	r.logger.V(1).Info("reconciled SecretProviderClass for QUIC CID key delivery",
		"targetGroupBinding", k8s.NamespacedName(tgb), "secretProviderClass", spc.GetName())

	// Only event on an actual change to keep steady-state reconciles quiet.
	if spc.GetResourceVersion() != existingResourceVersion {
		r.eventRecorder.Event(tgb, corev1.EventTypeNormal, "SuccessfullyReconciledSecretProviderClass",
			fmt.Sprintf("Successfully reconciled SecretProviderClass %s for QUIC CID encryption key delivery", spc.GetName()))
	}
	return nil
}

// managedSecretProviderClassName resolves the SecretProviderClass name for a TargetGroupBinding's
// (service, port) identity, consistently for both create and delete.
func (r *secretProviderClassReconciler) managedSecretProviderClassName(ctx context.Context, tgb *elbv2api.TargetGroupBinding) (string, error) {
	svc := &corev1.Service{}
	svcKey := client.ObjectKey{Namespace: tgb.Namespace, Name: tgb.Spec.ServiceRef.Name}
	if err := r.k8sClient.Get(ctx, svcKey, svc); err != nil {
		return "", errors.Wrapf(err, "failed to get Service %v referenced by TargetGroupBinding", svcKey)
	}
	svcPort, err := k8s.LookupServicePort(svc, tgb.Spec.ServiceRef.Port)
	if err != nil {
		return "", errors.Wrapf(err, "failed to resolve port %v on Service %v", tgb.Spec.ServiceRef.Port, svcKey)
	}
	return quiccid.SecretProviderClassName(tgb.Spec.ServiceRef.Name, strconv.FormatInt(int64(svcPort.Port), 10)), nil
}

func (r *secretProviderClassReconciler) deleteManagedSecretProviderClassIfPresent(ctx context.Context, tgb *elbv2api.TargetGroupBinding) error {
	// If the CRD is not served there is nothing we could have created.
	if !r.isSecretProviderClassCRDAvailable() {
		return nil
	}
	spcName, err := r.managedSecretProviderClassName(ctx, tgb)
	if err != nil {
		r.logger.Info("could not resolve Service port while locating managed SecretProviderClass for cleanup; skipping",
			"targetGroupBinding", k8s.NamespacedName(tgb), "error", err.Error())
		return nil
	}
	spcKey := client.ObjectKey{
		Namespace: tgb.Namespace,
		Name:      spcName,
	}

	existing := &secretsstorev1.SecretProviderClass{}
	var getErr error
	getFn := func() {
		getErr = r.k8sClient.Get(ctx, spcKey, existing)
	}
	r.metricsCollector.ObserveControllerReconcileLatency(quicCidSPCControllerName, metricStageDeleteSPC, getFn)
	if getErr != nil {
		return client.IgnoreNotFound(getErr)
	}
	if !metav1.IsControlledBy(existing, tgb) {
		r.logger.V(1).Info("SecretProviderClass with the managed name is not owned by this TargetGroupBinding; leaving it alone",
			"targetGroupBinding", k8s.NamespacedName(tgb), "secretProviderClass", spcKey)
		return nil
	}

	var deleteErr error
	deleteFn := func() {
		deleteErr = r.k8sClient.Delete(ctx, existing)
	}
	r.metricsCollector.ObserveControllerReconcileLatency(quicCidSPCControllerName, metricStageDeleteSPC, deleteFn)
	if deleteErr = client.IgnoreNotFound(deleteErr); deleteErr != nil {
		return ctrlerrors.NewErrorWithMetrics(quicCidSPCControllerName, metricErrorDeleteSPC, deleteErr, r.metricsCollector)
	}
	return nil
}

// isSecretProviderClassCRDAvailable reports whether the Secrets Store CSI SecretProviderClass CRD
// is served by the cluster. The manager's RESTMapper is dynamic, so a driver installed after start
// is detected on a later reconcile without a controller restart.
func (r *secretProviderClassReconciler) isSecretProviderClassCRDAvailable() bool {
	_, err := r.restMapper.RESTMapping(secretProviderClassGVK.GroupKind(), secretProviderClassGVK.Version)
	return err == nil
}

// needsManagedSecretProviderClass reports whether the controller should generate and maintain a
// SecretProviderClass for the given TargetGroupBinding.
func needsManagedSecretProviderClass(tgb *elbv2api.TargetGroupBinding) bool {
	// Encryption must be enabled: the secret ARN is surfaced on status only when it is.
	if tgb.Status.QuicCidEncryption == nil || tgb.Status.QuicCidEncryption.SecretArn == "" {
		return false
	}
	// Only LBC-managed delivery generates an SPC.
	if effectiveKeyDeliveryMode(tgb) != elbv2api.QuicCidEncryptionKeyDeliveryModeLBCManaged {
		return false
	}
	return true
}

// effectiveKeyDeliveryMode applies the consumer-side default: an omitted key-delivery block (or an
// empty mode) means LBCManaged. Defaulting here (rather than on the CRD) avoids stamping the block
// onto every TargetGroupBinding.
func effectiveKeyDeliveryMode(tgb *elbv2api.TargetGroupBinding) elbv2api.QuicCidEncryptionKeyDeliveryMode {
	kd := tgb.Spec.QuicCidEncryptionKeyDelivery
	if kd == nil || kd.Mode == "" {
		return elbv2api.QuicCidEncryptionKeyDeliveryModeLBCManaged
	}
	return kd.Mode
}

// quicCidSecretArn returns the QUIC CID encryption secret ARN surfaced on the TargetGroupBinding
// status, or "" when encryption is not enabled (the ARN is only populated on status when it is).
func quicCidSecretArn(tgb *elbv2api.TargetGroupBinding) string {
	if tgb.Status.QuicCidEncryption == nil {
		return ""
	}
	return tgb.Status.QuicCidEncryption.SecretArn
}

// quicCidRelevantChanged reports whether a TargetGroupBinding update touched a field that affects
// the managed SecretProviderClass: the QUIC CID secret ARN, the key-delivery mode, or ServiceRef
// (which changes the SPC name). Everything else - chiefly endpoint churn - has no bearing on the SPC.
func quicCidRelevantChanged(oldTGB, newTGB *elbv2api.TargetGroupBinding) bool {
	return quicCidSecretArn(oldTGB) != quicCidSecretArn(newTGB) ||
		effectiveKeyDeliveryMode(oldTGB) != effectiveKeyDeliveryMode(newTGB) ||
		oldTGB.Spec.ServiceRef != newTGB.Spec.ServiceRef
}

// quicCidRelevantPredicate filters the TargetGroupBinding watch so the controller only reconciles on
// updates that change a SecretProviderClass-relevant field. A TGB's status churns constantly as
// endpoints are added and removed; those updates never touch the QUIC CID secret ARN or the
// key-delivery mode, so reconciling on them only issues no-op server-side applies against the
// apiserver. Create and Delete pass through: a new TGB may need an SPC, and while owner-reference GC
// already removes the SPC on TGB deletion, a pass-through reconcile there is a harmless no-op. The
// periodic resync still re-lists and reconciles everything regardless of this filter, so it remains
// a correctness safety net.
func quicCidRelevantPredicate() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldTGB, ok := e.ObjectOld.(*elbv2api.TargetGroupBinding)
			if !ok {
				return true
			}
			newTGB, ok := e.ObjectNew.(*elbv2api.TargetGroupBinding)
			if !ok {
				return true
			}
			return quicCidRelevantChanged(oldTGB, newTGB)
		},
	}
}

func (r *secretProviderClassReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// The TargetGroupBinding is the primary watched resource. A predicate narrows that watch to
	// QUIC-CID-relevant changes (secret ARN / key-delivery mode) so endpoint-only status churn does
	// not enqueue no-op reconciles.
	ctrlBuilder := ctrl.NewControllerManagedBy(mgr).
		For(&elbv2api.TargetGroupBinding{}, builder.WithPredicates(quicCidRelevantPredicate())).
		Named(quicCidSPCControllerName).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: r.maxConcurrentReconciles,
			RateLimiter:             workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](5*time.Millisecond, r.maxExponentialBackoffDelay),
		})

	// Owns(SecretProviderClass) gives prompt self-heal: because the generated SPC carries an
	// owner reference back to its TargetGroupBinding, an out-of-band delete or drift of the SPC
	// re-enqueues the owning TGB and the SPC is recreated immediately
	if r.isSecretProviderClassCRDAvailable() {
		ctrlBuilder = ctrlBuilder.Owns(&secretsstorev1.SecretProviderClass{})
	}

	return ctrlBuilder.Complete(r)
}
