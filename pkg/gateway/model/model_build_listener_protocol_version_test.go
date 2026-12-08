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
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// A route attached to both an HTTP and an HTTPS listener must not share one
// target group between them when the listener changes the protocol version.
func Test_BuildListenerRules_sameRouteOnHTTPAndHTTPSListeners(t *testing.T) {
	h2 := elbv2gw.ProtocolVersionHTTP2
	h2c := "kubernetes.io/h2c"

	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "svc-ns", Name: "svc"}}
	plainPort := &corev1.ServicePort{Protocol: corev1.ProtocolTCP, Port: 80, TargetPort: intstr.FromInt32(8080)}
	h2cPort := &corev1.ServicePort{Protocol: corev1.ProtocolTCP, Port: 80, TargetPort: intstr.FromInt32(8080), AppProtocol: &h2c}

	httpRule := func(backend *routeutils.ServiceBackendConfig) routeutils.RouteRule {
		return &routeutils.MockRule{
			RawRule: &gwv1.HTTPRouteRule{
				Matches: []gwv1.HTTPRouteMatch{{Path: &gwv1.HTTPPathMatch{
					Type:  (*gwv1.PathMatchType)(awssdk.String("PathPrefix")),
					Value: awssdk.String("/"),
				}}},
			},
			BackendRefs: []routeutils.Backend{{ServiceBackend: backend, Weight: 1}},
		}
	}
	grpcRule := func(backend *routeutils.ServiceBackendConfig) routeutils.RouteRule {
		return &routeutils.MockRule{
			RawRule:     &gwv1.GRPCRouteRule{},
			BackendRefs: []routeutils.Backend{{ServiceBackend: backend, Weight: 1}},
		}
	}

	testCases := []struct {
		name    string
		kind    routeutils.RouteKind
		rule    routeutils.RouteRule
		want443 elbv2model.ProtocolVersion
	}{
		{
			name:    "HTTPRoute, Service appProtocol kubernetes.io/h2c",
			kind:    routeutils.HTTPRouteKind,
			rule:    httpRule(routeutils.NewServiceBackendConfig(svc, nil, h2cPort)),
			want443: elbv2model.ProtocolVersionHTTP2,
		},
		{
			name:    "HTTPRoute, TargetGroupConfiguration protocolVersion HTTP2",
			kind:    routeutils.HTTPRouteKind,
			rule:    httpRule(routeutils.NewServiceBackendConfig(svc, &elbv2gw.TargetGroupProps{ProtocolVersion: &h2}, plainPort)),
			want443: elbv2model.ProtocolVersionHTTP2,
		},
		{
			name:    "GRPCRoute",
			kind:    routeutils.GRPCRouteKind,
			rule:    grpcRule(routeutils.NewServiceBackendConfig(svc, nil, plainPort)),
			want443: elbv2model.ProtocolVersionGRPC,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			stack := coremodel.NewDefaultStack(coremodel.StackID{Namespace: "gw-ns", Name: "gw"})
			gw := &gwv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "gw-ns", Name: "gw"}}
			route := &routeutils.MockRoute{Kind: tc.kind, Name: "route", Namespace: "route-ns", Rules: []routeutils.RouteRule{tc.rule}}
			routes := map[int32][]routeutils.RouteDescriptor{80: {route}, 443: {route}}

			tgBuilder := newTargetGroupBuilder("cluster", "vpc-xxx", &mockTagHelper{tags: map[string]string{}}, elbv2model.LoadBalancerTypeApplication,
				&mockTargetGroupBindingNetworkingBuilder{}, gateway.NewTargetGroupConfigConstructor(), string(elbv2model.TargetTypeIP), nil, logr.Discard())
			builder := &listenerBuilderImpl{tagHelper: &mockTagHelper{tags: map[string]string{}}, tgBuilder: tgBuilder}

			// Same order as buildListeners: ports ascending.
			for _, ls := range []struct {
				port     int32
				protocol elbv2model.Protocol
			}{{80, elbv2model.ProtocolHTTP}, {443, elbv2model.ProtocolHTTPS}} {
				_, err := builder.buildListenerRules(context.Background(), stack,
					&elbv2model.Listener{Spec: elbv2model.ListenerSpec{Protocol: ls.protocol, Port: ls.port}},
					elbv2model.IPAddressTypeIPV4, gw, ls.port, routes)
				assert.NoError(t, err)
			}

			var tgs []*elbv2model.TargetGroup
			assert.NoError(t, stack.ListResources(&tgs))
			got := map[elbv2model.ProtocolVersion]bool{}
			for _, tg := range tgs {
				t.Logf("target group %s: protocolVersion=%s", tg.ID(), *tg.Spec.ProtocolVersion)
				got[*tg.Spec.ProtocolVersion] = true
			}
			assert.Len(t, tgs, 2)
			assert.True(t, got[elbv2model.ProtocolVersionHTTP1], "HTTP:80 needs an HTTP1 target group")
			assert.True(t, got[tc.want443], "HTTPS:443 needs a %s target group", tc.want443)
		})
	}
}
