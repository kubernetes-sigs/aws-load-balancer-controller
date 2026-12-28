package service

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2sdk "github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/annotations"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/aws/services"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/config"
	ec2model "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/ec2"
	elbv2model "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/elbv2"
)

func Test_buildCIDRsFromSourceRanges_buildCIDRsFromSourceRanges(t *testing.T) {
	type fields struct {
		svc                   *corev1.Service
		ipAddressType         elbv2model.IPAddressType
		prefixListsConfigured bool
	}
	tests := []struct {
		name    string
		fields  fields
		want    []string
		wantErr bool
	}{
		{
			name: "default IPv4",
			fields: fields{
				svc: &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{},
					},
				},
				ipAddressType:         elbv2model.IPAddressTypeIPV4,
				prefixListsConfigured: false,
			},
			wantErr: false,
			want: []string{
				"0.0.0.0/0",
			},
		},
		{
			name: "default dualstack",
			fields: fields{
				svc: &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"service.beta.kubernetes.io/aws-load-balancer-ip-address-type": "dualstack",
						},
					},
				},
				ipAddressType:         elbv2model.IPAddressTypeDualStack,
				prefixListsConfigured: false,
			},
			wantErr: false,
			want: []string{
				"0.0.0.0/0",
				"::/0",
			},
		},
		{
			name: "no ip range but prefix list",
			fields: fields{
				svc: &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"service.beta.kubernetes.io/aws-load-balancer-ip-address-type": "dualstack",
						},
					},
				},
				ipAddressType:         elbv2model.IPAddressTypeDualStack,
				prefixListsConfigured: true,
			},
			wantErr: false,
			want:    nil,
		},
		{
			name: "valid non-canonical IPv4 specified in service.beta.kubernetes.io/load-balancer-source-ranges",
			fields: fields{
				svc: &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"service.beta.kubernetes.io/load-balancer-source-ranges": "100.68.0.18/18",
						},
					},
				},
				ipAddressType:         elbv2model.IPAddressTypeIPV4,
				prefixListsConfigured: false,
			},
			wantErr: false,
			want: []string{
				"100.68.0.0/18",
			},
		},
		{
			name: "valid non-canonical IPv6 specified in service.beta.kubernetes.io/load-balancer-source-ranges",
			fields: fields{
				svc: &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"service.beta.kubernetes.io/aws-load-balancer-ip-address-type": "dualstack",
							"service.beta.kubernetes.io/load-balancer-source-ranges":       "fe80:0000:0000:0000::/64",
						},
					},
				},
				ipAddressType:         elbv2model.IPAddressTypeDualStack,
				prefixListsConfigured: false,
			},
			wantErr: false,
			want: []string{
				"fe80::/64",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t1 *testing.T) {
			annotationParser := annotations.NewSuffixAnnotationParser("service.beta.kubernetes.io")
			task := &defaultModelBuildTask{
				annotationParser: annotationParser,
				service:          tt.fields.svc,
			}
			got, err := task.buildCIDRsFromSourceRanges(context.Background(), tt.fields.ipAddressType, tt.fields.prefixListsConfigured)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, got, tt.want)
			}
		})
	}
}

