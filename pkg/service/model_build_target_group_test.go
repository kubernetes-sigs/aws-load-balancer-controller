package service

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"testing"

	elbv2modelk8s "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/elbv2/k8s"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/shared_constants"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/golang/mock/gomock"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/core"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/networking"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	elbv2api "sigs.k8s.io/aws-load-balancer-controller/v3/apis/elbv2/v1beta1"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/annotations"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/config"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/elbv2"
)

func Test_defaultModelBuilderTask_targetGroupAttrs(t *testing.T) {
	tests := []struct {
		testName  string
		svc       *corev1.Service
		port      corev1.ServicePort
		wantError bool
		wantValue []elbv2.TargetGroupAttribute
	}{
		{
			testName: "Default values",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{},
				},
			},
			wantError: false,
			wantValue: []elbv2.TargetGroupAttribute{
				{
					Key:   shared_constants.TGAttributeProxyProtocolV2Enabled,
					Value: "false",
				},
			},
		},
		{
			testName: "port-specific attributes with empty values",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes":      "deregistration_delay.timeout_seconds=80",
						"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes.3306": "deregistration_delay.timeout_seconds=",
					},
				},
			},
			port: corev1.ServicePort{
				Port: 3306,
			},
			wantValue: []elbv2.TargetGroupAttribute{
				{
					Key:   shared_constants.TGAttributeProxyProtocolV2Enabled,
					Value: "false",
				},
				{
					Key:   "deregistration_delay.timeout_seconds",
					Value: "80",
				},
			},
			wantError: false,
		},
		{
			testName: "multiple port-specific attributes",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes":      "slow_start.duration_seconds=30",
						"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes.3306": "deregistration_delay.timeout_seconds=120, stickiness.enabled=true",
					},
				},
			},
			port: corev1.ServicePort{
				Port: 3306,
			},
			wantValue: []elbv2.TargetGroupAttribute{
				{
					Key:   "deregistration_delay.timeout_seconds",
					Value: "120",
				},
				{
					Key:   shared_constants.TGAttributeProxyProtocolV2Enabled,
					Value: "false",
				},
				{
					Key:   "slow_start.duration_seconds",
					Value: "30",
				},
				{
					Key:   "stickiness.enabled",
					Value: "true",
				},
			},
			wantError: false,
		},
		{
			testName: "port-specific override with proxy protocol",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes":      "proxy_protocol_v2.enabled=true",
						"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes.3306": "proxy_protocol_v2.enabled=false",
						"service.beta.kubernetes.io/aws-load-balancer-proxy-protocol":               "*",
					},
				},
			},
			port: corev1.ServicePort{
				Port: 3306,
			},
			wantValue: []elbv2.TargetGroupAttribute{
				{
					Key:   shared_constants.TGAttributeProxyProtocolV2Enabled,
					Value: "true",
				},
			},
			wantError: false,
		},
		{
			testName: "invalid port-specific attribute value",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes":      "target.group-attr-1=80",
						"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes.3306": "preserve_client_ip.enabled=invalid",
					},
				},
			},
			port: corev1.ServicePort{
				Port: 3306,
			},
			wantError: true,
		},
		{
			testName: "Proxy V2 enabled",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-proxy-protocol": "*",
					},
				},
			},
			wantError: false,
			wantValue: []elbv2.TargetGroupAttribute{
				{
					Key:   shared_constants.TGAttributeProxyProtocolV2Enabled,
					Value: "true",
				},
			},
		},
		{
			testName: "Invalid value",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-proxy-protocol": "v2",
					},
				},
			},
			wantError: true,
		},
		{
			testName: "target group attributes",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes": "deregistration_delay.timeout_seconds=80, stickiness.enabled=false, preserve_client_ip.enabled=true",
					},
				},
			},
			wantValue: []elbv2.TargetGroupAttribute{
				{
					Key:   "deregistration_delay.timeout_seconds",
					Value: "80",
				},
				{
					Key:   shared_constants.TGAttributePreserveClientIPEnabled,
					Value: "true",
				},
				{
					Key:   shared_constants.TGAttributeProxyProtocolV2Enabled,
					Value: "false",
				},
				{
					Key:   "stickiness.enabled",
					Value: "false",
				},
			},
			wantError: false,
		},
		{
			testName: "target group port-specific attributes",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes":      "target.group-attr-1=80, proxy_protocol_v2.client_to_server.header_placement=on_first_ack_withpayload",
						"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes.3306": "proxy_protocol_v2.client_to_server.header_placement=on_first_ack",
					},
				},
			},
			port: corev1.ServicePort{
				Port: 3306,
			},
			wantValue: []elbv2.TargetGroupAttribute{
				{
					Key:   "proxy_protocol_v2.client_to_server.header_placement",
					Value: "on_first_ack",
				},
				{
					Key:   shared_constants.TGAttributeProxyProtocolV2Enabled,
					Value: "false",
				},
				{
					Key:   "target.group-attr-1",
					Value: "80",
				},
			},
			wantError: false,
		},
		{
			testName: "target group proxy v2 override",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes": shared_constants.TGAttributeProxyProtocolV2Enabled + "=false",
						"service.beta.kubernetes.io/aws-load-balancer-proxy-protocol":          "*",
					},
				},
			},
			wantValue: []elbv2.TargetGroupAttribute{
				{
					Key:   shared_constants.TGAttributeProxyProtocolV2Enabled,
					Value: "true",
				},
			},
		},
		{
			testName: "target group attr parse error",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes": "k1=v1, malformed",
					},
				},
			},
			wantError: true,
		},
		{
			testName: "IP enabled attribute parse error",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes": shared_constants.TGAttributePreserveClientIPEnabled + "= FalSe",
					},
				},
			},
			wantError: true,
		},
		{
			testName: "proxy protocol per target group port 80",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-proxy-protocol-per-target-group": "80",
					},
				},
			},
			port:      corev1.ServicePort{Port: 80},
			wantError: false,
			wantValue: []elbv2.TargetGroupAttribute{
				{
					Key:   shared_constants.TGAttributeProxyProtocolV2Enabled,
					Value: "true",
				},
			},
		},
		{
			testName: "proxy protocol per target group port 80 proxy v2 override",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-proxy-protocol-per-target-group": "443, 22",
						"service.beta.kubernetes.io/aws-load-balancer-proxy-protocol":                  "*",
					},
				},
			},
			port:      corev1.ServicePort{Port: 80},
			wantError: false,
			wantValue: []elbv2.TargetGroupAttribute{
				{
					Key:   shared_constants.TGAttributeProxyProtocolV2Enabled,
					Value: "true",
				},
			},
		},
		{
			testName: "multiple ports with different attributes",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes":      "deregistration_delay.timeout_seconds=60",
						"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes.80":   "deregistration_delay.timeout_seconds=30",
						"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes.3306": "deregistration_delay.timeout_seconds=120",
					},
				},
			},
			port:      corev1.ServicePort{Port: 3306},
			wantError: false,
			wantValue: []elbv2.TargetGroupAttribute{
				{
					Key:   "deregistration_delay.timeout_seconds",
					Value: "120",
				},
				{
					Key:   shared_constants.TGAttributeProxyProtocolV2Enabled,
					Value: "false",
				},
			},
		},
		{
			testName: "empty port-specific attributes string",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes":      "deregistration_delay.timeout_seconds=60",
						"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes.3306": "",
					},
				},
			},
			port:      corev1.ServicePort{Port: 3306},
			wantError: false,
			wantValue: []elbv2.TargetGroupAttribute{
				{
					Key:   "deregistration_delay.timeout_seconds",
					Value: "60",
				},
				{
					Key:   shared_constants.TGAttributeProxyProtocolV2Enabled,
					Value: "false",
				},
			},
		},
		{
			testName: "proxy protocol per target group with port-specific attributes",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-proxy-protocol-per-target-group": "80,3306",
						"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes.3306":    "deregistration_delay.timeout_seconds=120",
					},
				},
			},
			port:      corev1.ServicePort{Port: 3306},
			wantError: false,
			wantValue: []elbv2.TargetGroupAttribute{
				{
					Key:   "deregistration_delay.timeout_seconds",
					Value: "120",
				},
				{
					Key:   shared_constants.TGAttributeProxyProtocolV2Enabled,
					Value: "true",
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.testName, func(t *testing.T) {
			parser := annotations.NewSuffixAnnotationParser("service.beta.kubernetes.io")
			builder := &defaultModelBuildTask{
				service:          tt.svc,
				annotationParser: parser,
			}
			tgAttrs, err := builder.buildTargetGroupAttributes(context.Background(), tt.svc.Annotations, tt.port)
			if tt.wantError {
				assert.Error(t, err)
			} else {
				sort.Slice(tt.wantValue, func(i, j int) bool {
					return tt.wantValue[i].Key < tt.wantValue[j].Key
				})
				sort.Slice(tgAttrs, func(i, j int) bool {
					return tgAttrs[i].Key < tgAttrs[j].Key
				})
				assert.Equal(t, tt.wantValue, tgAttrs)
			}
		})
	}
}

