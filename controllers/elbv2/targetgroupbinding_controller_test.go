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
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	elbv2sdk "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	elbv2types "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	"github.com/golang/mock/gomock"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	elbv2api "sigs.k8s.io/aws-load-balancer-controller/v3/apis/elbv2/v1beta1"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/aws/services"
	metricsutil "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/metrics/util"
	elbv2model "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/elbv2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	testclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/k8s"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/targetgroupbinding"
)

// --- Mocks ---

type mockDeferredReconciler struct{}

func (m *mockDeferredReconciler) Enqueue(tgb *elbv2api.TargetGroupBinding)       {}
func (m *mockDeferredReconciler) MarkProcessed(tgb *elbv2api.TargetGroupBinding) {}
func (m *mockDeferredReconciler) Run()                                           {}

type mockMetricCollector struct{}

func (m *mockMetricCollector) ObservePodReadinessGateReady(namespace string, tgbName string, duration time.Duration) {
}
func (m *mockMetricCollector) ObserveQUICTargetMissingServerId(namespace string, tgbName string) {}
func (m *mockMetricCollector) ObserveControllerReconcileError(controller string, errorType string) {
}
func (m *mockMetricCollector) ObserveControllerReconcileCondition(controller string, namespace string, name string, reconciled bool) {
}
func (m *mockMetricCollector) DeleteControllerReconcileCondition(controller string, namespace string, name string) {
}
func (m *mockMetricCollector) ObserveLoadBalancerResourceCount(controller string, namespace string, name string, resource string, count int) {
}
func (m *mockMetricCollector) DeleteLoadBalancerResourceCount(controller string, namespace string, name string) {
}
func (m *mockMetricCollector) ObserveControllerReconcileLatency(controller string, stage string, fn func()) {
	fn()
}
func (m *mockMetricCollector) ObserveWebhookValidationError(webhookName string, errorType string) {}
func (m *mockMetricCollector) ObserveWebhookMutationError(webhookName string, errorType string)   {}
func (m *mockMetricCollector) StartCollectTopTalkers(ctx context.Context)                         {}
func (m *mockMetricCollector) StartCollectCacheSize(ctx context.Context)                          {}

// recordedCondition captures the arguments of a reconcile-condition observation/deletion.
type recordedCondition struct {
	controller string
	namespace  string
	name       string
	reconciled bool
}

// recordingMetricCollector records the reconcile-condition calls so tests can assert on the
// per-resource condition metric, delegating every other method to mockMetricCollector.
type recordingMetricCollector struct {
	mockMetricCollector
	conditions []recordedCondition
	deletes    []recordedCondition
}

func (m *recordingMetricCollector) ObserveControllerReconcileCondition(controller string, namespace string, name string, reconciled bool) {
	m.conditions = append(m.conditions, recordedCondition{controller, namespace, name, reconciled})
}

func (m *recordingMetricCollector) DeleteControllerReconcileCondition(controller string, namespace string, name string) {
	m.deletes = append(m.deletes, recordedCondition{controller: controller, namespace: namespace, name: name})
}

// --- Test ---

