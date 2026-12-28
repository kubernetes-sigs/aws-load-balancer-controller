package lbc

import (
	"context"

	"github.com/go-logr/logr"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/core"
	elbv2model "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/elbv2"
)

// ObserveLoadBalancerResources counts the resources lb uses in stack and reports them through collector.
// A failure to count is logged and does not fail the reconcile.
func ObserveLoadBalancerResources(ctx context.Context, collector MetricCollector, logger logr.Logger, controller string, namespace string, name string, stack core.Stack, lb *elbv2model.LoadBalancer) {
	counts, err := elbv2model.CountLoadBalancerResources(ctx, stack, lb)
	if err != nil {
		logger.Error(err, "failed to count load balancer resources", "controller", controller, "namespace", namespace, "name", name)
		return
	}
	for resource, count := range counts.ByResource() {
		collector.ObserveLoadBalancerResourceCount(controller, namespace, name, resource, count)
	}
}