func Test_defaultModelBuilderTask_buildTargetHealthCheck(t *testing.T) {
	trafficPort := intstr.FromString(shared_constants.HealthCheckPortTrafficPort)
	port8888 := intstr.FromInt(8888)
	port31223 := intstr.FromInt(31223)
	tests := []struct {
		testName   string
		svc        *corev1.Service
		targetType elbv2.TargetType
		wantError  bool
		wantValue  *elbv2.TargetGroupHealthCheckConfig
	}{
		{
			testName: "Default config",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{},
				},
			},
			wantError: false,
			wantValue: &elbv2.TargetGroupHealthCheckConfig{
				Port:                    &trafficPort,
				Protocol:                elbv2.ProtocolTCP,
				IntervalSeconds:         aws.Int32(10),
				TimeoutSeconds:          aws.Int32(10),
				HealthyThresholdCount:   aws.Int32(3),
				UnhealthyThresholdCount: aws.Int32(3),
			},
			targetType: elbv2.TargetTypeIP,
		},
		{
			testName: "With annotations",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-protocol":            "HTTP",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-port":                "8888",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-path":                "/healthz",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-interval":            "10",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-timeout":             "30",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-healthy-threshold":   "2",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-unhealthy-threshold": "2",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-success-codes":       "200-220,231,250-300,301,302",
					},
				},
			},
			wantError: false,
			wantValue: &elbv2.TargetGroupHealthCheckConfig{
				Port:                    &port8888,
				Protocol:                elbv2.ProtocolHTTP,
				Path:                    aws.String("/healthz"),
				IntervalSeconds:         aws.Int32(10),
				TimeoutSeconds:          aws.Int32(30),
				HealthyThresholdCount:   aws.Int32(2),
				UnhealthyThresholdCount: aws.Int32(2),
				Matcher: &elbv2.HealthCheckMatcher{
					HTTPCode: aws.String("200-220,231,250-300,301,302"),
				},
			},
			targetType: elbv2.TargetTypeInstance,
		},
		{
			testName: "default path and matcher code",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-protocol": "HTTP",
					},
				},
			},
			wantError: false,
			wantValue: &elbv2.TargetGroupHealthCheckConfig{
				Port:                    &trafficPort,
				Protocol:                elbv2.ProtocolHTTP,
				Path:                    aws.String("/"),
				IntervalSeconds:         aws.Int32(10),
				TimeoutSeconds:          aws.Int32(10),
				HealthyThresholdCount:   aws.Int32(3),
				UnhealthyThresholdCount: aws.Int32(3),
				Matcher: &elbv2.HealthCheckMatcher{
					HTTPCode: aws.String("200-399"),
				},
			},
			targetType: elbv2.TargetTypeIP,
		},
		{
			testName: "invalid values",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-protocol":            "HTTP",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-port":                "invalid",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-interval":            "10",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-timeout":             "30",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-healthy-threshold":   "2",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-unhealthy-threshold": "2",
					},
				},
			},
			targetType: elbv2.TargetTypeIP,
			wantError:  true,
		},
		{
			testName: "invalid values target type local, instance mode",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-protocol":            "HTTP",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-port":                "invalid",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-interval":            "10",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-timeout":             "30",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-healthy-threshold":   "2",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-unhealthy-threshold": "2",
					},
				},
				Spec: corev1.ServiceSpec{
					ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyTypeLocal,
					HealthCheckNodePort:   31223,
				},
			},
			targetType: elbv2.TargetTypeInstance,
			wantError:  true,
		},
		{
			testName: "traffic policy local, target type IP, default healthcheck",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{
					ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyTypeLocal,
				},
			},
			wantError: false,
			wantValue: &elbv2.TargetGroupHealthCheckConfig{
				Port:                    &trafficPort,
				Protocol:                elbv2.ProtocolTCP,
				IntervalSeconds:         aws.Int32(10),
				TimeoutSeconds:          aws.Int32(10),
				HealthyThresholdCount:   aws.Int32(3),
				UnhealthyThresholdCount: aws.Int32(3),
			},
			targetType: elbv2.TargetTypeIP,
		},
		{
			testName: "traffic policy local, target type Instance, default healthcheck",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{
					Type:                  corev1.ServiceTypeLoadBalancer,
					ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyTypeLocal,
					HealthCheckNodePort:   31223,
				},
			},
			wantError: false,
			wantValue: &elbv2.TargetGroupHealthCheckConfig{
				Port:                    &port31223,
				Protocol:                elbv2.ProtocolHTTP,
				Path:                    aws.String("/healthz"),
				IntervalSeconds:         aws.Int32(10),
				TimeoutSeconds:          aws.Int32(6),
				HealthyThresholdCount:   aws.Int32(2),
				UnhealthyThresholdCount: aws.Int32(2),
				Matcher: &elbv2.HealthCheckMatcher{
					HTTPCode: aws.String("200-399"),
				},
			},
			targetType: elbv2.TargetTypeInstance,
		},
		{
			testName: "traffic policy local, target type Instance, override default",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-protocol":            "TCP",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-port":                "8888",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-path":                "/healthz",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-interval":            "10",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-timeout":             "30",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-healthy-threshold":   "5",
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-unhealthy-threshold": "5",
					},
				},
				Spec: corev1.ServiceSpec{
					ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyTypeLocal,
					HealthCheckNodePort:   31223,
				},
			},
			wantError: false,
			wantValue: &elbv2.TargetGroupHealthCheckConfig{
				Port:                    &port8888,
				Protocol:                elbv2.ProtocolTCP,
				IntervalSeconds:         aws.Int32(10),
				TimeoutSeconds:          aws.Int32(30),
				HealthyThresholdCount:   aws.Int32(5),
				UnhealthyThresholdCount: aws.Int32(5),
			},
			targetType: elbv2.TargetTypeInstance,
		},
	}
	for _, tt := range tests {
		t.Run(tt.testName, func(t *testing.T) {
			parser := annotations.NewSuffixAnnotationParser("service.beta.kubernetes.io")
			builder := &defaultModelBuildTask{
				service:                              tt.svc,
				annotationParser:                     parser,
				featureGates:                         config.NewFeatureGates(),
				defaultAccessLogsS3Bucket:            "",
				defaultAccessLogsS3Prefix:            "",
				defaultLoadBalancingCrossZoneEnabled: false,
				defaultProxyProtocolV2Enabled:        false,
				defaultHealthCheckProtocol:           elbv2.ProtocolTCP,
				defaultHealthCheckPort:               shared_constants.HealthCheckPortTrafficPort,
				defaultHealthCheckPath:               "/",
				defaultHealthCheckInterval:           10,
				defaultHealthCheckTimeout:            10,
				defaultHealthCheckHealthyThreshold:   3,
				defaultHealthCheckUnhealthyThreshold: 3,
				defaultHealthCheckMatcherHTTPCode:    "200-399",

				defaultHealthCheckProtocolForInstanceModeLocal:           elbv2.ProtocolHTTP,
				defaultHealthCheckPortForInstanceModeLocal:               strconv.FormatInt(int64(int(tt.svc.Spec.HealthCheckNodePort)), 10),
				defaultHealthCheckPathForInstanceModeLocal:               "/healthz",
				defaultHealthCheckIntervalForInstanceModeLocal:           10,
				defaultHealthCheckTimeoutForInstanceModeLocal:            6,
				defaultHealthCheckHealthyThresholdForInstanceModeLocal:   2,
				defaultHealthCheckUnhealthyThresholdForInstanceModeLocal: 2,
			}
			hc, err := builder.buildTargetGroupHealthCheckConfig(context.Background(), tt.svc, tt.svc.Annotations, tt.targetType)
			if tt.wantError {
				assert.Error(t, err)
			} else {
				assert.Equal(t, tt.wantValue, hc)
			}
		})
	}
}

