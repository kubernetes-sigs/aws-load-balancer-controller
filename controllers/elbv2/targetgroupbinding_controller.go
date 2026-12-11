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
	"time"

	discv1 "k8s.io/api/discovery/v1"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/aws-load-balancer-controller/v3/controllers/elbv2/eventhandlers"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/config"
	ctrlerrors "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/error"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/k8s"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/runtime"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/targetgroupbinding"
	"sigs.k8s.io/controller-runtime/pkg/controller"

	"github.com/go-logr/logr"
	lbcmetrics "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/metrics/lbc"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	elbv2api "sigs.k8s.io/aws-load-balancer-controller/v3/apis/elbv2/v1beta1"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/aws/services"
	metricsutil "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/metrics/util"
	elbv2model "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/elbv2"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/shared_utils"
)

const (
	targetGroupBindingFinalizer = "elbv2.k8s.aws/resources"
	controllerName              = "targetGroupBinding"
)

// NewTargetGroupBindingReconciler constructs new targetGroupBindingReconciler
func NewTargetGroupBindingReconciler(k8sClient client.Client, eventRecorder record.EventRecorder, finalizerManager k8s.FinalizerManager,
	tgbResourceManager targetgroupbinding.ResourceManager, config config.ControllerConfig, deferredTargetGroupBindingReconciler DeferredTargetGroupBindingReconciler,
	logger logr.Logger, metricsCollector lbcmetrics.MetricCollector, reconcileCounters *metricsutil.ReconcileCounters, podInformer cache.Informer, elbv2Client services.ELBV2) *targetGroupBindingReconciler {

	return &targetGroupBindingReconciler{
		k8sClient:                            k8sClient,
		eventRecorder:                        eventRecorder,
		finalizerManager:                     finalizerManager,
		tgbResourceManager:                   tgbResourceManager,
		deferredTargetGroupBindingReconciler: deferredTargetGroupBindingReconciler,
		logger:                               logger,
		metricsCollector:                     metricsCollector,
		reconcileCounters:                    reconcileCounters,

		maxConcurrentReconciles:    config.TargetGroupBindingMaxConcurrentReconciles,
		maxExponentialBackoffDelay: config.TargetGroupBindingMaxExponentialBackoffDelay,
		enableEndpointSlices:       config.EnableEndpointSlices,
		podInformer:                podInformer,
		elbv2Client:                elbv2Client,
	}
}

// targetGroupBindingReconciler reconciles a TargetGroupBinding object
type targetGroupBindingReconciler struct {
	k8sClient                            client.Client
	eventRecorder                        record.EventRecorder
	finalizerManager                     k8s.FinalizerManager
	tgbResourceManager                   targetgroupbinding.ResourceManager
	deferredTargetGroupBindingReconciler DeferredTargetGroupBindingReconciler
	logger                               logr.Logger
	metricsCollector                     lbcmetrics.MetricCollector
	reconcileCounters                    *metricsutil.ReconcileCounters
	podInformer                          cache.Informer
	elbv2Client                          services.ELBV2

	maxConcurrentReconciles    int
	maxExponentialBackoffDelay time.Duration
	enableEndpointSlices       bool
}

// +kubebuilder:rbac:groups=elbv2.k8s.aws,resources=targetgroupbindings,verbs=get;list;watch;update;patch;create;delete
// +kubebuilder:rbac:groups=elbv2.k8s.aws,resources=targetgroupbindings/status,verbs=update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods/status,verbs=update;patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=endpoints,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;delete;create;update
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="discovery.k8s.io",resources=endpointslices,verbs=get;list;watch
// +kubebuilder:rbac:groups=secrets-store.csi.x-k8s.io,resources=secretproviderclasses,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=elbv2.k8s.aws,resources=targetgroupbindings/finalizers,verbs=update;patch

func (r *targetGroupBindingReconciler) Reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	r.reconcileCounters.IncrementTGB(req.NamespacedName)
	r.logger.V(1).Info("Reconcile request", "name", req.Name)
	return runtime.HandleReconcileErrorWithCondition(r.reconcile(ctx, req), controllerName, req, r.metricsCollector, r.logger)
}