func TestTargetGroupBindingReconciler_Delete_Stuck(t *testing.T) {
	scheme := runtime.NewScheme()
	clientgoscheme.AddToScheme(scheme)
	elbv2api.AddToScheme(scheme)

	tgb := &elbv2api.TargetGroupBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-tgb",
			Namespace:  "default",
			Finalizers: []string{"elbv2.k8s.aws/resources"},
			DeletionTimestamp: &metav1.Time{
				Time: time.Now(),
			},
		},
		Spec: elbv2api.TargetGroupBindingSpec{
			TargetGroupARN: "arn:aws:elasticloadbalancing:us-west-2:123456789012:targetgroup/test/123",
		},
	}

	k8sClient := testclient.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(tgb).WithRuntimeObjects(tgb).Build()

	// Setup Mocks
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockFinalizerManager := k8s.NewMockFinalizerManager(ctrl)
	mockFinalizerManager.EXPECT().RemoveFinalizers(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	mockResMgr := targetgroupbinding.NewMockResourceManager(ctrl)
	mockResMgr.EXPECT().Cleanup(gomock.Any(), gomock.Any()).Return(errors.New("cleanup failed due to AWS error"))

	reconciler := &targetGroupBindingReconciler{
		k8sClient:                            k8sClient,
		eventRecorder:                        record.NewFakeRecorder(10),
		finalizerManager:                     mockFinalizerManager,
		tgbResourceManager:                   mockResMgr,
		deferredTargetGroupBindingReconciler: &mockDeferredReconciler{},
		logger:                               log.Log.WithName("controllers").WithName("TargetGroupBinding"),
		metricsCollector:                     &mockMetricCollector{},
		reconcileCounters:                    metricsutil.NewReconcileCounters(),
	}

	req := reconcile.Request{
		NamespacedName: client.ObjectKey{
			Namespace: "default",
			Name:      "test-tgb",
		},
	}

	// EXECUTE
	_, err := reconciler.Reconcile(context.Background(), req)

	// VERIFY
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "cleanup failed due to AWS error")

	// Verify Status
	updatedTGB := &elbv2api.TargetGroupBinding{}
	err = k8sClient.Get(context.Background(), req.NamespacedName, updatedTGB)
	assert.NoError(t, err)

	assert.NotEmpty(t, updatedTGB.Status.Conditions)
	if len(updatedTGB.Status.Conditions) > 0 {
		condition := updatedTGB.Status.Conditions[0]
		assert.Equal(t, "Ready", condition.Type)
		assert.Equal(t, metav1.ConditionFalse, condition.Status)
		assert.Equal(t, "FailedCleanup", condition.Reason)
		assert.Equal(t, "cleanup failed due to AWS error", condition.Message)
	}
}

func TestTargetGroupBindingReconciler_Reconcile_FailedReconcile(t *testing.T) {
	scheme := runtime.NewScheme()
	clientgoscheme.AddToScheme(scheme)
	elbv2api.AddToScheme(scheme)

	tgb := &elbv2api.TargetGroupBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-tgb",
			Namespace: "default",
		},
		Spec: elbv2api.TargetGroupBindingSpec{
			TargetGroupARN: "arn:aws:elasticloadbalancing:us-west-2:123456789012:targetgroup/test/123",
		},
	}

	k8sClient := testclient.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(tgb).WithRuntimeObjects(tgb).Build()

	// Setup Mocks
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockFinalizerManager := k8s.NewMockFinalizerManager(ctrl)
	mockFinalizerManager.EXPECT().AddFinalizers(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

	mockResMgr := targetgroupbinding.NewMockResourceManager(ctrl)
	mockResMgr.EXPECT().Reconcile(gomock.Any(), gomock.Any()).Return(false, errors.New("target group not found"))

	fakeRecorder := record.NewFakeRecorder(10)

	reconciler := &targetGroupBindingReconciler{
		k8sClient:                            k8sClient,
		eventRecorder:                        fakeRecorder,
		finalizerManager:                     mockFinalizerManager,
		tgbResourceManager:                   mockResMgr,
		deferredTargetGroupBindingReconciler: &mockDeferredReconciler{},
		logger:                               log.Log.WithName("controllers").WithName("TargetGroupBinding"),
		metricsCollector:                     &mockMetricCollector{},
		reconcileCounters:                    metricsutil.NewReconcileCounters(),
	}

	req := reconcile.Request{
		NamespacedName: client.ObjectKey{
			Namespace: "default",
			Name:      "test-tgb",
		},
	}

	// EXECUTE
	_, err := reconciler.Reconcile(context.Background(), req)

	// VERIFY
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "target group not found")

	// Verify FailedReconcile event was emitted
	select {
	case event := <-fakeRecorder.Events:
		assert.Contains(t, event, "FailedReconcile")
		assert.Contains(t, event, "target group not found")
	default:
		t.Fatal("expected FailedReconcile event but none was emitted")
	}
}