func Test_defaultModelBuilderTask_buildTargetGroupBindingNetworkingLegacy(t *testing.T) {
	networkingProtocolTCP := elbv2api.NetworkingProtocolTCP
	networkingProtocolUDP := elbv2api.NetworkingProtocolUDP
	port80 := intstr.FromInt(80)
	port808 := intstr.FromInt(808)
	trafficPort := intstr.FromString("traffic-port")
	cidrBlockStateAssociated := ec2types.VpcCidrBlockStateCodeAssociated
	type fetchVPCInfoCall struct {
		wantVPCInfo networking.VPCInfo
		err         error
	}

	tests := []struct {
		name              string
		svc               *corev1.Service
		tgPort            intstr.IntOrString
		hcPort            intstr.IntOrString
		subnets           []ec2types.Subnet
		tgProtocol        elbv2.Protocol
		ipAddressType     elbv2.TargetGroupIPAddressType
		preserveClientIP  bool
		scheme            elbv2.LoadBalancerScheme
		fetchVPCInfoCalls []fetchVPCInfoCall
		want              *elbv2modelk8s.TargetGroupBindingNetworking
	}{
		{
			name: "udp-service with source ranges",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{
					LoadBalancerSourceRanges: []string{"10.0.0.0/16", "1.2.3.4/24"},
				},
			},
			scheme: elbv2.LoadBalancerSchemeInternetFacing,
			tgPort: port80,
			hcPort: trafficPort,
			subnets: []ec2types.Subnet{{
				CidrBlock: aws.String("172.16.0.0/19"),
				SubnetId:  aws.String("az-1"),
			}},
			tgProtocol:    elbv2.ProtocolUDP,
			ipAddressType: elbv2.TargetGroupIPAddressTypeIPv4,
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "10.0.0.0/16",
								},
							},
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "1.2.3.4/24",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolUDP,
								Port:     &port80,
							},
						},
					},
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "172.16.0.0/19",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port80,
							},
						},
					},
				},
			},
		},
		{
			name: "udp-service with source ranges annotation",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/load-balancer-source-ranges": "1.2.3.4/17, 5.6.7.8/18",
					},
				},
			},
			scheme: elbv2.LoadBalancerSchemeInternal,
			tgPort: port80,
			hcPort: port808,
			subnets: []ec2types.Subnet{{
				CidrBlock: aws.String("172.16.0.0/19"),
				SubnetId:  aws.String("az-1"),
			}},
			tgProtocol:    elbv2.ProtocolUDP,
			ipAddressType: elbv2.TargetGroupIPAddressTypeIPv4,
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "1.2.3.4/17",
								},
							},
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "5.6.7.8/18",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolUDP,
								Port:     &port80,
							},
						},
					},
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "172.16.0.0/19",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port808,
							},
						},
					},
				},
			},
		},
		{
			name:   "udp-service with no source ranges configuration",
			svc:    &corev1.Service{},
			tgPort: port80,
			hcPort: port808,
			scheme: elbv2.LoadBalancerSchemeInternetFacing,
			subnets: []ec2types.Subnet{{
				CidrBlock: aws.String("172.16.0.0/19"),
				SubnetId:  aws.String("az-1"),
			}},
			tgProtocol:    elbv2.ProtocolUDP,
			ipAddressType: elbv2.TargetGroupIPAddressTypeIPv4,
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "0.0.0.0/0",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolUDP,
								Port:     &port80,
							},
						},
					},
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "172.16.0.0/19",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port808,
							},
						},
					},
				},
			},
		},
		{
			name:   "udp-service with no source ranges configuration, internal",
			svc:    &corev1.Service{},
			tgPort: port80,
			hcPort: port808,
			scheme: elbv2.LoadBalancerSchemeInternal,
			subnets: []ec2types.Subnet{{
				CidrBlock: aws.String("172.16.0.0/19"),
				SubnetId:  aws.String("az-1"),
			}},
			fetchVPCInfoCalls: []fetchVPCInfoCall{
				{
					wantVPCInfo: networking.VPCInfo{
						CidrBlockAssociationSet: []ec2types.VpcCidrBlockAssociation{
							{
								CidrBlock: aws.String("172.16.0.0/16"),
								CidrBlockState: &ec2types.VpcCidrBlockState{
									State: cidrBlockStateAssociated,
								},
							},
							{
								CidrBlock: aws.String("1.2.0.0/16"),
								CidrBlockState: &ec2types.VpcCidrBlockState{
									State: cidrBlockStateAssociated,
								},
							},
						},
					},
				},
			},
			tgProtocol:    elbv2.ProtocolUDP,
			ipAddressType: elbv2.TargetGroupIPAddressTypeIPv4,
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "172.16.0.0/16",
								},
							},
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "1.2.0.0/16",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolUDP,
								Port:     &port80,
							},
						},
					},
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "172.16.0.0/19",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port808,
							},
						},
					},
				},
			},
		},
		{
			name:   "tcp-service with traffic-port hc",
			svc:    &corev1.Service{},
			tgPort: port80,
			hcPort: trafficPort,
			scheme: elbv2.LoadBalancerSchemeInternetFacing,
			subnets: []ec2types.Subnet{
				{
					CidrBlock: aws.String("172.16.0.0/19"),
					SubnetId:  aws.String("sn-1"),
				},
				{
					CidrBlock: aws.String("1.2.3.4/19"),
					SubnetId:  aws.String("sn-2"),
				},
			},
			tgProtocol:    elbv2.ProtocolTCP,
			ipAddressType: elbv2.TargetGroupIPAddressTypeIPv4,
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "172.16.0.0/19",
								},
							},
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "1.2.3.4/19",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port80,
							},
						},
					},
				},
			},
		},
		{
			name:   "tcp-service with preserveClient IP, traffic-port hc, scheme internet-facing",
			svc:    &corev1.Service{},
			tgPort: port80,
			hcPort: trafficPort,
			subnets: []ec2types.Subnet{
				{
					CidrBlock: aws.String("172.16.0.0/19"),
					SubnetId:  aws.String("sn-1"),
				},
				{
					CidrBlock: aws.String("1.2.3.4/19"),
					SubnetId:  aws.String("sn-2"),
				},
			},
			scheme:           elbv2.LoadBalancerSchemeInternetFacing,
			tgProtocol:       elbv2.ProtocolTCP,
			ipAddressType:    elbv2.TargetGroupIPAddressTypeIPv4,
			preserveClientIP: true,
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "0.0.0.0/0",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port80,
							},
						},
					},
				},
			},
		},
		{
			name:   "tcp-service with preserveClient IP, traffic-port hc, scheme internal",
			svc:    &corev1.Service{},
			tgPort: port80,
			hcPort: trafficPort,
			subnets: []ec2types.Subnet{
				{
					CidrBlock: aws.String("172.16.0.0/19"),
					SubnetId:  aws.String("sn-1"),
				},
				{
					CidrBlock: aws.String("1.2.3.4/19"),
					SubnetId:  aws.String("sn-2"),
				},
			},
			scheme:           elbv2.LoadBalancerSchemeInternal,
			tgProtocol:       elbv2.ProtocolTCP,
			ipAddressType:    elbv2.TargetGroupIPAddressTypeIPv4,
			preserveClientIP: true,
			fetchVPCInfoCalls: []fetchVPCInfoCall{
				{
					wantVPCInfo: networking.VPCInfo{
						CidrBlockAssociationSet: []ec2types.VpcCidrBlockAssociation{
							{
								CidrBlock: aws.String("172.16.0.0/16"),
								CidrBlockState: &ec2types.VpcCidrBlockState{
									State: cidrBlockStateAssociated,
								},
							},
							{
								CidrBlock: aws.String("1.2.0.0/16"),
								CidrBlockState: &ec2types.VpcCidrBlockState{
									State: cidrBlockStateAssociated,
								},
							},
						},
					},
				},
			},
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "172.16.0.0/16",
								},
							},
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "1.2.0.0/16",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port80,
							},
						},
					},
				},
			},
		},
		{
			name:   "tcp-service with preserveClient IP, hc different",
			svc:    &corev1.Service{},
			tgPort: port80,
			hcPort: port808,
			subnets: []ec2types.Subnet{
				{
					CidrBlock: aws.String("172.16.0.0/19"),
					SubnetId:  aws.String("sn-1"),
				},
				{
					CidrBlock: aws.String("1.2.3.4/19"),
					SubnetId:  aws.String("sn-2"),
				},
			},
			tgProtocol:       elbv2.ProtocolTCP,
			ipAddressType:    elbv2.TargetGroupIPAddressTypeIPv4,
			preserveClientIP: true,
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "0.0.0.0/0",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port80,
							},
						},
					},
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "172.16.0.0/19",
								},
							},
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "1.2.3.4/19",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port808,
							},
						},
					},
				},
			},
		},
		{
			name: "tcp-service with preserve Client IP with different hc port and source range specified",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{
					LoadBalancerSourceRanges: []string{"10.0.0.0/16", "1.2.3.4/24"},
				},
			},
			tgPort: port80,
			hcPort: port808,
			subnets: []ec2types.Subnet{
				{
					CidrBlock: aws.String("172.16.0.0/19"),
					SubnetId:  aws.String("sn-1"),
				},
				{
					CidrBlock: aws.String("1.2.3.4/19"),
					SubnetId:  aws.String("sn-2"),
				},
			},
			tgProtocol:       elbv2.ProtocolTCP,
			ipAddressType:    elbv2.TargetGroupIPAddressTypeIPv4,
			preserveClientIP: true,
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "10.0.0.0/16",
								},
							},
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "1.2.3.4/24",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port80,
							},
						},
					},
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "172.16.0.0/19",
								},
							},
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "1.2.3.4/19",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port808,
							},
						},
					},
				},
			},
		},
		{
			name: "tcp-service with preserve Client IP, hc is traffic port, source range specified ",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{
					LoadBalancerSourceRanges: []string{"10.0.0.0/16", "1.2.3.4/24"},
				},
			},
			tgPort: port80,
			hcPort: port80,
			subnets: []ec2types.Subnet{
				{
					CidrBlock: aws.String("172.16.0.0/19"),
					SubnetId:  aws.String("sn-1"),
				},
				{
					CidrBlock: aws.String("1.2.3.4/19"),
					SubnetId:  aws.String("sn-2"),
				},
			},
			ipAddressType:    elbv2.TargetGroupIPAddressTypeIPv4,
			tgProtocol:       elbv2.ProtocolTCP,
			preserveClientIP: true,
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "10.0.0.0/16",
								},
							},
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "1.2.3.4/24",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port80,
							},
						},
					},
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "172.16.0.0/19",
								},
							},
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "1.2.3.4/19",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port80,
							},
						},
					},
				},
			},
		},
		{
			name: "tcp-service with preserve Client IP, hc is traffic port, source range specified and contains 0/0",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{
					LoadBalancerSourceRanges: []string{"10.0.0.0/16", "1.2.3.4/24", "0.0.0.0/0"},
				},
			},
			tgPort: port80,
			hcPort: port80,
			subnets: []ec2types.Subnet{
				{
					CidrBlock: aws.String("172.16.0.0/19"),
					SubnetId:  aws.String("sn-1"),
				},
				{
					CidrBlock: aws.String("1.2.3.4/19"),
					SubnetId:  aws.String("sn-2"),
				},
			},
			tgProtocol:       elbv2.ProtocolTCP,
			ipAddressType:    elbv2.TargetGroupIPAddressTypeIPv4,
			preserveClientIP: true,
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "10.0.0.0/16",
								},
							},
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "1.2.3.4/24",
								},
							},
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "0.0.0.0/0",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port80,
							},
						},
					},
				},
			},
		},
		{
			name:   "ipv6 preserve client IP enabled",
			svc:    &corev1.Service{},
			tgPort: port80,
			hcPort: port80,
			subnets: []ec2types.Subnet{
				{
					CidrBlock: aws.String("172.16.0.0/19"),
					Ipv6CidrBlockAssociationSet: []ec2types.SubnetIpv6CidrBlockAssociation{
						{
							Ipv6CidrBlock: aws.String("2300:1ab3:ab0:1900::/56"),
						},
					},
					SubnetId: aws.String("sn-1"),
				},
				{
					CidrBlock: aws.String("1.2.3.4/19"),
					Ipv6CidrBlockAssociationSet: []ec2types.SubnetIpv6CidrBlockAssociation{
						{
							Ipv6CidrBlock: aws.String("2000:1ee3:5d0:fe00::/56"),
						},
					},
					SubnetId: aws.String("sn-2"),
				},
			},
			tgProtocol:       elbv2.ProtocolTCP,
			ipAddressType:    elbv2.TargetGroupIPAddressTypeIPv6,
			preserveClientIP: true,
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "::/0",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port80,
							},
						},
					},
				},
			},
		},
		{
			name:   "ipv6 preserve client IP disabled",
			svc:    &corev1.Service{},
			tgPort: port80,
			hcPort: port80,
			subnets: []ec2types.Subnet{
				{
					CidrBlock: aws.String("172.16.0.0/19"),
					Ipv6CidrBlockAssociationSet: []ec2types.SubnetIpv6CidrBlockAssociation{
						{
							Ipv6CidrBlock: aws.String("2300:1ab3:ab0:1900::/64"),
						},
					},
					SubnetId: aws.String("sn-1"),
				},
				{
					CidrBlock: aws.String("1.2.3.4/19"),
					Ipv6CidrBlockAssociationSet: []ec2types.SubnetIpv6CidrBlockAssociation{
						{
							Ipv6CidrBlock: aws.String("2300:1ab3:ab0:1901::/64"),
						},
					},
					SubnetId: aws.String("sn-2"),
				},
			},
			tgProtocol:       elbv2.ProtocolTCP,
			ipAddressType:    elbv2.TargetGroupIPAddressTypeIPv6,
			preserveClientIP: false,
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "2300:1ab3:ab0:1900::/64",
								},
							},
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "2300:1ab3:ab0:1901::/64",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port80,
							},
						},
					},
				},
			},
		},
		{
			name:   "ipv6 preserve client IP enabled, vpc range default",
			svc:    &corev1.Service{},
			scheme: elbv2.LoadBalancerSchemeInternal,
			fetchVPCInfoCalls: []fetchVPCInfoCall{
				{
					wantVPCInfo: networking.VPCInfo{
						Ipv6CidrBlockAssociationSet: []ec2types.VpcIpv6CidrBlockAssociation{
							{
								Ipv6CidrBlock: aws.String("2300:1ab3:ab0:1900::/56"),
								Ipv6CidrBlockState: &ec2types.VpcCidrBlockState{
									State: cidrBlockStateAssociated,
								},
							},
						},
					},
				},
			},
			tgPort: port80,
			hcPort: port80,
			subnets: []ec2types.Subnet{
				{
					CidrBlock: aws.String("172.16.0.0/19"),
					Ipv6CidrBlockAssociationSet: []ec2types.SubnetIpv6CidrBlockAssociation{
						{
							Ipv6CidrBlock: aws.String("2300:1ab3:ab0:1900::/64"),
						},
					},
					SubnetId: aws.String("sn-1"),
				},
				{
					CidrBlock: aws.String("1.2.3.4/19"),
					Ipv6CidrBlockAssociationSet: []ec2types.SubnetIpv6CidrBlockAssociation{
						{
							Ipv6CidrBlock: aws.String("2300:1ab3:ab0:1901::/64"),
						},
					},
					SubnetId: aws.String("sn-2"),
				},
			},
			tgProtocol:       elbv2.ProtocolTCP,
			ipAddressType:    elbv2.TargetGroupIPAddressTypeIPv6,
			preserveClientIP: true,
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "2300:1ab3:ab0:1900::/56",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port80,
							},
						},
					},
				},
			},
		},
		{
			name: "with manage backend SG disabled via annotation",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-manage-backend-security-group-rules": "false",
					},
				},
			},
			tgPort: port80,
			hcPort: port808,
			subnets: []ec2types.Subnet{{
				CidrBlock: aws.String("172.16.0.0/19"),
				SubnetId:  aws.String("az-1"),
			}},
			tgProtocol:    elbv2.ProtocolTCP,
			ipAddressType: elbv2.TargetGroupIPAddressTypeIPv4,
			want:          nil,
		},
		{
			name:   "tcpudp-service with no source ranges configuration",
			svc:    &corev1.Service{},
			tgPort: port80,
			hcPort: port808,
			scheme: elbv2.LoadBalancerSchemeInternetFacing,
			subnets: []ec2types.Subnet{
				{
					CidrBlock: aws.String("172.16.0.0/19"),
					SubnetId:  aws.String("az-1"),
				},
			},
			tgProtocol:    elbv2.ProtocolTCP_UDP,
			ipAddressType: elbv2.TargetGroupIPAddressTypeIPv4,
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "0.0.0.0/0",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port80,
							},
							{
								Protocol: &networkingProtocolUDP,
								Port:     &port80,
							},
						},
					},
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "172.16.0.0/19",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port808,
							},
						},
					},
				},
			},
		},
		{
			name:   "tcpudp-service with no source ranges configuration with same hc",
			svc:    &corev1.Service{},
			tgPort: port80,
			hcPort: port80,
			scheme: elbv2.LoadBalancerSchemeInternetFacing,
			subnets: []ec2types.Subnet{
				{
					CidrBlock: aws.String("172.16.0.0/19"),
					SubnetId:  aws.String("az-1"),
				},
			},
			tgProtocol:    elbv2.ProtocolTCP_UDP,
			ipAddressType: elbv2.TargetGroupIPAddressTypeIPv4,
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "0.0.0.0/0",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port80,
							},
							{
								Protocol: &networkingProtocolUDP,
								Port:     &port80,
							},
						},
					},
				},
			},
		},
		{
			name:   "quic-service with no source ranges configuration, traffic-port hc",
			svc:    &corev1.Service{},
			tgPort: port80,
			hcPort: trafficPort,
			scheme: elbv2.LoadBalancerSchemeInternetFacing,
			subnets: []ec2types.Subnet{
				{
					CidrBlock: aws.String("172.16.0.0/19"),
					SubnetId:  aws.String("az-1"),
				},
			},
			tgProtocol:    elbv2.ProtocolQUIC,
			ipAddressType: elbv2.TargetGroupIPAddressTypeIPv4,
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "0.0.0.0/0",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolUDP,
								Port:     &port80,
							},
						},
					},
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "172.16.0.0/19",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port80,
							},
						},
					},
				},
			},
		},
		{
			name: "quic-service with source ranges, traffic-port hc",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{
					LoadBalancerSourceRanges: []string{"10.0.0.0/16", "1.2.3.4/24"},
				},
			},
			tgPort: port80,
			hcPort: trafficPort,
			scheme: elbv2.LoadBalancerSchemeInternetFacing,
			subnets: []ec2types.Subnet{
				{
					CidrBlock: aws.String("172.16.0.0/19"),
					SubnetId:  aws.String("az-1"),
				},
			},
			tgProtocol:    elbv2.ProtocolQUIC,
			ipAddressType: elbv2.TargetGroupIPAddressTypeIPv4,
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "10.0.0.0/16",
								},
							},
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "1.2.3.4/24",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolUDP,
								Port:     &port80,
							},
						},
					},
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								IPBlock: &elbv2api.IPBlock{
									CIDR: "172.16.0.0/19",
								},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port80,
							},
						},
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			vpcInfoProvider := networking.NewMockVPCInfoProvider(ctrl)
			for _, call := range tt.fetchVPCInfoCalls {
				vpcInfoProvider.EXPECT().FetchVPCInfo(gomock.Any(), gomock.Any(), gomock.Any()).Return(call.wantVPCInfo, call.err).AnyTimes()
			}

			parser := annotations.NewSuffixAnnotationParser("service.beta.kubernetes.io")
			builder := &defaultModelBuildTask{service: tt.svc, annotationParser: parser, ec2Subnets: tt.subnets, preserveClientIP: tt.preserveClientIP,
				defaultIPv4SourceRanges: []string{"0.0.0.0/0"}, defaultIPv6SourceRanges: []string{"::/0"}, vpcInfoProvider: vpcInfoProvider}
			got, _ := builder.buildTargetGroupBindingNetworkingLegacy(context.Background(), tt.svc, tt.svc.Annotations, tt.tgPort, tt.tgProtocol, tt.hcPort, tt.scheme, tt.ipAddressType)
			assert.Equal(t, tt.want, got)
		})
	}
}

