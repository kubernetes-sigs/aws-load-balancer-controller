package lbc

import (
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
)

func newTestCollector() *collector {
	registry := prometheus.NewPedanticRegistry()
	return NewCollector(registry, nil, nil, logr.Discard()).(*collector)
}

func TestObserveControllerReconcileCondition(t *testing.T) {
	c := newTestCollector()
	gauge := c.instruments.controllerReconcileCondition

	c.ObserveControllerReconcileCondition("ingress", "ns-1", "ing-1", true)
	c.ObserveControllerReconcileCondition("ingress", "ns-1", "ing-2", false)

	assert.Equal(t, float64(1), testutil.ToFloat64(gauge.WithLabelValues("ingress", "ns-1", "ing-1")))
	assert.Equal(t, float64(0), testutil.ToFloat64(gauge.WithLabelValues("ingress", "ns-1", "ing-2")))
	assert.Equal(t, 2, testutil.CollectAndCount(gauge))

	// a state flip updates the existing series in place
	c.ObserveControllerReconcileCondition("ingress", "ns-1", "ing-2", true)
	assert.Equal(t, float64(1), testutil.ToFloat64(gauge.WithLabelValues("ingress", "ns-1", "ing-2")))
	assert.Equal(t, 2, testutil.CollectAndCount(gauge))
}

func TestObserveControllerReconcileCondition_metricNameAndLabels(t *testing.T) {
	c := newTestCollector()
	c.ObserveControllerReconcileCondition("service", "ns-1", "svc-1", true)

	expected := `
# HELP awslbc_controller_reconcile_condition Whether the last reconcile of the resource succeeded (1) or failed (0). The series is removed when the resource is deleted.
# TYPE awslbc_controller_reconcile_condition gauge
awslbc_controller_reconcile_condition{controller="service",name="svc-1",namespace="ns-1"} 1
`
	assert.NoError(t, testutil.CollectAndCompare(c.instruments.controllerReconcileCondition, strings.NewReader(expected)))
}

func TestDeleteControllerReconcileCondition(t *testing.T) {
	c := newTestCollector()
	gauge := c.instruments.controllerReconcileCondition

	c.ObserveControllerReconcileCondition("service", "ns-1", "svc-1", true)
	c.ObserveControllerReconcileCondition("service", "ns-1", "svc-2", false)
	c.ObserveControllerReconcileCondition("targetGroupBinding", "ns-1", "svc-1", true)

	c.DeleteControllerReconcileCondition("service", "ns-1", "svc-1")
	assert.Equal(t, 2, testutil.CollectAndCount(gauge))
	assert.Equal(t, float64(0), testutil.ToFloat64(gauge.WithLabelValues("service", "ns-1", "svc-2")))
	assert.Equal(t, float64(1), testutil.ToFloat64(gauge.WithLabelValues("targetGroupBinding", "ns-1", "svc-1")))

	// deleting a series that does not exist is a no-op
	c.DeleteControllerReconcileCondition("service", "ns-1", "does-not-exist")
	assert.Equal(t, 2, testutil.CollectAndCount(gauge))
}

func TestObserveQUICTargetMissingServerId_registered(t *testing.T) {
	registry := prometheus.NewPedanticRegistry()
	c := NewCollector(registry, nil, nil, logr.Discard())
	c.ObserveQUICTargetMissingServerId("ns-1", "tgb-1")

	expected := `
# HELP awslbc_quic_target_missing_server_id tracks the total number of QUIC targets attempted to be registered without a generated server id.
# TYPE awslbc_quic_target_missing_server_id counter
awslbc_quic_target_missing_server_id{name="tgb-1",namespace="ns-1"} 1
`
	assert.NoError(t, testutil.GatherAndCompare(registry, strings.NewReader(expected), "awslbc_quic_target_missing_server_id"))
}

func TestObserveLoadBalancerResourceCount(t *testing.T) {
	c := newTestCollector()
	gauge := c.instruments.loadBalancerResources

	c.ObserveLoadBalancerResourceCount("ingress", "", "shared", "unique_target_groups", 80)
	c.ObserveLoadBalancerResourceCount("ingress", "", "shared", "rules", 20)
	c.ObserveLoadBalancerResourceCount("service", "ns-1", "svc-1", "listeners", 2)

	assert.Equal(t, float64(80), testutil.ToFloat64(gauge.WithLabelValues("ingress", "", "shared", "unique_target_groups")))
	assert.Equal(t, float64(20), testutil.ToFloat64(gauge.WithLabelValues("ingress", "", "shared", "rules")))
	assert.Equal(t, float64(2), testutil.ToFloat64(gauge.WithLabelValues("service", "ns-1", "svc-1", "listeners")))
	assert.Equal(t, 3, testutil.CollectAndCount(gauge))

	// a new count updates the existing series in place
	c.ObserveLoadBalancerResourceCount("ingress", "", "shared", "unique_target_groups", 100)
	assert.Equal(t, float64(100), testutil.ToFloat64(gauge.WithLabelValues("ingress", "", "shared", "unique_target_groups")))
	assert.Equal(t, 3, testutil.CollectAndCount(gauge))
}

func TestObserveLoadBalancerResourceCount_metricNameAndLabels(t *testing.T) {
	c := newTestCollector()
	c.ObserveLoadBalancerResourceCount("ingress", "", "shared", "unique_target_groups", 100)

	expected := `
# HELP awslbc_load_balancer_resources Number of resources the load balancer of a resource uses in the desired model, by resource type. The series are removed when the load balancer is deleted.
# TYPE awslbc_load_balancer_resources gauge
awslbc_load_balancer_resources{controller="ingress",name="shared",namespace="",resource="unique_target_groups"} 100
`
	assert.NoError(t, testutil.CollectAndCompare(c.instruments.loadBalancerResources, strings.NewReader(expected)))
}

func TestDeleteLoadBalancerResourceCount(t *testing.T) {
	c := newTestCollector()
	gauge := c.instruments.loadBalancerResources

	c.ObserveLoadBalancerResourceCount("ingress", "", "shared", "unique_target_groups", 80)
	c.ObserveLoadBalancerResourceCount("ingress", "", "shared", "rules", 20)
	c.ObserveLoadBalancerResourceCount("ingress", "ns-1", "ing-1", "rules", 3)
	c.ObserveLoadBalancerResourceCount("service", "", "shared", "listeners", 1)

	// every resource series of the load balancer is removed, other load balancers are untouched
	c.DeleteLoadBalancerResourceCount("ingress", "", "shared")
	assert.Equal(t, 2, testutil.CollectAndCount(gauge))
	assert.Equal(t, float64(3), testutil.ToFloat64(gauge.WithLabelValues("ingress", "ns-1", "ing-1", "rules")))
	assert.Equal(t, float64(1), testutil.ToFloat64(gauge.WithLabelValues("service", "", "shared", "listeners")))

	// deleting series that do not exist is a no-op
	c.DeleteLoadBalancerResourceCount("ingress", "", "does-not-exist")
	assert.Equal(t, 2, testutil.CollectAndCount(gauge))
}