func TestTargetGroupBindingReconciler_Reconcile_Success(t *testing.T) {
	scheme := runtime.NewScheme()
	clientgoscheme.AddToScheme(scheme)
	elbv2api.AddToScheme(scheme)

	tgb := &elbv2api.TargetGroupBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-tgb",
			Namespace: "default",
		},
		Spec: elbv2api.TargetGroupBindingSpec{
			TargetGroupARN: "arn:aws:elasticloadbalancing:us-west-2:123456789012:targetgroup/test/123",
		},
	}

	k8sClient := testclient.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(tgb).WithRuntimeObjects(tgb).Build()

	// Setup Mocks
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockFinalizerManager := k8s.NewMockFinalizerManager(ctrl)
	mockFinalizerManager.EXPECT().AddFinalizers(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

	mockResMgr := targetgroupbinding.NewMockResourceManager(ctrl)
	mockResMgr.EXPECT().Reconcile(gomock.Any(), gomock.Any()).Return(false, nil)

	fakeRecorder := record.NewFakeRecorder(10)

	metricsCollector := &recordingMetricCollector{}
	reconciler := &targetGroupBindingReconciler{
		k8sClient:                            k8sClient,
		eventRecorder:                        fakeRecorder,
		finalizerManager:                     mockFinalizerManager,
		tgbResourceManager:                   mockResMgr,
		deferredTargetGroupBindingReconciler: &mockDeferredReconciler{},
		logger:                               log.Log.WithName("controllers").WithName("TargetGroupBinding"),
		metricsCollector:                     metricsCollector,
		reconcileCounters:                    metricsutil.NewReconcileCounters(),
	}

	req := reconcile.Request{
		NamespacedName: client.ObjectKey{
			Namespace: "default",
			Name:      "test-tgb",
		},
	}

	// EXECUTE
	_, err := reconciler.Reconcile(context.Background(), req)

	// VERIFY
	assert.NoError(t, err)

	// Verify SuccessfullyReconciled event was emitted
	select {
	case event := <-fakeRecorder.Events:
		assert.Contains(t, event, "SuccessfullyReconciled")
		assert.Contains(t, event, "Successfully reconciled")
	default:
		t.Fatal("expected SuccessfullyReconciled event but none was emitted")
	}

	// a successful reconcile marks the resource's condition as healthy
	assert.Equal(t, []recordedCondition{{controller: "targetGroupBinding", namespace: "default", name: "test-tgb", reconciled: true}}, metricsCollector.conditions)
	assert.Empty(t, metricsCollector.deletes)
}

// TestTargetGroupBindingReconciler_Reconcile_NotFound covers the branch where the TGB has already
// been deleted: the fetch returns NotFound and the reconcile drops the condition series.
func TestTargetGroupBindingReconciler_Reconcile_NotFound(t *testing.T) {
	scheme := runtime.NewScheme()
	clientgoscheme.AddToScheme(scheme)
	elbv2api.AddToScheme(scheme)

	// no TGB seeded into the client, so the Get returns NotFound
	k8sClient := testclient.NewClientBuilder().WithScheme(scheme).Build()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	metricsCollector := &recordingMetricCollector{}
	reconciler := &targetGroupBindingReconciler{
		k8sClient:                            k8sClient,
		eventRecorder:                        record.NewFakeRecorder(10),
		finalizerManager:                     k8s.NewMockFinalizerManager(ctrl),
		tgbResourceManager:                   targetgroupbinding.NewMockResourceManager(ctrl),
		deferredTargetGroupBindingReconciler: &mockDeferredReconciler{},
		logger:                               log.Log.WithName("controllers").WithName("TargetGroupBinding"),
		metricsCollector:                     metricsCollector,
		reconcileCounters:                    metricsutil.NewReconcileCounters(),
	}

	req := reconcile.Request{
		NamespacedName: client.ObjectKey{Namespace: "default", Name: "gone-tgb"},
	}

	_, err := reconciler.Reconcile(context.Background(), req)

	assert.NoError(t, err)
	assert.Empty(t, metricsCollector.conditions)
	assert.Equal(t, []recordedCondition{{controller: "targetGroupBinding", namespace: "default", name: "gone-tgb"}}, metricsCollector.deletes)
}