func (r *targetGroupBindingReconciler) reconcile(ctx context.Context, req reconcile.Request) error {
	tgb := &elbv2api.TargetGroupBinding{}
	var err error
	fetchTargetGroupBindingFn := func() {
		err = r.k8sClient.Get(ctx, req.NamespacedName, tgb)
	}
	r.metricsCollector.ObserveControllerReconcileLatency(controllerName, "fetch_targetGroupBinding", fetchTargetGroupBindingFn)
	if err != nil {
		if apierrors.IsNotFound(err) {
			r.metricsCollector.DeleteControllerReconcileCondition(controllerName, req.Namespace, req.Name)
			return nil
		}
		return err
	}

	if !tgb.DeletionTimestamp.IsZero() {
		if err := r.cleanupTargetGroupBinding(ctx, tgb); err != nil {
			return err
		}
		r.metricsCollector.DeleteControllerReconcileCondition(controllerName, tgb.Namespace, tgb.Name)
		return nil
	}
	return r.reconcileTargetGroupBinding(ctx, tgb)
}

func (r *targetGroupBindingReconciler) reconcileTargetGroupBinding(ctx context.Context, tgb *elbv2api.TargetGroupBinding) error {
	var err error
	finalizerFn := func() {
		err = r.finalizerManager.AddFinalizers(ctx, tgb, targetGroupBindingFinalizer)
	}
	r.metricsCollector.ObserveControllerReconcileLatency(controllerName, "add_finalizers", finalizerFn)
	if err != nil {
		r.eventRecorder.Event(tgb, corev1.EventTypeWarning, k8s.TargetGroupBindingEventReasonFailedAddFinalizer, fmt.Sprintf("Failed add finalizer due to %v", err))
		return ctrlerrors.NewErrorWithMetrics(controllerName, "add_finalizers_error", err, r.metricsCollector)
	}

	var deferred bool
	tgbResourceFn := func() {
		deferred, err = r.tgbResourceManager.Reconcile(ctx, tgb)
	}
	r.metricsCollector.ObserveControllerReconcileLatency(controllerName, "reconcile_targetgroupbinding", tgbResourceFn)
	if err != nil {
		if !runtime.IsRequeueError(err) {
			r.eventRecorder.Event(tgb, corev1.EventTypeWarning, k8s.TargetGroupBindingEventReasonFailedReconcile, fmt.Sprintf("Failed reconcile due to %v", err))
		}
		return ctrlerrors.NewErrorWithMetrics(controllerName, "reconcile_targetgroupbinding_error", err, r.metricsCollector)
	}

	if deferred {
		r.deferredTargetGroupBindingReconciler.Enqueue(tgb)
		// the reconcile pass itself did not fail, so a previously failing TGB must not stay
		// reported as failing for the whole deferral window
		r.metricsCollector.ObserveControllerReconcileCondition(controllerName, tgb.Namespace, tgb.Name, true)
		return nil
	} else {
		r.deferredTargetGroupBindingReconciler.MarkProcessed(tgb)
	}

	updateTargetGroupBindingStatusFn := func() {
		err = r.updateTargetGroupBindingStatus(ctx, tgb)
	}
	r.metricsCollector.ObserveControllerReconcileLatency(controllerName, "update_status", updateTargetGroupBindingStatusFn)
	if err != nil {
		r.eventRecorder.Event(tgb, corev1.EventTypeWarning, k8s.TargetGroupBindingEventReasonFailedUpdateStatus, fmt.Sprintf("Failed update status due to %v", err))
		return ctrlerrors.NewErrorWithMetrics(controllerName, "update_status_error", err, r.metricsCollector)
	}

	r.eventRecorder.Event(tgb, corev1.EventTypeNormal, k8s.TargetGroupBindingEventReasonSuccessfullyReconciled, "Successfully reconciled")
	r.metricsCollector.ObserveControllerReconcileCondition(controllerName, tgb.Namespace, tgb.Name, true)
	return nil
}

