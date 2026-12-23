package lbc

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/core"
	elbv2model "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/elbv2"
)

func TestObserveLoadBalancerResources(t *testing.T) {
	stack := core.NewDefaultStack(core.StackID{Namespace: "ns-1", Name: "svc-1"})
	lb := elbv2model.NewLoadBalancer(stack, "LoadBalancer", elbv2model.LoadBalancerSpec{})
	tg := elbv2model.NewTargetGroup(stack, "tg-1", elbv2model.TargetGroupSpec{})
	for _, listenerID := range []string{"80", "443"} {
		elbv2model.NewListener(stack, listenerID, elbv2model.ListenerSpec{
			LoadBalancerARN: lb.LoadBalancerARN(),
			DefaultActions: []elbv2model.Action{{
				Type: elbv2model.ActionTypeForward,
				ForwardConfig: &elbv2model.ForwardActionConfig{
					TargetGroups: []elbv2model.TargetGroupTuple{{TargetGroupARN: tg.TargetGroupARN()}},
				},
			}},
		})
	}
	c := NewMockCollector()

	ObserveLoadBalancerResources(context.Background(), c, logr.Discard(), "service", "ns-1", "svc-1", stack, lb)

	assert.ElementsMatch(t, []interface{}{
		MockResourceCountMetric{labelController: "service", labelNamespace: "ns-1", labelName: "svc-1", resource: "listeners", count: 2},
		MockResourceCountMetric{labelController: "service", labelNamespace: "ns-1", labelName: "svc-1", resource: "rules", count: 0},
		MockResourceCountMetric{labelController: "service", labelNamespace: "ns-1", labelName: "svc-1", resource: "unique_target_groups", count: 1},
	}, c.(*MockCollector).Invocations[MetricLoadBalancerResources])
}
