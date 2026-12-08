package model

import (
	"context"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	elbv2gw "sigs.k8s.io/aws-load-balancer-controller/v3/apis/gateway/v1"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/gateway"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/gateway/routeutils"
	coremodel "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/core"
	elbv2model "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/elbv2"
	elbv2modelk8s "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/elbv2/k8s"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"
)

type protocolVersionTestCase struct {
	name    string
	kind    routeutils.RouteKind
	rule    routeutils.RouteRule
	want443 elbv2model.ProtocolVersion
}

var (
	listenerHTTP80   = protocolVersionTestListener{80, elbv2model.ProtocolHTTP}
	listenerHTTPS443 = protocolVersionTestListener{443, elbv2model.ProtocolHTTPS}
)

type protocolVersionTestListener struct {
	port     int32
	protocol elbv2model.Protocol
}

func newServiceBackendRule(kind routeutils.RouteKind, tgProps *elbv2gw.TargetGroupProps, appProtocol *string) routeutils.RouteRule {
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "svc-ns", Name: "svc"}}
	port := &corev1.ServicePort{Protocol: corev1.ProtocolTCP, Port: 80, TargetPort: intstr.FromInt32(8080), AppProtocol: appProtocol}
	backends := []routeutils.Backend{{ServiceBackend: routeutils.NewServiceBackendConfig(svc, tgProps, port), Weight: 1}}
	if kind == routeutils.GRPCRouteKind {
		return &routeutils.MockRule{RawRule: &gwv1.GRPCRouteRule{}, BackendRefs: backends}
	}
	return &routeutils.MockRule{
		RawRule: &gwv1.HTTPRouteRule{
			Matches: []gwv1.HTTPRouteMatch{{Path: &gwv1.HTTPPathMatch{
				Type:  (*gwv1.PathMatchType)(awssdk.String("PathPrefix")),
				Value: awssdk.String("/"),
			}}},
		},
		BackendRefs: backends,
	}
}

func protocolVersionTestCases() []protocolVersionTestCase {
	h2 := elbv2gw.ProtocolVersionHTTP2
	h2c := "kubernetes.io/h2c"
	return []protocolVersionTestCase{
		{
			name:    "HTTPRoute, Service appProtocol kubernetes.io/h2c",
			kind:    routeutils.HTTPRouteKind,
			rule:    newServiceBackendRule(routeutils.HTTPRouteKind, nil, &h2c),
			want443: elbv2model.ProtocolVersionHTTP2,
		},
		{
			name:    "HTTPRoute, TargetGroupConfiguration protocolVersion HTTP2",
			kind:    routeutils.HTTPRouteKind,
			rule:    newServiceBackendRule(routeutils.HTTPRouteKind, &elbv2gw.TargetGroupProps{ProtocolVersion: &h2}, nil),
			want443: elbv2model.ProtocolVersionHTTP2,
		},
		{
			name:    "GRPCRoute",
			kind:    routeutils.GRPCRouteKind,
			rule:    newServiceBackendRule(routeutils.GRPCRouteKind, nil, nil),
			want443: elbv2model.ProtocolVersionGRPC,
		},
	}
}

// buildProtocolVersionTestStack attaches one route to the given listeners and returns the
// target groups and target group bindings it produces. Listeners must be in ascending port
// order, as buildListeners builds them.
func buildProtocolVersionTestStack(t *testing.T, kind routeutils.RouteKind, rule routeutils.RouteRule, listeners ...protocolVersionTestListener) ([]*elbv2model.TargetGroup, []*elbv2modelk8s.TargetGroupBindingResource) {
	stack := coremodel.NewDefaultStack(coremodel.StackID{Namespace: "gw-ns", Name: "gw"})
	gw := &gwv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "gw-ns", Name: "gw"}}
	route := &routeutils.MockRoute{Kind: kind, Name: "route", Namespace: "route-ns", Rules: []routeutils.RouteRule{rule}}
	routes := map[int32][]routeutils.RouteDescriptor{}
	for _, ls := range listeners {
		routes[ls.port] = []routeutils.RouteDescriptor{route}
	}

	tgBuilder := newTargetGroupBuilder("cluster", "vpc-xxx", &mockTagHelper{tags: map[string]string{}}, elbv2model.LoadBalancerTypeApplication,
		&mockTargetGroupBindingNetworkingBuilder{}, gateway.NewTargetGroupConfigConstructor(), string(elbv2model.TargetTypeIP), nil, logr.Discard())
	builder := &listenerBuilderImpl{tagHelper: &mockTagHelper{tags: map[string]string{}}, tgBuilder: tgBuilder}
	for _, ls := range listeners {
		_, err := builder.buildListenerRules(context.Background(), stack,
			&elbv2model.Listener{Spec: elbv2model.ListenerSpec{Protocol: ls.protocol, Port: ls.port}},
			elbv2model.IPAddressTypeIPV4, gw, ls.port, routes)
		assert.NoError(t, err)
	}

	var tgs []*elbv2model.TargetGroup
	assert.NoError(t, stack.ListResources(&tgs))
	var tgbs []*elbv2modelk8s.TargetGroupBindingResource
	assert.NoError(t, stack.ListResources(&tgbs))
	return tgs, tgbs
}