func (r *targetGroupBindingReconciler) cleanupTargetGroupBinding(ctx context.Context, tgb *elbv2api.TargetGroupBinding) error {
	if k8s.HasFinalizer(tgb, targetGroupBindingFinalizer) {
		if err := r.tgbResourceManager.Cleanup(ctx, tgb); err != nil {
			r.eventRecorder.Event(tgb, corev1.EventTypeWarning, k8s.TargetGroupBindingEventReasonFailedCleanup, fmt.Sprintf("Failed cleanup due to %v", err))
			if statusErr := r.updateTargetGroupBindingStatusCondition(ctx, tgb, metav1.ConditionFalse, k8s.TargetGroupBindingEventReasonFailedCleanup, err.Error()); statusErr != nil {
				r.logger.Error(statusErr, "failed to update targetGroupBinding status condition")
			}
			return err
		}
		if err := r.finalizerManager.RemoveFinalizers(ctx, tgb, targetGroupBindingFinalizer); err != nil {
			r.eventRecorder.Event(tgb, corev1.EventTypeWarning, k8s.TargetGroupBindingEventReasonFailedRemoveFinalizer, fmt.Sprintf("Failed remove finalizer due to %v", err))
			return err
		}
	}
	return nil
}

func (r *targetGroupBindingReconciler) updateTargetGroupBindingStatus(ctx context.Context, tgb *elbv2api.TargetGroupBinding) error {
	tgbOld := tgb.DeepCopy()
	var needPatch bool

	if aws.ToInt64(tgb.Status.ObservedGeneration) != tgb.Generation {
		tgb.Status.ObservedGeneration = aws.Int64(tgb.Generation)
		needPatch = true
	}

	// Refresh the QUIC CID encryption state from the bound target group.
	quicChanged, err := r.updateQuicCidEncryptionStatus(ctx, tgb)
	if err != nil {
		return err
	}
	if quicChanged {
		needPatch = true
	}

	if !needPatch {
		return nil
	}

	if err := r.k8sClient.Status().Patch(ctx, tgb, client.MergeFrom(tgbOld)); err != nil {
		return errors.Wrapf(err, "failed to update targetGroupBinding status: %v", k8s.NamespacedName(tgb))
	}

	return nil
}

// updateQuicCidEncryptionStatus computes the desired QUIC CID encryption status from the bound
// target group and applies it to tgb.Status only when it differs from the current value. It returns
// true when the status was changed, so the caller can decide whether a patch is needed.
func (r *targetGroupBindingReconciler) updateQuicCidEncryptionStatus(ctx context.Context, tgb *elbv2api.TargetGroupBinding) (bool, error) {
	desired, err := r.computeQuicCidEncryptionStatus(ctx, tgb)
	if err != nil {
		return false, err
	}
	if equality.Semantic.DeepEqual(tgb.Status.QuicCidEncryption, desired) {
		return false, nil
	}
	tgb.Status.QuicCidEncryption = desired
	return true, nil
}

// computeQuicCidEncryptionStatus reads the bound target group's QUIC CID encryption state. It only
// reads for QUIC/TCP_QUIC target groups and returns nil when encryption is not enabled.
func (r *targetGroupBindingReconciler) computeQuicCidEncryptionStatus(ctx context.Context, tgb *elbv2api.TargetGroupBinding) (*elbv2api.TargetGroupBindingQuicCidEncryption, error) {
	if tgb.Spec.TargetGroupProtocol == nil ||
		(*tgb.Spec.TargetGroupProtocol != elbv2model.ProtocolQUIC && *tgb.Spec.TargetGroupProtocol != elbv2model.ProtocolTCP_QUIC) {
		return nil, nil
	}
	// Defensive: skip the readback if the target group isn't resolved to an ARN yet.
	// The mutating webhook normally resolves TargetGroupName to TargetGroupARN at admission.
	if tgb.Spec.TargetGroupARN == "" {
		return nil, nil
	}
	tg, err := shared_utils.GetTargetGroupFromAWS(ctx, r.elbv2Client, tgb)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to read target group for QUIC CID encryption readback: %v", k8s.NamespacedName(tgb))
	}
	if tg == nil || tg.QuicCidEncryption == nil {
		return nil, nil
	}
	qce := tg.QuicCidEncryption
	return &elbv2api.TargetGroupBindingQuicCidEncryption{
		SecretArn:    aws.ToString(qce.SecretArn),
		SecretStatus: string(qce.SecretStatus),
		Reason:       string(qce.Reason),
	}, nil
}