// TestTargetGroupBindingReconciler_Reconcile_CleanupSuccess covers a successful delete: after
// cleanup the condition series must be removed.
func TestTargetGroupBindingReconciler_Reconcile_CleanupSuccess(t *testing.T) {
	scheme := runtime.NewScheme()
	clientgoscheme.AddToScheme(scheme)
	elbv2api.AddToScheme(scheme)

	tgb := &elbv2api.TargetGroupBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-tgb",
			Namespace:         "default",
			Finalizers:        []string{"elbv2.k8s.aws/resources"},
			DeletionTimestamp: &metav1.Time{Time: time.Now()},
		},
		Spec: elbv2api.TargetGroupBindingSpec{
			TargetGroupARN: "arn:aws:elasticloadbalancing:us-west-2:123456789012:targetgroup/test/123",
		},
	}

	k8sClient := testclient.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(tgb).WithRuntimeObjects(tgb).Build()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockFinalizerManager := k8s.NewMockFinalizerManager(ctrl)
	mockFinalizerManager.EXPECT().RemoveFinalizers(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

	mockResMgr := targetgroupbinding.NewMockResourceManager(ctrl)
	mockResMgr.EXPECT().Cleanup(gomock.Any(), gomock.Any()).Return(nil)

	metricsCollector := &recordingMetricCollector{}
	reconciler := &targetGroupBindingReconciler{
		k8sClient:                            k8sClient,
		eventRecorder:                        record.NewFakeRecorder(10),
		finalizerManager:                     mockFinalizerManager,
		tgbResourceManager:                   mockResMgr,
		deferredTargetGroupBindingReconciler: &mockDeferredReconciler{},
		logger:                               log.Log.WithName("controllers").WithName("TargetGroupBinding"),
		metricsCollector:                     metricsCollector,
		reconcileCounters:                    metricsutil.NewReconcileCounters(),
	}

	req := reconcile.Request{
		NamespacedName: client.ObjectKey{Namespace: "default", Name: "test-tgb"},
	}

	_, err := reconciler.Reconcile(context.Background(), req)

	assert.NoError(t, err)
	assert.Empty(t, metricsCollector.conditions)
	assert.Equal(t, []recordedCondition{{controller: "targetGroupBinding", namespace: "default", name: "test-tgb"}}, metricsCollector.deletes)
}

// TestTargetGroupBindingReconciler_Reconcile_Deferred covers a deferred reconcile: the pass itself
// did not fail, so the condition must be marked healthy even though the work is enqueued.
func TestTargetGroupBindingReconciler_Reconcile_Deferred(t *testing.T) {
	scheme := runtime.NewScheme()
	clientgoscheme.AddToScheme(scheme)
	elbv2api.AddToScheme(scheme)

	tgb := &elbv2api.TargetGroupBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-tgb",
			Namespace: "default",
		},
		Spec: elbv2api.TargetGroupBindingSpec{
			TargetGroupARN: "arn:aws:elasticloadbalancing:us-west-2:123456789012:targetgroup/test/123",
		},
	}

	k8sClient := testclient.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(tgb).WithRuntimeObjects(tgb).Build()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockFinalizerManager := k8s.NewMockFinalizerManager(ctrl)
	mockFinalizerManager.EXPECT().AddFinalizers(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

	mockResMgr := targetgroupbinding.NewMockResourceManager(ctrl)
	mockResMgr.EXPECT().Reconcile(gomock.Any(), gomock.Any()).Return(true, nil)

	metricsCollector := &recordingMetricCollector{}
	reconciler := &targetGroupBindingReconciler{
		k8sClient:                            k8sClient,
		eventRecorder:                        record.NewFakeRecorder(10),
		finalizerManager:                     mockFinalizerManager,
		tgbResourceManager:                   mockResMgr,
		deferredTargetGroupBindingReconciler: &mockDeferredReconciler{},
		logger:                               log.Log.WithName("controllers").WithName("TargetGroupBinding"),
		metricsCollector:                     metricsCollector,
		reconcileCounters:                    metricsutil.NewReconcileCounters(),
	}

	req := reconcile.Request{
		NamespacedName: client.ObjectKey{Namespace: "default", Name: "test-tgb"},
	}

	_, err := reconciler.Reconcile(context.Background(), req)

	assert.NoError(t, err)
	assert.Equal(t, []recordedCondition{{controller: "targetGroupBinding", namespace: "default", name: "test-tgb", reconciled: true}}, metricsCollector.conditions)
	assert.Empty(t, metricsCollector.deletes)
}

const testQuicTGARN = "arn:aws:elasticloadbalancing:us-west-2:123456789012:targetgroup/quic/123"

func quicProtocolPtr() *elbv2model.Protocol {
	p := elbv2model.ProtocolQUIC
	return &p
}