func Test_buildCIDRsFromSourceRanges_buildManagedSecurityGroupIngressPermissions(t *testing.T) {
	type fields struct {
		svc           *corev1.Service
		ipAddressType elbv2model.IPAddressType
	}
	tests := []struct {
		name    string
		fields  fields
		want    []ec2model.IPPermission
		wantErr bool
	}{
		{
			name: "default IPv4",
			fields: fields{
				svc: &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{},
					},
					Spec: corev1.ServiceSpec{
						Type: corev1.ServiceTypeNodePort,
						Ports: []corev1.ServicePort{
							{
								Name:     "http",
								Port:     80,
								NodePort: 18080,
							},
						},
					},
				},
				ipAddressType: elbv2model.IPAddressTypeIPV4,
			},
			wantErr: false,
			want: []ec2model.IPPermission{
				{
					IPProtocol: "",
					FromPort:   aws.Int32(80),
					ToPort:     aws.Int32(80),
					IPRanges: []ec2model.IPRange{
						{
							CIDRIP: "0.0.0.0/0",
						},
					},
				},
			},
		},
		{
			name: "default dualstack",
			fields: fields{
				svc: &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"service.beta.kubernetes.io/aws-load-balancer-ip-address-type": "daulstack",
						},
					},
					Spec: corev1.ServiceSpec{
						Type: corev1.ServiceTypeNodePort,
						Ports: []corev1.ServicePort{
							{
								Name:     "http",
								Port:     80,
								NodePort: 18080,
							},
						},
					},
				},
				ipAddressType: elbv2model.IPAddressTypeDualStack,
			},
			wantErr: false,
			want: []ec2model.IPPermission{
				{
					IPProtocol: "",
					FromPort:   aws.Int32(80),
					ToPort:     aws.Int32(80),
					IPRanges: []ec2model.IPRange{
						{
							CIDRIP: "0.0.0.0/0",
						},
					},
				},
				{
					IPProtocol: "",
					FromPort:   aws.Int32(80),
					ToPort:     aws.Int32(80),
					IPv6Range: []ec2model.IPv6Range{
						{
							CIDRIPv6: "::/0",
						},
					},
				},
			},
		},
		{
			name: "IPv4 with ICMP for path MTU discovery",
			fields: fields{
				svc: &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"service.beta.kubernetes.io/aws-load-balancer-enable-icmp-for-path-mtu-discovery": "on",
						},
					},
					Spec: corev1.ServiceSpec{
						Type: corev1.ServiceTypeNodePort,
						Ports: []corev1.ServicePort{
							{
								Name:     "http",
								Port:     80,
								NodePort: 18080,
								Protocol: corev1.ProtocolTCP,
							},
						},
					},
				},
				ipAddressType: elbv2model.IPAddressTypeIPV4,
			},
			wantErr: false,
			want: []ec2model.IPPermission{
				{
					IPProtocol: "tcp",
					FromPort:   aws.Int32(80),
					ToPort:     aws.Int32(80),
					IPRanges: []ec2model.IPRange{
						{
							CIDRIP: "0.0.0.0/0",
						},
					},
				},
				{
					IPProtocol: "icmp",
					FromPort:   aws.Int32(3),
					ToPort:     aws.Int32(4),
					IPRanges: []ec2model.IPRange{
						{
							CIDRIP: "0.0.0.0/0",
						},
					},
				},
			},
		},
		{
			name: "dualstack with ICMP for path MTU discovery",
			fields: fields{
				svc: &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"service.beta.kubernetes.io/aws-load-balancer-enable-icmp-for-path-mtu-discovery": "on",
						},
					},
					Spec: corev1.ServiceSpec{
						Type: corev1.ServiceTypeNodePort,
						Ports: []corev1.ServicePort{
							{
								Name:     "http",
								Port:     80,
								NodePort: 18080,
								Protocol: corev1.ProtocolTCP,
							},
						},
					},
				},
				ipAddressType: elbv2model.IPAddressTypeDualStack,
			},
			wantErr: false,
			want: []ec2model.IPPermission{
				{
					IPProtocol: "tcp",
					FromPort:   aws.Int32(80),
					ToPort:     aws.Int32(80),
					IPRanges: []ec2model.IPRange{
						{
							CIDRIP: "0.0.0.0/0",
						},
					},
				},
				{
					IPProtocol: "icmp",
					FromPort:   aws.Int32(3),
					ToPort:     aws.Int32(4),
					IPRanges: []ec2model.IPRange{
						{
							CIDRIP: "0.0.0.0/0",
						},
					},
				},
				{
					IPProtocol: "tcp",
					FromPort:   aws.Int32(80),
					ToPort:     aws.Int32(80),
					IPv6Range: []ec2model.IPv6Range{
						{
							CIDRIPv6: "::/0",
						},
					},
				},
				{
					IPProtocol: "icmpv6",
					FromPort:   aws.Int32(2),
					ToPort:     aws.Int32(0),
					IPv6Range: []ec2model.IPv6Range{
						{
							CIDRIPv6: "::/0",
						},
					},
				},
			},
		},
		{
			name: "no ip range but prefix list",
			fields: fields{
				svc: &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"service.beta.kubernetes.io/aws-load-balancer-security-group-prefix-lists": "pl-xxxxx",
						},
					},
					Spec: corev1.ServiceSpec{
						Type: corev1.ServiceTypeNodePort,
						Ports: []corev1.ServicePort{
							{
								Name:     "http",
								Port:     80,
								NodePort: 18080,
							},
						},
						LoadBalancerSourceRanges: []string{},
					},
				},
				ipAddressType: elbv2model.IPAddressTypeDualStack,
			},
			wantErr: false,
			want: []ec2model.IPPermission{
				{
					IPProtocol: "",
					FromPort:   aws.Int32(80),
					ToPort:     aws.Int32(80),
					PrefixLists: []ec2model.PrefixList{
						{
							ListID: "pl-xxxxx",
						},
					},
				},
			},
		},
		{
			name: "no ip range but multiple prefix lists",
			fields: fields{
				svc: &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"service.beta.kubernetes.io/aws-load-balancer-security-group-prefix-lists": "pl-xxxxx, pl-yyyyyy",
						},
					},
					Spec: corev1.ServiceSpec{
						Type: corev1.ServiceTypeNodePort,
						Ports: []corev1.ServicePort{
							{
								Name:     "http",
								Port:     80,
								NodePort: 18080,
							},
						},
						LoadBalancerSourceRanges: []string{},
					},
				},
				ipAddressType: elbv2model.IPAddressTypeDualStack,
			},
			wantErr: false,
			want: []ec2model.IPPermission{
				{
					IPProtocol: "",
					FromPort:   aws.Int32(80),
					ToPort:     aws.Int32(80),
					PrefixLists: []ec2model.PrefixList{
						{
							ListID: "pl-xxxxx",
						},
					},
				},
				{
					IPProtocol: "",
					FromPort:   aws.Int32(80),
					ToPort:     aws.Int32(80),
					PrefixLists: []ec2model.PrefixList{
						{
							ListID: "pl-yyyyyy",
						},
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t1 *testing.T) {
			annotationParser := annotations.NewSuffixAnnotationParser("service.beta.kubernetes.io")
			task := &defaultModelBuildTask{
				annotationParser: annotationParser,
				service:          tt.fields.svc,
			}
			got, err := task.buildManagedSecurityGroupIngressPermissions(context.Background(), tt.fields.ipAddressType)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, got, tt.want)
			}
		})
	}
}