func targetGroupByProtocolVersion(tgs []*elbv2model.TargetGroup, version elbv2model.ProtocolVersion) *elbv2model.TargetGroup {
	for _, tg := range tgs {
		if tg.Spec.ProtocolVersion != nil && *tg.Spec.ProtocolVersion == version {
			return tg
		}
	}
	return nil
}

// A route attached to both an HTTP and an HTTPS listener must not share one
// target group between them when the listener changes the protocol version.
func Test_BuildListenerRules_sameRouteOnHTTPAndHTTPSListeners(t *testing.T) {
	for _, tc := range protocolVersionTestCases() {
		t.Run(tc.name, func(t *testing.T) {
			tgs, tgbs := buildProtocolVersionTestStack(t, tc.kind, tc.rule, listenerHTTP80, listenerHTTPS443)
			for _, tg := range tgs {
				t.Logf("target group %s: name=%s protocolVersion=%s", tg.ID(), tg.Spec.Name, *tg.Spec.ProtocolVersion)
			}
			assert.NotNil(t, targetGroupByProtocolVersion(tgs, elbv2model.ProtocolVersionHTTP1), "HTTP:80 needs an HTTP1 target group")
			assert.NotNil(t, targetGroupByProtocolVersion(tgs, tc.want443), "HTTPS:443 needs a %s target group", tc.want443)
			if assert.Len(t, tgs, 2) {
				assert.NotEqual(t, tgs[0].Spec.Name, tgs[1].Spec.Name, "target group names must be unique")
			}
			if assert.Len(t, tgbs, 2) {
				assert.NotEqual(t, tgbs[0].Spec.Template.ObjectMeta.Name, tgbs[1].Spec.Template.ObjectMeta.Name, "target group binding names must be unique")
			}
		})
	}
}

// Adding or removing the HTTP listener moves the HTTPS target group between the
// plain and the suffixed resource ID. The deployer creates the new target group
// before it deletes the old one, so the two must not have the same name.
func Test_BuildListenerRules_protocolSplitTargetGroupNames(t *testing.T) {
	for _, tc := range protocolVersionTestCases() {
		t.Run(tc.name, func(t *testing.T) {
			both, _ := buildProtocolVersionTestStack(t, tc.kind, tc.rule, listenerHTTP80, listenerHTTPS443)
			only80, _ := buildProtocolVersionTestStack(t, tc.kind, tc.rule, listenerHTTP80)
			only443, _ := buildProtocolVersionTestStack(t, tc.kind, tc.rule, listenerHTTPS443)
			if !assert.Len(t, only80, 1) || !assert.Len(t, only443, 1) {
				return
			}
			bothHTTP1 := targetGroupByProtocolVersion(both, elbv2model.ProtocolVersionHTTP1)
			bothSplit := targetGroupByProtocolVersion(both, tc.want443)
			if !assert.NotNil(t, bothHTTP1) || !assert.NotNil(t, bothSplit) {
				return
			}

			// Adding HTTPS to an HTTP-only gateway keeps the existing target group.
			assert.Equal(t, only80[0].ID(), bothHTTP1.ID())
			assert.Equal(t, only80[0].Spec.Name, bothHTTP1.Spec.Name)

			// The HTTPS target group under the plain ID and under the suffixed ID have the
			// same spec, but must have different names.
			assert.Equal(t, tc.want443, *only443[0].Spec.ProtocolVersion)
			assert.NotEqual(t, only443[0].ID(), bothSplit.ID())
			assert.NotEqual(t, only443[0].Spec.Name, bothSplit.Spec.Name)
		})
	}
}

// With a fixed targetGroupName there is no second name to use, so the route keeps
// one target group as before.
func Test_BuildListenerRules_protocolSplitWithTargetGroupName(t *testing.T) {
	h2 := elbv2gw.ProtocolVersionHTTP2
	rule := newServiceBackendRule(routeutils.HTTPRouteKind, &elbv2gw.TargetGroupProps{
		TargetGroupName: awssdk.String("my-backend"),
		ProtocolVersion: &h2,
	}, nil)

	tgs, tgbs := buildProtocolVersionTestStack(t, routeutils.HTTPRouteKind, rule, listenerHTTP80, listenerHTTPS443)
	if assert.Len(t, tgs, 1) {
		assert.Equal(t, "my-backend", tgs[0].Spec.Name)
	}
	assert.Len(t, tgbs, 1)
}

func Test_buildProtocolSplitTargetGroupName(t *testing.T) {
	name := buildProtocolSplitTargetGroupName("k8s-routens-route-0123456789", "HTTP-HTTP2")
	assert.Len(t, name, len("k8s-routens-route-0123456789"))
	assert.Regexp(t, `^k8s-routens-route-[0-9a-f]{10}$`, name)
	assert.NotEqual(t, "k8s-routens-route-0123456789", name)
	assert.Equal(t, name, buildProtocolSplitTargetGroupName("k8s-routens-route-0123456789", "HTTP-HTTP2"))
	assert.NotEqual(t, name, buildProtocolSplitTargetGroupName("k8s-routens-route-0123456789", "HTTP-GRPC"))
}