func Test_targetGroupBindingReconciler_computeQuicCidEncryptionStatus(t *testing.T) {
	tcpProtocol := elbv2model.ProtocolTCP
	tests := []struct {
		name           string
		protocol       *elbv2model.Protocol
		tgARN          string
		describeTGs    []elbv2types.TargetGroup
		describeErr    error
		expectDescribe bool
		want           *elbv2api.TargetGroupBindingQuicCidEncryption
		wantErr        bool
	}{
		{
			name:           "QUIC target group with active encryption",
			protocol:       quicProtocolPtr(),
			tgARN:          testQuicTGARN,
			expectDescribe: true,
			describeTGs: []elbv2types.TargetGroup{
				{
					TargetGroupArn: awssdk.String(testQuicTGARN),
					QuicCidEncryption: &elbv2types.QuicCidEncryption{
						SecretArn:    awssdk.String("arn:aws:secretsmanager:us-west-2:123456789012:secret:nlb-quic"),
						SecretStatus: elbv2types.QuicCidEncryptionSecretStatusEnumActive,
					},
				},
			},
			want: &elbv2api.TargetGroupBindingQuicCidEncryption{
				SecretArn:    "arn:aws:secretsmanager:us-west-2:123456789012:secret:nlb-quic",
				SecretStatus: "active",
			},
		},
		{
			name:           "QUIC target group with impaired encryption reports reason",
			protocol:       quicProtocolPtr(),
			tgARN:          testQuicTGARN,
			expectDescribe: true,
			describeTGs: []elbv2types.TargetGroup{
				{
					TargetGroupArn: awssdk.String(testQuicTGARN),
					QuicCidEncryption: &elbv2types.QuicCidEncryption{
						SecretArn:    awssdk.String("arn:aws:secretsmanager:us-west-2:123456789012:secret:nlb-quic"),
						SecretStatus: elbv2types.QuicCidEncryptionSecretStatusEnumImpaired,
						Reason:       elbv2types.QuicCidEncryptionSecretReasonEnumSecretDeleted,
					},
				},
			},
			want: &elbv2api.TargetGroupBindingQuicCidEncryption{
				SecretArn:    "arn:aws:secretsmanager:us-west-2:123456789012:secret:nlb-quic",
				SecretStatus: "impaired",
				Reason:       "Secret.Deleted",
			},
		},
		{
			name:           "QUIC target group without encryption returns nil",
			protocol:       quicProtocolPtr(),
			tgARN:          testQuicTGARN,
			expectDescribe: true,
			describeTGs: []elbv2types.TargetGroup{
				{TargetGroupArn: awssdk.String(testQuicTGARN)},
			},
			want: nil,
		},
		{
			name:           "non-QUIC target group is skipped without an AWS call",
			protocol:       &tcpProtocol,
			tgARN:          testQuicTGARN,
			expectDescribe: false,
			want:           nil,
		},
		{
			name:           "nil protocol is skipped without an AWS call",
			protocol:       nil,
			tgARN:          testQuicTGARN,
			expectDescribe: false,
			want:           nil,
		},
		{
			name:           "missing target group ARN is skipped without an AWS call",
			protocol:       quicProtocolPtr(),
			tgARN:          "",
			expectDescribe: false,
			want:           nil,
		},
		{
			name:           "describe error is propagated",
			protocol:       quicProtocolPtr(),
			tgARN:          testQuicTGARN,
			expectDescribe: true,
			describeErr:    errors.New("AWS describe failed"),
			wantErr:        true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockELBV2 := services.NewMockELBV2(ctrl)
			if tt.expectDescribe {
				mockELBV2.EXPECT().AssumeRole(gomock.Any(), gomock.Any(), gomock.Any()).Return(mockELBV2, nil)
				mockELBV2.EXPECT().DescribeTargetGroupsAsList(gomock.Any(), gomock.Any()).Return(tt.describeTGs, tt.describeErr)
			}

			r := &targetGroupBindingReconciler{
				elbv2Client: mockELBV2,
				logger:      log.Log.WithName("test"),
			}
			tgb := &elbv2api.TargetGroupBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "tgb", Namespace: "default"},
				Spec: elbv2api.TargetGroupBindingSpec{
					TargetGroupARN:      tt.tgARN,
					TargetGroupProtocol: tt.protocol,
				},
			}

			got, err := r.computeQuicCidEncryptionStatus(context.Background(), tgb)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// Test_targetGroupBindingReconciler_updateTargetGroupBindingStatus_patchesOnlyOnDrift verifies the
// status is patched only when it actually changes (generation or QUIC CID encryption state), so
// steady-state reconciles do not hammer the TargetGroupBinding with no-op updates/events.
func Test_targetGroupBindingReconciler_updateTargetGroupBindingStatus_patchesOnlyOnDrift(t *testing.T) {
	scheme := runtime.NewScheme()
	clientgoscheme.AddToScheme(scheme)
	elbv2api.AddToScheme(scheme)

	tgb := &elbv2api.TargetGroupBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "quic-tgb",
			Namespace:  "default",
			Generation: 1,
		},
		Spec: elbv2api.TargetGroupBindingSpec{
			TargetGroupARN:      testQuicTGARN,
			TargetGroupProtocol: quicProtocolPtr(),
		},
	}
	k8sClient := testclient.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(tgb).WithRuntimeObjects(tgb).Build()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	// The bound target group's encryption state is mutated between calls to simulate drift.
	tgResult := []elbv2types.TargetGroup{
		{
			TargetGroupArn: awssdk.String(testQuicTGARN),
			QuicCidEncryption: &elbv2types.QuicCidEncryption{
				SecretArn:    awssdk.String("arn:aws:secretsmanager:us-west-2:123456789012:secret:nlb-quic"),
				SecretStatus: elbv2types.QuicCidEncryptionSecretStatusEnumActive,
			},
		},
	}
	mockELBV2 := services.NewMockELBV2(ctrl)
	mockELBV2.EXPECT().AssumeRole(gomock.Any(), gomock.Any(), gomock.Any()).Return(mockELBV2, nil).AnyTimes()
	mockELBV2.EXPECT().DescribeTargetGroupsAsList(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ *elbv2sdk.DescribeTargetGroupsInput) ([]elbv2types.TargetGroup, error) {
			return tgResult, nil
		}).AnyTimes()

	r := &targetGroupBindingReconciler{
		k8sClient:   k8sClient,
		elbv2Client: mockELBV2,
		logger:      log.Log.WithName("test"),
	}
	key := client.ObjectKey{Namespace: "default", Name: "quic-tgb"}

	get := func() *elbv2api.TargetGroupBinding {
		fetched := &elbv2api.TargetGroupBinding{}
		assert.NoError(t, k8sClient.Get(context.Background(), key, fetched))
		return fetched
	}

	// First update: observedGeneration and QUIC status both change -> patch expected.
	assert.NoError(t, r.updateTargetGroupBindingStatus(context.Background(), get()))
	afterFirst := get()
	rvFirst := afterFirst.ResourceVersion
	assert.Equal(t, int64(1), awssdk.ToInt64(afterFirst.Status.ObservedGeneration))
	if assert.NotNil(t, afterFirst.Status.QuicCidEncryption) {
		assert.Equal(t, "active", afterFirst.Status.QuicCidEncryption.SecretStatus)
	}

	// Second update: nothing drifted -> no patch, resourceVersion unchanged.
	assert.NoError(t, r.updateTargetGroupBindingStatus(context.Background(), get()))
	rvSteady := get().ResourceVersion
	assert.Equal(t, rvFirst, rvSteady, "steady-state reconcile must not patch the status")

	// Simulate drift: the secret becomes impaired -> patch expected, resourceVersion bumps.
	tgResult[0].QuicCidEncryption.SecretStatus = elbv2types.QuicCidEncryptionSecretStatusEnumImpaired
	tgResult[0].QuicCidEncryption.Reason = elbv2types.QuicCidEncryptionSecretReasonEnumSecretAccessDenied
	assert.NoError(t, r.updateTargetGroupBindingStatus(context.Background(), get()))
	afterDrift := get()
	assert.NotEqual(t, rvSteady, afterDrift.ResourceVersion, "drift must patch the status")
	if assert.NotNil(t, afterDrift.Status.QuicCidEncryption) {
		assert.Equal(t, "impaired", afterDrift.Status.QuicCidEncryption.SecretStatus)
		assert.Equal(t, "Secret.AccessDenied", afterDrift.Status.QuicCidEncryption.Reason)
	}
}