func Test_defaultModelBuilderTask_buildTargetGroupBindingNetworking(t *testing.T) {
	networkingProtocolTCP := elbv2api.NetworkingProtocolTCP
	networkingProtocolUDP := elbv2api.NetworkingProtocolUDP
	port80 := intstr.FromInt(80)
	port808 := intstr.FromInt(808)
	trafficPort := intstr.FromString("traffic-port")
	sgBackend := "sg-backend"

	tests := []struct {
		name                   string
		tgPort                 intstr.IntOrString
		hcPort                 intstr.IntOrString
		tgProtocol             elbv2.Protocol
		disableRestrictedRules bool
		backendSGIDToken       core.StringToken
		want                   *elbv2modelk8s.TargetGroupBindingNetworking
	}{
		{
			name:                   "tcp with restricted rules disabled",
			tgPort:                 port80,
			hcPort:                 trafficPort,
			tgProtocol:             elbv2.ProtocolTCP,
			backendSGIDToken:       core.LiteralStringToken(sgBackend),
			disableRestrictedRules: true,
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								SecurityGroup: &elbv2modelk8s.SecurityGroup{GroupID: core.LiteralStringToken(sgBackend)},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
							},
						},
					},
				},
			},
		},
		{
			name:                   "udp with restricted rules disabled",
			tgPort:                 port80,
			hcPort:                 trafficPort,
			tgProtocol:             elbv2.ProtocolUDP,
			backendSGIDToken:       core.LiteralStringToken(sgBackend),
			disableRestrictedRules: true,
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								SecurityGroup: &elbv2modelk8s.SecurityGroup{GroupID: core.LiteralStringToken(sgBackend)},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
							},
							{
								Protocol: &networkingProtocolUDP,
							},
						},
					},
				},
			},
		},
		{
			name:             "tcp with port restricted rules",
			tgPort:           port80,
			hcPort:           trafficPort,
			tgProtocol:       elbv2.ProtocolTCP,
			backendSGIDToken: core.LiteralStringToken(sgBackend),
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								SecurityGroup: &elbv2modelk8s.SecurityGroup{GroupID: core.LiteralStringToken(sgBackend)},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port80,
							},
						},
					},
				},
			},
		},
		{
			name:             "tls with port restricted rules",
			tgPort:           port80,
			hcPort:           trafficPort,
			tgProtocol:       elbv2.ProtocolTLS,
			backendSGIDToken: core.LiteralStringToken(sgBackend),
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								SecurityGroup: &elbv2modelk8s.SecurityGroup{GroupID: core.LiteralStringToken(sgBackend)},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port80,
							},
						},
					},
				},
			},
		},
		{
			name:             "udp with port restricted rules",
			tgPort:           port80,
			hcPort:           trafficPort,
			backendSGIDToken: core.LiteralStringToken(sgBackend),
			tgProtocol:       elbv2.ProtocolUDP,
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								SecurityGroup: &elbv2modelk8s.SecurityGroup{GroupID: core.LiteralStringToken(sgBackend)},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolUDP,
								Port:     &port80,
							},
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port80,
							},
						},
					},
				},
			},
		},
		{
			name:             "tcp with port restricted rules, different hc",
			tgPort:           port80,
			hcPort:           port808,
			backendSGIDToken: core.LiteralStringToken(sgBackend),
			tgProtocol:       elbv2.ProtocolTCP,
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								SecurityGroup: &elbv2modelk8s.SecurityGroup{GroupID: core.LiteralStringToken(sgBackend)},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port80,
							},
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port808,
							},
						},
					},
				},
			},
		},
		{
			name:             "udp with port restricted rules, different hc",
			tgPort:           port80,
			hcPort:           port808,
			backendSGIDToken: core.LiteralStringToken(sgBackend),
			tgProtocol:       elbv2.ProtocolUDP,
			want: &elbv2modelk8s.TargetGroupBindingNetworking{
				Ingress: []elbv2modelk8s.NetworkingIngressRule{
					{
						From: []elbv2modelk8s.NetworkingPeer{
							{
								SecurityGroup: &elbv2modelk8s.SecurityGroup{GroupID: core.LiteralStringToken(sgBackend)},
							},
						},
						Ports: []elbv2api.NetworkingPort{
							{
								Protocol: &networkingProtocolUDP,
								Port:     &port80,
							},
							{
								Protocol: &networkingProtocolTCP,
								Port:     &port808,
							},
						},
					},
				},
			},
		},
		{
			name:       "no backend SG configured",
			tgPort:     port80,
			hcPort:     port808,
			tgProtocol: elbv2.ProtocolUDP,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := &defaultModelBuildTask{disableRestrictedSGRules: tt.disableRestrictedRules, backendSGIDToken: tt.backendSGIDToken}
			got, _ := builder.buildTargetGroupBindingNetworking(context.Background(), tt.tgPort, tt.hcPort, tt.tgProtocol)
			assert.Equal(t, tt.want, got)
		})
	}

}