func Test_defaultModelBuildTask_buildManagedSecurityGroupTags(t *testing.T) {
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
			got, err := task.buildManagedSecurityGroupTags(context.Background())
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

func Test_defaultModelBuildTask_buildManagedSecurityGroupIngressPermissions_prefixListNames(t *testing.T) {
	type describeManagedPrefixListsAsListCall struct {
		names []string
		resp  []ec2types.ManagedPrefixList
		err   error
	}
	tests := []struct {
		name            string
		svc             *corev1.Service
		describePLCalls []describeManagedPrefixListsAsListCall
		want            []ec2model.IPPermission
		wantErr         bool
	}{
		{
			name: "prefix list name",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-security-group-prefix-lists": "prefix list one",
					},
				},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{
							Protocol: corev1.ProtocolTCP,
							Port:     80,
						},
					},
				},
			},
			describePLCalls: []describeManagedPrefixListsAsListCall{
				{
					names: []string{"prefix list one"},
					resp: []ec2types.ManagedPrefixList{
						{
							PrefixListId:   aws.String("pl-0912f63b"),
							PrefixListName: aws.String("prefix list one"),
						},
					},
				},
			},
			want: []ec2model.IPPermission{
				{
					IPProtocol: "tcp",
					FromPort:   aws.Int32(80),
					ToPort:     aws.Int32(80),
					PrefixLists: []ec2model.PrefixList{
						{
							ListID: "pl-0912f63b",
						},
					},
				},
			},
		},
		{
			name: "mixed prefix list name and id",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-security-group-prefix-lists": "pl-xxxxx, prefix list one",
					},
				},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{
							Protocol: corev1.ProtocolTCP,
							Port:     80,
						},
					},
				},
			},
			describePLCalls: []describeManagedPrefixListsAsListCall{
				{
					names: []string{"prefix list one"},
					resp: []ec2types.ManagedPrefixList{
						{
							PrefixListId:   aws.String("pl-0912f63b"),
							PrefixListName: aws.String("prefix list one"),
						},
					},
				},
			},
			want: []ec2model.IPPermission{
				{
					IPProtocol: "tcp",
					FromPort:   aws.Int32(80),
					ToPort:     aws.Int32(80),
					PrefixLists: []ec2model.PrefixList{
						{
							ListID: "pl-xxxxx",
						},
					},
				},
				{
					IPProtocol: "tcp",
					FromPort:   aws.Int32(80),
					ToPort:     aws.Int32(80),
					PrefixLists: []ec2model.PrefixList{
						{
							ListID: "pl-0912f63b",
						},
					},
				},
			},
		},
		{
			name: "unknown prefix list name",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"service.beta.kubernetes.io/aws-load-balancer-security-group-prefix-lists": "prefix list one",
					},
				},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{
							Protocol: corev1.ProtocolTCP,
							Port:     80,
						},
					},
				},
			},
			describePLCalls: []describeManagedPrefixListsAsListCall{
				{
					names: []string{"prefix list one"},
					resp:  []ec2types.ManagedPrefixList{},
				},
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			ec2Client := services.NewMockEC2(ctrl)
			for _, call := range tt.describePLCalls {
				ec2Client.EXPECT().DescribeManagedPrefixListsAsList(context.Background(), &ec2sdk.DescribeManagedPrefixListsInput{
					Filters: []ec2types.Filter{
						{
							Name:   aws.String("prefix-list-name"),
							Values: call.names,
						},
					},
				}).Return(call.resp, call.err)
			}

			annotationParser := annotations.NewSuffixAnnotationParser("service.beta.kubernetes.io")
			task := &defaultModelBuildTask{
				annotationParser: annotationParser,
				service:          tt.svc,
				ec2Client:        ec2Client,
			}
			got, err := task.buildManagedSecurityGroupIngressPermissions(context.Background(), elbv2model.IPAddressTypeIPV4)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.want, got)
			}
		})
	}
}