func (r *targetGroupBindingReconciler) updateTargetGroupBindingStatusCondition(ctx context.Context, tgb *elbv2api.TargetGroupBinding, status metav1.ConditionStatus, reason string, message string) error {
	tgbOld := tgb.DeepCopy()

	newCondition := metav1.Condition{
		Type:               "Ready",
		Status:             status,
		LastTransitionTime: metav1.Now(),
		Reason:             reason,
		Message:            message,
		ObservedGeneration: tgb.Generation,
	}

	existingCondition := findCondition(tgb.Status.Conditions, newCondition.Type)
	if existingCondition != nil &&
		existingCondition.Status == newCondition.Status &&
		existingCondition.Reason == newCondition.Reason &&
		existingCondition.Message == newCondition.Message &&
		existingCondition.ObservedGeneration == newCondition.ObservedGeneration {
		return nil
	}

	if existingCondition == nil {
		tgb.Status.Conditions = append(tgb.Status.Conditions, newCondition)
	} else {
		existingCondition.Status = newCondition.Status
		existingCondition.Reason = newCondition.Reason
		existingCondition.Message = newCondition.Message
		existingCondition.ObservedGeneration = newCondition.ObservedGeneration
		existingCondition.LastTransitionTime = newCondition.LastTransitionTime
	}

	if err := r.k8sClient.Status().Patch(ctx, tgb, client.MergeFrom(tgbOld)); err != nil {
		return errors.Wrapf(err, "failed to update targetGroupBinding status: %v", k8s.NamespacedName(tgb))
	}
	return nil
}

func findCondition(conditions []metav1.Condition, conditionType string) *metav1.Condition {
	for i := range conditions {
		if conditions[i].Type == conditionType {
			return &conditions[i]
		}
	}
	return nil
}

func (r *targetGroupBindingReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	if err := r.setupIndexes(ctx, mgr.GetFieldIndexer()); err != nil {
		return err
	}

	svcEventHandler := eventhandlers.NewEnqueueRequestsForServiceEvent(r.k8sClient,
		r.logger.WithName("eventHandlers").WithName("service"))
	nodeEventsHandler := eventhandlers.NewEnqueueRequestsForNodeEvent(r.k8sClient,
		r.logger.WithName("eventHandlers").WithName("node"))
	podEventHandler := eventhandlers.NewEnqueueRequestsForPodEvent(r.logger.WithName("eventHandlers").WithName("pod"))

	var eventHandler handler.EventHandler
	var clientObj client.Object

	if r.enableEndpointSlices {
		clientObj = &discv1.EndpointSlice{}
		eventHandler = eventhandlers.NewEnqueueRequestsForEndpointSlicesEvent(r.k8sClient,
			r.logger.WithName("eventHandlers").WithName("endpointslices"))
	} else {
		clientObj = &corev1.Endpoints{}
		eventHandler = eventhandlers.NewEnqueueRequestsForEndpointsEvent(r.k8sClient,
			r.logger.WithName("eventHandlers").WithName("endpoints"))
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&elbv2api.TargetGroupBinding{}).
		Named(controllerName).
		Watches(&corev1.Service{}, svcEventHandler).
		Watches(clientObj, eventHandler).
		Watches(&corev1.Node{}, nodeEventsHandler).
		WatchesRawSource(&k8s.TypedInformer[*k8s.PodInfo]{Informer: r.podInformer, Handler: podEventHandler}).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: r.maxConcurrentReconciles,
			RateLimiter:             workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](5*time.Millisecond, r.maxExponentialBackoffDelay)}).
		Complete(r)
}

func (r *targetGroupBindingReconciler) setupIndexes(ctx context.Context, fieldIndexer client.FieldIndexer) error {
	if err := fieldIndexer.IndexField(ctx, &elbv2api.TargetGroupBinding{},
		targetgroupbinding.IndexKeyServiceRefName, targetgroupbinding.IndexFuncServiceRefName); err != nil {
		return err
	}
	return nil
}