func Test_defaultModelBuilder_buildPreserveClientIPFlag(t *testing.T) {
	tests := []struct {
		testName   string
		targetType elbv2.TargetType
		tgAttrs    []elbv2.TargetGroupAttribute
		want       bool
		wantErr    error
	}{
		{
			testName:   "IP mode default",
			targetType: elbv2.TargetTypeIP,
			tgAttrs: []elbv2.TargetGroupAttribute{
				{
					Key:   shared_constants.TGAttributeProxyProtocolV2Enabled,
					Value: "false",
				},
				{
					Key:   "target.group-attr-1",
					Value: "80",
				},
				{
					Key:   "t2.enabled",
					Value: "false",
				},
			},
			want: false,
		},
		{
			testName:   "IP mode annotation",
			targetType: elbv2.TargetTypeIP,
			tgAttrs: []elbv2.TargetGroupAttribute{
				{
					Key:   "key1",
					Value: "value",
				},
				{
					Key:   shared_constants.TGAttributePreserveClientIPEnabled,
					Value: "true",
				},
			},
			want: true,
		},
		{
			testName:   "Instance mode default",
			targetType: elbv2.TargetTypeInstance,
			want:       true,
		},
		{
			testName:   "Instance mode annotation",
			targetType: elbv2.TargetTypeInstance,
			tgAttrs: []elbv2.TargetGroupAttribute{
				{
					Key:   shared_constants.TGAttributePreserveClientIPEnabled,
					Value: "false",
				},
				{
					Key:   "key1",
					Value: "value",
				},
			},
			want: false,
		},
		{
			testName:   "Attribute Parse error",
			targetType: elbv2.TargetTypeInstance,
			tgAttrs: []elbv2.TargetGroupAttribute{
				{
					Key:   shared_constants.TGAttributePreserveClientIPEnabled,
					Value: " FalSe",
				},
				{
					Key:   "key1",
					Value: "value",
				},
			},
			wantErr: errors.New("failed to parse attribute preserve_client_ip.enabled= FalSe: strconv.ParseBool: parsing \" FalSe\": invalid syntax"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.testName, func(t *testing.T) {
			parser := annotations.NewSuffixAnnotationParser("service.beta.kubernetes.io")
			builder := &defaultModelBuildTask{
				annotationParser: parser,
			}
			got, err := builder.buildPreserveClientIPFlag(context.Background(), tt.targetType, tt.tgAttrs)
			if tt.wantErr != nil {
				assert.EqualError(t, err, tt.wantErr.Error())
			} else {
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func Test_defaultModelBuilder_buildTargetType(t *testing.T) {

	tests := []struct {
		testName           string
		svc                *corev1.Service
		defaultTargetType  string
		want               elbv2.TargetType
		enableIPTargetType *bool
		wantErr            error
	}{
		{
			testName: "empty annotation",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{
							Name:       "http",
							Port:       80,
							TargetPort: intstr.FromInt(80),
							Protocol:   corev1.ProtocolTCP,
						},
					},
				},
			},
			want: elbv2.TargetTypeInstance,
		},
		{
			testName: "default type ip",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{
							Name:       "http",
							Port:       80,
							TargetPort: intstr.FromInt(80),
							Protocol:   corev1.ProtocolTCP,
						},
					},
				},
			},
			defaultTargetType: "ip",
			want:              elbv2.TargetTypeIP,
		},
		{
			testName: "lb type nlb-ip",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-type": "nlb-ip",
					},
				},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{
							Name:       "http",
							Port:       80,
							TargetPort: intstr.FromInt(80),
							Protocol:   corev1.ProtocolTCP,
						},
					},
				},
			},
			want: elbv2.TargetTypeIP,
		},
		{
			testName: "lb type external, target instance",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-type":            "external",
						"service.beta.kubernetes.io/aws-load-balancer-nlb-target-type": "instance",
					},
				},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{
							Name:       "http",
							Port:       80,
							TargetPort: intstr.FromInt(80),
							Protocol:   corev1.ProtocolTCP,
						},
					},
				},
			},
			want: elbv2.TargetTypeInstance,
		},
		{
			testName: "lb type external, target ip",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-type":            "external",
						"service.beta.kubernetes.io/aws-load-balancer-nlb-target-type": "ip",
					},
				},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{
							Name:       "http",
							Port:       80,
							TargetPort: intstr.FromInt(80),
							Protocol:   corev1.ProtocolTCP,
						},
					},
				},
			},
			want: elbv2.TargetTypeIP,
		},
		{
			testName: "enableIPTargetType is false, target ip",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-type":            "external",
						"service.beta.kubernetes.io/aws-load-balancer-nlb-target-type": "ip",
					},
				},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{
							Name:       "http",
							Port:       80,
							TargetPort: intstr.FromInt(80),
							Protocol:   corev1.ProtocolTCP,
						},
					},
				},
			},
			enableIPTargetType: aws.Bool(false),
			wantErr:            errors.New("unsupported targetType: ip when EnableIPTargetType is false"),
		},
		{
			testName: "external, ClusterIP with target type instance",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-type":            "external",
						"service.beta.kubernetes.io/aws-load-balancer-nlb-target-type": "instance",
					},
				},
				Spec: corev1.ServiceSpec{
					Type: corev1.ServiceTypeClusterIP,
					Ports: []corev1.ServicePort{
						{
							Name:       "http",
							Port:       80,
							TargetPort: intstr.FromInt(80),
							Protocol:   corev1.ProtocolTCP,
						},
					},
				},
			},
			wantErr: errors.New("unsupported service type \"ClusterIP\" for load balancer target type \"instance\""),
		},
		{
			testName: "load balancer class, default target type",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{
					Type:              corev1.ServiceTypeLoadBalancer,
					LoadBalancerClass: aws.String("service.k8s.aws/nlb"),
					Ports: []corev1.ServicePort{
						{
							Name:       "http",
							Port:       80,
							TargetPort: intstr.FromInt(80),
							Protocol:   corev1.ProtocolTCP,
							NodePort:   31223,
						},
					},
				},
			},
			want: elbv2.TargetTypeInstance,
		},
		{
			testName: "allocate load balancer node ports false",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{
					Type:              corev1.ServiceTypeLoadBalancer,
					LoadBalancerClass: aws.String("service.k8s.aws/nlb"),
					Ports: []corev1.ServicePort{
						{
							Name:       "http",
							Port:       80,
							TargetPort: intstr.FromInt(80),
							Protocol:   corev1.ProtocolTCP,
							NodePort:   31223,
						},
					},
					AllocateLoadBalancerNodePorts: aws.Bool(false),
				},
			},
			want: elbv2.TargetTypeInstance,
		},
		{
			testName: "allocate load balancer node ports false, node port unspecified",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{
					Type:              corev1.ServiceTypeLoadBalancer,
					LoadBalancerClass: aws.String("service.k8s.aws/nlb"),
					Ports: []corev1.ServicePort{
						{
							Name:       "http",
							Port:       80,
							TargetPort: intstr.FromInt(80),
							Protocol:   corev1.ProtocolTCP,
						},
					},
					AllocateLoadBalancerNodePorts: aws.Bool(false),
				},
			},
			wantErr: errors.New("unable to support instance target type with an unallocated NodePort"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.testName, func(t *testing.T) {
			parser := annotations.NewSuffixAnnotationParser("service.beta.kubernetes.io")
			builder := &defaultModelBuildTask{
				annotationParser:  parser,
				service:           tt.svc,
				defaultTargetType: elbv2.TargetType(tt.defaultTargetType),
			}
			if tt.defaultTargetType == "" {
				builder.defaultTargetType = elbv2.TargetTypeInstance
			}
			if tt.enableIPTargetType == nil {
				builder.enableIPTargetType = true
			} else {
				builder.enableIPTargetType = *tt.enableIPTargetType
			}
			got, err := builder.buildTargetType(context.Background(), tt.svc, tt.svc.Annotations, tt.svc.Spec.Ports[0])
			if tt.wantErr != nil {
				assert.EqualError(t, err, tt.wantErr.Error())
			} else {
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func Test_defaultModelBuilder_buildTargetGroupBindingNodeSelector(t *testing.T) {
	tests := []struct {
		testName   string
		svc        *corev1.Service
		targetType elbv2.TargetType
		want       *metav1.LabelSelector
		wantErr    error
	}{
		{
			testName:   "IP target empty selector",
			targetType: elbv2.TargetTypeIP,
			svc:        &corev1.Service{},
		},
		{
			testName:   "IP Target with selector",
			targetType: elbv2.TargetTypeIP,
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-target-node-labels": "key1=value1, k2=v2",
					},
				},
			},
		},
		{
			testName:   "Instance target empty selector",
			targetType: elbv2.TargetTypeInstance,
			svc:        &corev1.Service{},
		},
		{
			testName:   "Instance target with selector",
			targetType: elbv2.TargetTypeInstance,
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-target-node-labels": "key1=value1, key2=value.2",
					},
				},
			},
			want: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"key1": "value1",
					"key2": "value.2",
				},
			},
		},
		{
			testName:   "Instance target with invalid selector",
			targetType: elbv2.TargetTypeInstance,
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-target-node-labels": "key1=value1, invalid",
					},
				},
			},
			wantErr: errors.New("failed to parse stringMap annotation, service.beta.kubernetes.io/aws-load-balancer-target-node-labels: key1=value1, invalid"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.testName, func(t *testing.T) {
			parser := annotations.NewSuffixAnnotationParser("service.beta.kubernetes.io")
			builder := &defaultModelBuildTask{
				annotationParser: parser,
				service:          tt.svc,
			}
			got, err := builder.buildTargetGroupBindingNodeSelector(context.Background(), tt.svc.Annotations, tt.targetType)
			if tt.wantErr != nil {
				assert.EqualError(t, err, tt.wantErr.Error())
			} else {
				assert.Equal(t, tt.want, got)
			}

		})
	}
}

func Test_defaultModelBuilder_buildTargetGroupHealthCheckPort(t *testing.T) {
	tests := []struct {
		testName    string
		svc         *corev1.Service
		defaultPort string
		targetType  elbv2.TargetType
		want        intstr.IntOrString
		wantErr     error
	}{
		{
			testName:    "default traffic-port",
			svc:         &corev1.Service{},
			defaultPort: "traffic-port",
			want:        intstr.FromString("traffic-port"),
			targetType:  elbv2.TargetTypeInstance,
		},
		{
			testName: "with annotation",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-port": "34576",
					},
				},
			},
			defaultPort: "traffic-port",
			want:        intstr.FromInt(34576),
			targetType:  elbv2.TargetTypeInstance,
		},
		{
			testName: "unsupported annotation value",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-port": "a34576",
					},
				},
			},
			defaultPort: "traffic-port",
			wantErr:     errors.New("failed to resolve healthCheckPort: unable to find port a34576 on service /"),
			targetType:  elbv2.TargetTypeInstance,
		},
		{
			testName:    "default health check nodeport",
			svc:         &corev1.Service{},
			defaultPort: "31227",
			want:        intstr.FromInt(31227),
			targetType:  elbv2.TargetTypeInstance,
		},
		{
			testName:    "invalid default",
			svc:         &corev1.Service{},
			defaultPort: "abs",
			wantErr:     errors.New("failed to resolve healthCheckPort: unable to find port abs on service /"),
			targetType:  elbv2.TargetTypeInstance,
		},
		{
			testName: "resolve port name instance",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-port": "health",
					},
				},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{
							Name:       "traffic",
							Port:       80,
							TargetPort: intstr.FromInt(80),
							NodePort:   31227,
							Protocol:   corev1.ProtocolTCP,
						},
						{
							Name:       "health",
							Port:       1234,
							TargetPort: intstr.FromInt(1234),
							NodePort:   30987,
							Protocol:   corev1.ProtocolTCP,
						},
					},
				},
			},
			defaultPort: "8080",
			want:        intstr.FromInt(30987),
			targetType:  elbv2.TargetTypeInstance,
		},
		{
			testName: "invalid port name",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-port": "absent",
					},
				},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{
							Name:       "traffic",
							Port:       80,
							TargetPort: intstr.FromInt(80),
							NodePort:   31227,
							Protocol:   corev1.ProtocolTCP,
						},
						{
							Name:       "health",
							Port:       1234,
							TargetPort: intstr.FromInt(1234),
							NodePort:   30987,
							Protocol:   corev1.ProtocolTCP,
						},
					},
				},
			},
			defaultPort: "8080",
			wantErr:     errors.New("failed to resolve healthCheckPort: unable to find port absent on service /"),
			targetType:  elbv2.TargetTypeInstance,
		},
		{
			testName: "resolve port name IP",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-healthcheck-port": "health",
					},
				},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{
							Name:       "traffic",
							Port:       80,
							TargetPort: intstr.FromInt(80),
							NodePort:   31227,
							Protocol:   corev1.ProtocolTCP,
						},
						{
							Name:       "health",
							Port:       1234,
							TargetPort: intstr.FromInt(1234),
							NodePort:   30987,
							Protocol:   corev1.ProtocolTCP,
						},
					},
				},
			},
			defaultPort: "8080",
			want:        intstr.FromInt(1234),
			targetType:  elbv2.TargetTypeIP,
		},
	}
	for _, tt := range tests {
		t.Run(tt.testName, func(t *testing.T) {
			parser := annotations.NewSuffixAnnotationParser("service.beta.kubernetes.io")
			builder := &defaultModelBuildTask{
				annotationParser:       parser,
				service:                tt.svc,
				defaultHealthCheckPort: tt.defaultPort,
			}
			got, err := builder.buildTargetGroupHealthCheckPort(context.Background(), tt.svc, tt.svc.Annotations, tt.defaultPort, tt.targetType)
			if tt.wantErr != nil {
				assert.EqualError(t, err, tt.wantErr.Error())
			} else {
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func Test_defaultModelBuildTask_buildTargetGroupBindingMultiClusterFlag(t *testing.T) {
	tests := []struct {
		name    string
		svc     *corev1.Service
		want    bool
		wantErr bool
	}{
		{
			name: "no annotation",
			svc:  &corev1.Service{},
			want: false,
		},
		{
			name: "false annotation",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-multi-cluster-target-group": "false",
					},
				},
			},
			want: false,
		},
		{
			name: "true annotation",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-multi-cluster-target-group": "true",
					},
				},
			},
			want: true,
		},
		{
			name: "not a bool",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-multi-cluster-target-group": "cat",
					},
				},
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			task := &defaultModelBuildTask{
				annotationParser: annotations.NewSuffixAnnotationParser("service.beta.kubernetes.io"),
			}
			got, err := task.buildTargetGroupBindingMultiClusterFlag(tt.svc.Annotations)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func Test_defaultModelBuildTask_buildTargetGroupTags(t *testing.T) {
	tests := []struct {
		name                string
		enabledFeatureGates func() config.FeatureGates
		defaultTags         map[string]string
		svc                 *corev1.Service
		wantTags            map[string]string
		wantErr             bool
	}{
		{
			name:                "no default tags, no annotation tags",
			enabledFeatureGates: func() config.FeatureGates { return config.NewFeatureGates() },
			defaultTags:         map[string]string{},
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{},
				},
			},
			wantTags: map[string]string{},
			wantErr:  false,
		},
		{
			name:                "no default tags, annotation tags",
			enabledFeatureGates: func() config.FeatureGates { return config.NewFeatureGates() },
			defaultTags:         map[string]string{},
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-additional-resource-tags": "k1=v1,k2=v2,k3=v3",
					},
				},
			},
			wantTags: map[string]string{
				"k1": "v1",
				"k2": "v2",
				"k3": "v3",
			},
			wantErr: false,
		},
		{
			name:                "default tags, no annotation tags",
			enabledFeatureGates: func() config.FeatureGates { return config.NewFeatureGates() },
			defaultTags: map[string]string{
				"k1": "v10",
				"k2": "v20",
			},
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{},
				},
			},
			wantTags: map[string]string{
				"k1": "v10",
				"k2": "v20",
			},
			wantErr: false,
		},
		{
			name: "default tags, annotation tags, collision where default tags take priority",
			enabledFeatureGates: func() config.FeatureGates {
				featureGates := config.NewFeatureGates()
				featureGates.Disable(config.EnableDefaultTagsLowPriority)
				return featureGates
			},
			defaultTags: map[string]string{
				"k1": "v10",
				"k2": "v20",
			},
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-additional-resource-tags": "k1=v1,k2=v2,k3=v3",
					},
				},
			},
			wantTags: map[string]string{
				"k1": "v10",
				"k2": "v20",
				"k3": "v3",
			},
			wantErr: false,
		},
		{
			name: "default tags, annotation tags, collision where annotation tags take priority",
			enabledFeatureGates: func() config.FeatureGates {
				featureGates := config.NewFeatureGates()
				featureGates.Enable(config.EnableDefaultTagsLowPriority)
				return featureGates
			},
			defaultTags: map[string]string{
				"k1": "v10",
				"k2": "v20",
			},
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-additional-resource-tags": "k1=v1,k2=v2,k3=v3",
					},
				},
			},
			wantTags: map[string]string{
				"k1": "v1",
				"k2": "v2",
				"k3": "v3",
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			task := &defaultModelBuildTask{
				featureGates:     tt.enabledFeatureGates(),
				defaultTags:      tt.defaultTags,
				annotationParser: annotations.NewSuffixAnnotationParser("service.beta.kubernetes.io"),
				service:          tt.svc,
			}
			got, err := task.buildTargetGroupTags(context.Background())
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.wantTags, got)
			}
			for key, value := range tt.wantTags {
				assert.Contains(t, got, key)
				assert.Equal(t, value, got[key])
			}
		})
	}
}

func Test_defaultModelBuilderTask_buildTargetGroupIPAddressType(t *testing.T) {
	stack := core.NewDefaultStack(core.StackID{Name: "test-stack"})
	tests := []struct {
		name         string
		lbIPAddrType elbv2.IPAddressType
		svcFamilies  []corev1.IPFamily
		want         elbv2.TargetGroupIPAddressType
		wantErr      bool
	}{
		{
			name:         "IPv4-only service, IPv4-only LB",
			lbIPAddrType: elbv2.IPAddressTypeIPV4,
			svcFamilies:  []corev1.IPFamily{corev1.IPv4Protocol},
			want:         elbv2.TargetGroupIPAddressTypeIPv4,
		},
		{
			name:         "IPv4-only service, dual-stack LB",
			lbIPAddrType: elbv2.IPAddressTypeDualStack,
			svcFamilies:  []corev1.IPFamily{corev1.IPv4Protocol},
			want:         elbv2.TargetGroupIPAddressTypeIPv4,
		},
		{
			name:         "IPv6 service, dual-stack LB",
			lbIPAddrType: elbv2.IPAddressTypeDualStack,
			svcFamilies:  []corev1.IPFamily{corev1.IPv6Protocol},
			want:         elbv2.TargetGroupIPAddressTypeIPv6,
		},
		{
			name:         "IPv6 service, dualstack-without-public-ipv4 LB",
			lbIPAddrType: elbv2.IPAddressTypeDualStackWithoutPublicIPV4,
			svcFamilies:  []corev1.IPFamily{corev1.IPv6Protocol},
			want:         elbv2.TargetGroupIPAddressTypeIPv6,
		},
		{
			name:         "IPv6 service, IPv4-only LB — error",
			lbIPAddrType: elbv2.IPAddressTypeIPV4,
			svcFamilies:  []corev1.IPFamily{corev1.IPv6Protocol},
			wantErr:      true,
		},
		{
			name:         "both families, dual-stack LB — IPv6 wins (first match)",
			lbIPAddrType: elbv2.IPAddressTypeDualStack,
			svcFamilies:  []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol},
			want:         elbv2.TargetGroupIPAddressTypeIPv6,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lb := elbv2.NewLoadBalancer(stack, "LB", elbv2.LoadBalancerSpec{
				IPAddressType: tt.lbIPAddrType,
			})
			task := &defaultModelBuildTask{
				loadBalancer: lb,
			}
			svc := &corev1.Service{
				Spec: corev1.ServiceSpec{IPFamilies: tt.svcFamilies},
			}
			got, err := task.buildTargetGroupIPAddressType(context.Background(), svc)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func Test_buildTargetGroupQuicCidEncryptionEnabled(t *testing.T) {
	quicAnnotation := "service.beta.kubernetes.io/" + annotations.SvcLBSuffixQuicCidEncryption
	tests := []struct {
		name        string
		annotations map[string]string
		tgProtocol  elbv2.Protocol
		expected    *bool
		wantError   bool
	}{
		{
			name:        "annotation absent",
			annotations: map[string]string{},
			tgProtocol:  elbv2.ProtocolQUIC,
			expected:    nil,
		},
		{
			name:        "annotation true on QUIC",
			annotations: map[string]string{quicAnnotation: "true"},
			tgProtocol:  elbv2.ProtocolQUIC,
			expected:    aws.Bool(true),
		},
		{
			name:        "annotation true on TCP_QUIC",
			annotations: map[string]string{quicAnnotation: "true"},
			tgProtocol:  elbv2.ProtocolTCP_QUIC,
			expected:    aws.Bool(true),
		},
		{
			name:        "annotation false on QUIC",
			annotations: map[string]string{quicAnnotation: "false"},
			tgProtocol:  elbv2.ProtocolQUIC,
			expected:    aws.Bool(false),
		},
		{
			name:        "annotation true on non-QUIC returns nil",
			annotations: map[string]string{quicAnnotation: "true"},
			tgProtocol:  elbv2.ProtocolTCP,
			expected:    nil,
		},
		{
			name:        "annotation false on non-QUIC returns nil",
			annotations: map[string]string{quicAnnotation: "false"},
			tgProtocol:  elbv2.ProtocolTCP,
			expected:    nil,
		},
		{
			name:        "annotation invalid value",
			annotations: map[string]string{quicAnnotation: "notabool"},
			tgProtocol:  elbv2.ProtocolQUIC,
			wantError:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parser := annotations.NewSuffixAnnotationParser("service.beta.kubernetes.io")
			builder := &defaultModelBuildTask{
				annotationParser: parser,
			}
			result, err := builder.buildTargetGroupQuicCidEncryptionEnabled(tt.annotations, tt.tgProtocol)
			if tt.wantError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expected, result)
			}
		})
	}
}

func Test_defaultModelBuildTask_buildTargetGroupName_quicCidEncryption(t *testing.T) {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "my-ns",
			Name:      "my-svc",
			UID:       "my-uid",
		},
	}
	builder := &defaultModelBuildTask{clusterName: "foo"}
	hc := &elbv2.TargetGroupHealthCheckConfig{}

	nameFor := func(quic *bool) string {
		return builder.buildTargetGroupName(context.Background(), nil, svc, intstr.FromInt(443), 443,
			elbv2.TargetTypeIP, elbv2.ProtocolTCP_QUIC, elbv2.TargetGroupIPAddressTypeIPv4, hc, quic)
	}

	enabled := true
	disabled := false

	// nil and explicit false hash identically (both "not enabled"), so existing
	// non-encryption target groups keep their current names (no upgrade churn).
	assert.Equal(t, nameFor(nil), nameFor(&disabled),
		"unset and disabled QUIC CID encryption must produce the same name")

	// Enabling produces a distinct name so replacement gets a new TG name.
	assert.NotEqual(t, nameFor(nil), nameFor(&enabled),
		"enabling QUIC CID encryption must produce a distinct target group name")
}

func Test_buildTargetGroupQuicCidEncryptionKeyDelivery(t *testing.T) {
	kdAnnotation := "service.beta.kubernetes.io/" + annotations.SvcLBSuffixQuicCidEncryptionKeyDelivery
	tests := []struct {
		name        string
		annotations map[string]string
		tgProtocol  elbv2.Protocol
		expected    *elbv2api.QuicCidEncryptionKeyDelivery
		wantError   bool
	}{
		{
			name:        "annotation absent",
			annotations: map[string]string{},
			tgProtocol:  elbv2.ProtocolQUIC,
			expected:    nil,
		},
		{
			name:        "annotation present on non-QUIC is ignored",
			annotations: map[string]string{kdAnnotation: `{"mode":"CustomerManaged"}`},
			tgProtocol:  elbv2.ProtocolTCP,
			expected:    nil,
		},
		{
			name:        "customer managed on QUIC",
			annotations: map[string]string{kdAnnotation: `{"mode":"CustomerManaged"}`},
			tgProtocol:  elbv2.ProtocolQUIC,
			expected:    &elbv2api.QuicCidEncryptionKeyDelivery{Mode: elbv2api.QuicCidEncryptionKeyDeliveryModeCustomerManaged},
		},
		{
			name:        "lbc managed on TCP_QUIC",
			annotations: map[string]string{kdAnnotation: `{"mode":"LBCManaged"}`},
			tgProtocol:  elbv2.ProtocolTCP_QUIC,
			expected:    &elbv2api.QuicCidEncryptionKeyDelivery{Mode: elbv2api.QuicCidEncryptionKeyDeliveryModeLBCManaged},
		},
		{
			name:        "invalid json",
			annotations: map[string]string{kdAnnotation: `{not-json`},
			tgProtocol:  elbv2.ProtocolQUIC,
			wantError:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parser := annotations.NewSuffixAnnotationParser("service.beta.kubernetes.io")
			builder := &defaultModelBuildTask{
				annotationParser: parser,
			}
			result, err := builder.buildTargetGroupQuicCidEncryptionKeyDelivery(tt.annotations, tt.tgProtocol)
			if tt.wantError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expected, result)
			}
		})
	}
}
