package ingress

import (
	"context"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	ec2sdk "github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/golang/mock/gomock"

	"github.com/stretchr/testify/assert"
	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	elbv2api "sigs.k8s.io/aws-load-balancer-controller/v3/apis/elbv2/v1beta1"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/annotations"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/aws/services"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/config"
	acmModel "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/acm"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/core"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/elbv2"
	elbv2model "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/elbv2"
)

func Test_computeIngressListenPortConfigByPort_MutualAuthentication(t *testing.T) {
	type fields struct {
		ingGroup Group
	}
	type WantStruct struct {
		port       int32
		mutualAuth *elbv2.MutualAuthenticationAttributes
	}

	tests := []struct {
		name   string
		fields fields

		wantErr        error
		mutualAuthMode string
		want           []WantStruct
	}{
		{
			name: "Listener Config when MutualAuthentication annotation is specified",
			fields: fields{
				ingGroup: Group{
					ID: GroupID{Name: "explicit-group"},
					Members: []ClassifiedIngress{
						{
							Ing: &networking.Ingress{
								ObjectMeta: metav1.ObjectMeta{
									Namespace: "awesome-ns",
									Name:      "ing-1",
									Annotations: map[string]string{
										"alb.ingress.kubernetes.io/listen-ports":          `[{"HTTPS": 443}, {"HTTPS": 80}]`,
										"alb.ingress.kubernetes.io/mutual-authentication": `[{"port":443,"mode":"off"}, {"port":80,"mode":"passthrough"}]`,
										"alb.ingress.kubernetes.io/certificate-arn":       "arn:aws:iam::123456789:server-certificate/new-clb-cert",
									},
								},
							},
						},
					},
				},
			},
			want: []WantStruct{{port: 443, mutualAuth: &(elbv2.MutualAuthenticationAttributes{Mode: "off", TrustStoreArn: nil, IgnoreClientCertificateExpiry: nil})}, {port: 80, mutualAuth: &(elbv2.MutualAuthenticationAttributes{Mode: "passthrough", TrustStoreArn: nil, IgnoreClientCertificateExpiry: nil})}},
		},
		{
			name: "Listener Config when MutualAuthentication annotation is not specified",
			fields: fields{
				ingGroup: Group{
					ID: GroupID{Name: "explicit-group"},
					Members: []ClassifiedIngress{
						{
							Ing: &networking.Ingress{
								ObjectMeta: metav1.ObjectMeta{
									Namespace: "awesome-ns",
									Name:      "ing-1",
									Annotations: map[string]string{
										"alb.ingress.kubernetes.io/listen-ports":    `[{"HTTPS": 443}, {"HTTPS": 80}]`,
										"alb.ingress.kubernetes.io/certificate-arn": "arn:aws:iam::123456789:server-certificate/new-clb-cert",
									},
								},
							},
						},
					},
				},
			},
			want: []WantStruct{{port: 443, mutualAuth: nil}, {port: 80, mutualAuth: nil}},
		},
		{
			name: "Listener Config when MutualAuthentication annotation is specified with advertise trust store CA not set",
			fields: fields{
				ingGroup: Group{
					ID: GroupID{Name: "explicit-group"},
					Members: []ClassifiedIngress{
						{
							Ing: &networking.Ingress{
								ObjectMeta: metav1.ObjectMeta{
									Namespace: "awesome-ns",
									Name:      "ing-1",
									Annotations: map[string]string{
										"alb.ingress.kubernetes.io/listen-ports":          `[{"HTTPS": 443}, {"HTTPS": 80}]`,
										"alb.ingress.kubernetes.io/mutual-authentication": `[{"port":443,"mode":"off"}, {"port":80,"mode":"passthrough"}]`,
										"alb.ingress.kubernetes.io/certificate-arn":       "arn:aws:iam::123456789:server-certificate/new-clb-cert",
									},
								},
							},
						},
					},
				},
			},
			want: []WantStruct{{port: 443, mutualAuth: &(elbv2.MutualAuthenticationAttributes{Mode: "off", TrustStoreArn: nil, IgnoreClientCertificateExpiry: nil})}, {port: 80, mutualAuth: &(elbv2.MutualAuthenticationAttributes{Mode: "passthrough", TrustStoreArn: nil, IgnoreClientCertificateExpiry: nil})}},
		},
		{
			name: "Listener Config when MutualAuthentication annotation is specified with advertise trust store CA set",
			fields: fields{
				ingGroup: Group{
					ID: GroupID{Name: "explicit-group"},
					Members: []ClassifiedIngress{
						{
							Ing: &networking.Ingress{
								ObjectMeta: metav1.ObjectMeta{
									Namespace: "awesome-ns",
									Name:      "ing-1",
									Annotations: map[string]string{
										"alb.ingress.kubernetes.io/listen-ports":          `[{"HTTPS": 443}, {"HTTPS": 80}]`,
										"alb.ingress.kubernetes.io/mutual-authentication": `[{"port":443,"mode":"off"}, {"port":80,"mode":"verify", "advertiseTrustStoreCaNames": "on", "trustStore": "arn:aws:elasticloadbalancing:trustStoreArn"}]`,
										"alb.ingress.kubernetes.io/certificate-arn":       "arn:aws:iam::123456789:server-certificate/new-clb-cert",
									},
								},
							},
						},
					},
				},
			},
			want: []WantStruct{{port: 443, mutualAuth: &(elbv2.MutualAuthenticationAttributes{Mode: "off", TrustStoreArn: nil, IgnoreClientCertificateExpiry: nil})}, {port: 80, mutualAuth: &(elbv2.MutualAuthenticationAttributes{Mode: "verify", TrustStoreArn: awssdk.String("arn:aws:elasticloadbalancing:trustStoreArn"), AdvertiseTrustStoreCaNames: awssdk.String("on"), IgnoreClientCertificateExpiry: nil})}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			task := &defaultModelBuildTask{
				ingGroup:         tt.fields.ingGroup,
				annotationParser: annotations.NewSuffixAnnotationParser("alb.ingress.kubernetes.io"),
			}
			got, err := task.computeIngressListenPortConfigByPort(context.Background(), &tt.fields.ingGroup.Members[0], &acmModel.Certificate{})
			if err != nil {
				assert.EqualError(t, err, tt.wantErr.Error())
			} else {
				for i := 0; i < len(tt.want); i++ {
					port := tt.want[i].port
					mutualAuth := tt.want[i].mutualAuth
					if mutualAuth != nil {
						assert.Equal(t, mutualAuth.Mode, got[port].mutualAuthentication.Mode)

						if mutualAuth.AdvertiseTrustStoreCaNames != nil {
							assert.Equal(t, *mutualAuth.AdvertiseTrustStoreCaNames, *got[port].mutualAuthentication.AdvertiseTrustStoreCaNames)
						}

					} else {
						assert.Equal(t, mutualAuth, got[port].mutualAuthentication)
					}

				}
			}
		})
	}
}

func Test_computeIngressListenPortConfigByPort_Certificates(t *testing.T) {
	type fields struct {
		ingGroup Group
	}
	type WantStruct struct {
		port         int32
		certificates []core.StringToken
	}

	tests := []struct {
		name      string
		fields    fields
		modelCert *acmModel.Certificate // cert as the model_build_certificates would have generated it based on annotations

		wantErr        bool
		mutualAuthMode string
		want           []WantStruct
	}{
		{
			name: "Listener Config for non-tls ingress",
			fields: fields{
				ingGroup: Group{
					ID: GroupID{Name: "explicit-group"},
					Members: []ClassifiedIngress{
						{
							Ing: &networking.Ingress{
								ObjectMeta: metav1.ObjectMeta{
									Namespace: "awesome-ns",
									Name:      "ing-1",
									Annotations: map[string]string{
										"alb.ingress.kubernetes.io/listen-ports": `[{"HTTP": 80}]`,
									},
								},
							},
						},
					},
				},
			},
			modelCert: nil,
			want:      []WantStruct{{port: 80, certificates: nil}},
		},
		{
			name: "Listener Config for tls ingress with certificate-arn annotation",
			fields: fields{
				ingGroup: Group{
					ID: GroupID{Name: "explicit-group"},
					Members: []ClassifiedIngress{
						{
							Ing: &networking.Ingress{
								ObjectMeta: metav1.ObjectMeta{
									Namespace: "awesome-ns",
									Name:      "ing-2",
									Annotations: map[string]string{
										"alb.ingress.kubernetes.io/certificate-arn": `arn:aws:iam::123456789:server-certificate/new-clb-cert`,
									},
								},
							},
						},
					},
				},
			},
			modelCert: nil,
			want:      []WantStruct{{port: 80, certificates: nil}, {port: 443, certificates: []core.StringToken{acmModel.NewExistingCertificate("arn:aws:iam::123456789:server-certificate/new-clb-cert").CertificateARN()}}},
		},
		{
			name: "Listener Config for tls ingress with certificate-arn annotation and cert in model",
			fields: fields{
				ingGroup: Group{
					ID: GroupID{Name: "explicit-group"},
					Members: []ClassifiedIngress{
						{
							Ing: &networking.Ingress{
								ObjectMeta: metav1.ObjectMeta{
									Namespace: "awesome-ns",
									Name:      "ing-2",
									Annotations: map[string]string{
										"alb.ingress.kubernetes.io/certificate-arn": `arn:aws:iam::123456789:server-certificate/new-clb-cert`,
										"alb.ingress.kubernetes.io/create-acm-cert": `true`,
									},
								},
							},
						},
					},
				},
			},
			modelCert: &acmModel.Certificate{Status: &acmModel.CertificateStatus{CertificateARN: "arn:aws:iam::123456789:server-certificate/some-other-cert"}},
			want:      []WantStruct{{port: 80, certificates: nil}, {port: 443, certificates: []core.StringToken{acmModel.NewExistingCertificate("arn:aws:iam::123456789:server-certificate/new-clb-cert").CertificateARN()}}},
		},
		{
			name: "Listener Config for tls ingress with cert in model",
			fields: fields{
				ingGroup: Group{
					ID: GroupID{Name: "explicit-group"},
					Members: []ClassifiedIngress{
						{
							Ing: &networking.Ingress{
								ObjectMeta: metav1.ObjectMeta{
									Namespace: "awesome-ns",
									Name:      "ing-2",
									Annotations: map[string]string{
										"alb.ingress.kubernetes.io/create-acm-cert": `true`,
									},
								},
							},
						},
					},
				},
			},
			modelCert: &acmModel.Certificate{Status: &acmModel.CertificateStatus{CertificateARN: "arn:aws:iam::123456789:server-certificate/some-other-cert"}},
			want:      []WantStruct{{port: 80, certificates: nil}, {port: 443, certificates: []core.StringToken{acmModel.NewExistingCertificate("arn:aws:iam::123456789:server-certificate/some-other-cert").CertificateARN()}}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			task := &defaultModelBuildTask{
				ingGroup:         tt.fields.ingGroup,
				annotationParser: annotations.NewSuffixAnnotationParser("alb.ingress.kubernetes.io"),
			}
			got, err := task.computeIngressListenPortConfigByPort(context.Background(), &tt.fields.ingGroup.Members[0], tt.modelCert)
			if tt.wantErr {
				assert.Error(t, err)
				// assert.EqualError(t, err, tt.wantErr.Error())
			} else {
				for i := 0; i < len(tt.want); i++ {
					port := tt.want[i].port
					certificates := tt.want[i].certificates
					if certificates != nil {

						var certARNs []string
						for _, cert := range certificates {
							arn, err := cert.Resolve(t.Context())
							assert.NoError(t, err) // we assume all certs are pre-known or in case of model certs, get an empty string
							certARNs = append(certARNs, arn)
						}
						var gotCertARNs []string
						for _, cert := range got[port].tlsCerts {
							arn, err := cert.Resolve(t.Context())
							assert.NoError(t, err) // we assume all certs are pre-known or in case of model certs, get an empty string
							gotCertARNs = append(gotCertARNs, arn)
						}

						assert.Equal(t, certARNs, gotCertARNs)

					} else {
						assert.Equal(t, certificates, got[port].tlsCerts) // this will do a memory pointer comparison, not very useful
					}

				}
			}
		})
	}
}

func Test_buildListenerAttributes(t *testing.T) {
	type fields struct {
		ingGroup Group
	}

	tests := []struct {
		name   string
		fields fields

		wantErr   bool
		wantValue []elbv2model.ListenerAttribute
	}{
		{
			name: "Listener attribute annotation value is not stringMap",
			fields: fields{
				ingGroup: Group{
					ID: GroupID{Name: "explicit-group"},
					Members: []ClassifiedIngress{
						{
							Ing: &networking.Ingress{
								ObjectMeta: metav1.ObjectMeta{
									Namespace: "awesome-ns",
									Name:      "ing-1",
									Annotations: map[string]string{
										"alb.ingress.kubernetes.io/listen-ports":                `[{"HTTP": 80}]`,
										"alb.ingress.kubernetes.io/listener-attributes.HTTP-80": "attrKey",
									},
								},
							},
						},
					},
				},
			},
			wantErr: true,
		},
		{
			name: "Listener attribute annotation is not specified",
			fields: fields{
				ingGroup: Group{
					ID: GroupID{Name: "explicit-group"},
					Members: []ClassifiedIngress{
						{
							Ing: &networking.Ingress{
								ObjectMeta: metav1.ObjectMeta{
									Namespace: "awesome-ns",
									Name:      "ing-2",
									Annotations: map[string]string{
										"alb.ingress.kubernetes.io/listen-ports": `[{"HTTP": 80}]`,
									},
								},
							},
						},
					},
				},
			},
			wantErr:   false,
			wantValue: []elbv2model.ListenerAttribute{},
		},
		{
			name: "Listener attribute annotation is specified",
			fields: fields{
				ingGroup: Group{
					ID: GroupID{Name: "explicit-group"},
					Members: []ClassifiedIngress{
						{
							Ing: &networking.Ingress{
								ObjectMeta: metav1.ObjectMeta{
									Namespace: "awesome-ns",
									Name:      "ing-3",
									Annotations: map[string]string{
										"alb.ingress.kubernetes.io/listen-ports":                `[{"HTTP": 80}]`,
										"alb.ingress.kubernetes.io/listener-attributes.HTTP-80": "routing.http.response.server.enabled=false",
									},
								},
							},
						},
					},
				},
			},
			wantErr: false,
			wantValue: []elbv2model.ListenerAttribute{
				{
					Key:   "routing.http.response.server.enabled",
					Value: "false",
				},
			},
		},
		{
			name: "Listener attribute conflict",
			fields: fields{
				ingGroup: Group{
					ID: GroupID{Name: "explicit-group"},
					Members: []ClassifiedIngress{
						{
							Ing: &networking.Ingress{
								ObjectMeta: metav1.ObjectMeta{
									Namespace: "awesome-ns",
									Name:      "ing-4",
									Annotations: map[string]string{
										"alb.ingress.kubernetes.io/listen-ports":                `[{"HTTP": 80}]`,
										"alb.ingress.kubernetes.io/listener-attributes.HTTP-80": "routing.http.response.server.enabled=false",
									},
								},
							},
						},
						{
							Ing: &networking.Ingress{
								ObjectMeta: metav1.ObjectMeta{
									Namespace: "awesome-ns",
									Name:      "ing-5",
									Annotations: map[string]string{
										"alb.ingress.kubernetes.io/listen-ports":                `[{"HTTP": 80}]`,
										"alb.ingress.kubernetes.io/listener-attributes.HTTP-80": "routing.http.response.server.enabled=true",
									},
								},
							},
						},
					},
				},
			},
			wantErr: true,
		},
		{
			name: "merge Listener attributes",
			fields: fields{
				ingGroup: Group{
					ID: GroupID{Name: "explicit-group"},
					Members: []ClassifiedIngress{
						{
							Ing: &networking.Ingress{
								ObjectMeta: metav1.ObjectMeta{
									Namespace: "awesome-ns",
									Name:      "ing-4",
									Annotations: map[string]string{
										"alb.ingress.kubernetes.io/listen-ports":                `[{"HTTP": 80}]`,
										"alb.ingress.kubernetes.io/listener-attributes.HTTP-80": "attrKey1=attrValue1",
									},
								},
							},
						},
						{
							Ing: &networking.Ingress{
								ObjectMeta: metav1.ObjectMeta{
									Namespace: "awesome-ns",
									Name:      "ing-5",
									Annotations: map[string]string{
										"alb.ingress.kubernetes.io/listen-ports":                `[{"HTTP": 80}]`,
										"alb.ingress.kubernetes.io/listener-attributes.HTTP-80": "attrKey2=attrValue2",
									},
								},
							},
						},
					},
				},
			},
			wantErr: false,
			wantValue: []elbv2model.ListenerAttribute{
				{
					Key:   "attrKey1",
					Value: "attrValue1",
				},
				{
					Key:   "attrKey2",
					Value: "attrValue2",
				},
			},
		},
		{
			name: "Ignore conflicting value when the key is specified by ingress class param",
			fields: fields{
				ingGroup: Group{
					ID: GroupID{Name: "explicit-group"},
					Members: []ClassifiedIngress{
						{
							Ing: &networking.Ingress{
								ObjectMeta: metav1.ObjectMeta{
									Namespace: "awesome-ns",
									Name:      "ing-6",
									Annotations: map[string]string{
										"alb.ingress.kubernetes.io/listen-ports":                `[{"HTTP": 80}]`,
										"alb.ingress.kubernetes.io/listener-attributes.HTTP-80": "attrKey1=attrValue1",
									},
								},
							},
							IngClassConfig: ClassConfiguration{
								IngClassParams: &elbv2api.IngressClassParams{
									ObjectMeta: metav1.ObjectMeta{
										Name: "awesome-class",
									},
									Spec: elbv2api.IngressClassParamsSpec{
										Listeners: []elbv2api.Listener{
											{
												Protocol: "HTTP",
												Port:     80,
												ListenerAttributes: []elbv2api.Attribute{
													{
														Key:   "attrKey1",
														Value: "attrValue1",
													},
												},
											},
										},
									},
								},
							},
						},
						{
							Ing: &networking.Ingress{
								ObjectMeta: metav1.ObjectMeta{
									Namespace: "awesome-ns",
									Name:      "ing-7",
									Annotations: map[string]string{
										"alb.ingress.kubernetes.io/listen-ports":                `[{"HTTP": 80}]`,
										"alb.ingress.kubernetes.io/listener-attributes.HTTP-80": "attrKey1=attrValue2",
									},
								},
							},
							IngClassConfig: ClassConfiguration{
								IngClassParams: &elbv2api.IngressClassParams{
									ObjectMeta: metav1.ObjectMeta{
										Name: "awesome-class",
									},
									Spec: elbv2api.IngressClassParamsSpec{
										Listeners: []elbv2api.Listener{
											{
												Protocol: "HTTP",
												Port:     80,
												ListenerAttributes: []elbv2api.Attribute{
													{
														Key:   "attrKey1",
														Value: "attrValue1",
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			wantErr: false,
			wantValue: []elbv2model.ListenerAttribute{
				{
					Key:   "attrKey1",
					Value: "attrValue1",
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			task := &defaultModelBuildTask{
				ingGroup:         tt.fields.ingGroup,
				annotationParser: annotations.NewSuffixAnnotationParser("alb.ingress.kubernetes.io"),
			}

			listenerAttributes, err := task.buildListenerAttributes(tt.fields.ingGroup.Members, 80, "HTTP")
			t.Log(listenerAttributes)

			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.ElementsMatch(t, tt.wantValue, listenerAttributes)
			}
		})
	}
}

func Test_defaultModelBuildTask_buildListenerTags(t *testing.T) {
	type fields struct {
		ingList     []ClassifiedIngress
		defaultTags map[string]string
	}
	tests := []struct {
		name    string
		fields  fields
		want    map[string]string
		wantErr error
	}{
		{
			name: "empty default tags, no tags annotation",
			fields: fields{
				ingList: []ClassifiedIngress{
					{
						Ing: &networking.Ingress{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{},
							},
						},
					},
				},
				defaultTags: nil,
			},
			want: map[string]string{},
		},
		{
			name: "empty default tags, non-empty tags annotation",
			fields: fields{
				ingList: []ClassifiedIngress{
					{
						Ing: &networking.Ingress{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									"alb.ingress.kubernetes.io/tags": "k1=v1,k2=v2",
								},
							},
						},
					},
				},
				defaultTags: nil,
			},
			want: map[string]string{
				"k1": "v1",
				"k2": "v2",
			},
		},
		{
			name: "non-empty default tags, empty tags annotation",
			fields: fields{
				ingList: []ClassifiedIngress{
					{
						Ing: &networking.Ingress{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{},
							},
						},
					},
				},
				defaultTags: map[string]string{
					"k3": "v3",
					"k4": "v4",
				},
			},
			want: map[string]string{
				"k3": "v3",
				"k4": "v4",
			},
		},
		{
			name: "non-empty default tags, non-empty tags annotation",
			fields: fields{
				ingList: []ClassifiedIngress{
					{
						Ing: &networking.Ingress{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									"alb.ingress.kubernetes.io/tags": "k1=v1,k2=v2,k3=v3a",
								},
							},
						},
					},
				},
				defaultTags: map[string]string{
					"k3": "v3",
					"k4": "v4",
				},
			},
			want: map[string]string{
				"k1": "v1",
				"k2": "v2",
				"k3": "v3",
				"k4": "v4",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			task := &defaultModelBuildTask{
				defaultTags:      tt.fields.defaultTags,
				annotationParser: annotations.NewSuffixAnnotationParser("alb.ingress.kubernetes.io"),
				featureGates:     config.NewFeatureGates(),
			}
			got, err := task.buildListenerTags(context.Background(), tt.fields.ingList)
			if tt.wantErr != nil {
				assert.EqualError(t, err, tt.wantErr.Error())
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func Test_defaultModelBuildTask_buildListenerTags_FeatureGate(t *testing.T) {
	type fields struct {
		ingList             []ClassifiedIngress
		defaultTags         map[string]string
		enabledFeatureGates func() config.FeatureGates
	}
	tests := []struct {
		name    string
		fields  fields
		want    map[string]string
		wantErr error
	}{
		{
			name: "default tags take priority when feature gate disabled",
			fields: fields{
				ingList: []ClassifiedIngress{
					{
						Ing: &networking.Ingress{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									"alb.ingress.kubernetes.io/tags": "k1=v1,k2=v2,k3=v3",
								},
							},
						},
					},
				},
				defaultTags: map[string]string{
					"k1": "v10",
					"k2": "v20",
				},
				enabledFeatureGates: func() config.FeatureGates {
					featureGates := config.NewFeatureGates()
					featureGates.Disable(config.EnableDefaultTagsLowPriority)
					return featureGates
				},
			},
			want: map[string]string{
				"k1": "v10",
				"k2": "v20",
				"k3": "v3",
			},
		},
		{
			name: "annotation tags take priority when feature gate enabled",
			fields: fields{
				ingList: []ClassifiedIngress{
					{
						Ing: &networking.Ingress{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									"alb.ingress.kubernetes.io/tags": "k1=v1,k2=v2,k3=v3",
								},
							},
						},
					},
				},
				defaultTags: map[string]string{
					"k1": "v10",
					"k2": "v20",
				},
				enabledFeatureGates: func() config.FeatureGates {
					featureGates := config.NewFeatureGates()
					featureGates.Enable(config.EnableDefaultTagsLowPriority)
					return featureGates
				},
			},
			want: map[string]string{
				"k1": "v1",
				"k2": "v2",
				"k3": "v3",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			task := &defaultModelBuildTask{
				defaultTags:      tt.fields.defaultTags,
				annotationParser: annotations.NewSuffixAnnotationParser("alb.ingress.kubernetes.io"),
				featureGates:     tt.fields.enabledFeatureGates(),
			}
			got, err := task.buildListenerTags(context.Background(), tt.fields.ingList)
			if tt.wantErr != nil {
				assert.EqualError(t, err, tt.wantErr.Error())
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.want, got)
			}
			for key, value := range tt.want {
				assert.Contains(t, got, key)
				assert.Equal(t, value, got[key])
			}
		})
	}
}

func Test_defaultModelBuildTask_computeIngressExplicitInboundCIDRs(t *testing.T) {
	type wantStruct struct {
		ipv4CIDRs []string
		ipv6CIDRs []string
	}
	tests := []struct {
		name    string
		ing     *ClassifiedIngress
		want    wantStruct
		wantErr bool
	}{
		{
			name: "valid non-canonical IPv4 CIDR specified in IngressClassParams InboundCIDRs",
			ing: &ClassifiedIngress{
				IngClassConfig: ClassConfiguration{
					IngClassParams: &elbv2api.IngressClassParams{
						Spec: elbv2api.IngressClassParamsSpec{InboundCIDRs: []string{"100.68.0.18/18"}},
					},
				},
			},
			want: wantStruct{
				ipv4CIDRs: []string{"100.68.0.0/18"},
			},
		},
		{
			name: "valid non-canonical IPv6 CIDR specified in IngressClassParams InboundCIDRs",
			ing: &ClassifiedIngress{
				IngClassConfig: ClassConfiguration{
					IngClassParams: &elbv2api.IngressClassParams{
						Spec: elbv2api.IngressClassParamsSpec{InboundCIDRs: []string{"fe80:0000:0000:0000::/64"}},
					},
				},
			},
			want: wantStruct{
				ipv6CIDRs: []string{"fe80::/64"},
			},
		},
		{
			name: "valid non-canonical IPv4 and IPv6 CIDRs specified in IngressClassParams InboundCIDRs",
			ing: &ClassifiedIngress{
				IngClassConfig: ClassConfiguration{
					IngClassParams: &elbv2api.IngressClassParams{
						Spec: elbv2api.IngressClassParamsSpec{InboundCIDRs: []string{"100.68.0.18/18", "fe80:0000:0000:0000::/64"}},
					},
				},
			},
			want: wantStruct{
				ipv4CIDRs: []string{"100.68.0.0/18"},
				ipv6CIDRs: []string{"fe80::/64"},
			},
		},
		{
			name: "valid non-canonical IPv4 CIDR specified in annotation alb.ingress.kubernetes.io/inbound-cidrs",
			ing: &ClassifiedIngress{
				Ing: &networking.Ingress{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"alb.ingress.kubernetes.io/inbound-cidrs": "100.68.0.18/18",
						},
					},
				},
			},
			want: wantStruct{
				ipv4CIDRs: []string{"100.68.0.0/18"},
			},
		},
		{
			name: "valid non-canonical IPv6 CIDR specified in annotation alb.ingress.kubernetes.io/inbound-cidrs",
			ing: &ClassifiedIngress{
				Ing: &networking.Ingress{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"alb.ingress.kubernetes.io/inbound-cidrs": "fe80:0000:0000:0000::/64",
						},
					},
				},
			},
			want: wantStruct{
				ipv6CIDRs: []string{"fe80::/64"},
			},
		},
		{
			name: "valid non-canonical IPv4 and non-canonical IPv6 CIDRs specified in annotation alb.ingress.kubernetes.io/inbound-cidrs",
			ing: &ClassifiedIngress{
				Ing: &networking.Ingress{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"alb.ingress.kubernetes.io/inbound-cidrs": "100.68.0.18/18,fe80:0000:0000:0000::/64",
						},
					},
				},
			},
			want: wantStruct{
				ipv4CIDRs: []string{"100.68.0.0/18"},
				ipv6CIDRs: []string{"fe80::/64"},
			},
		},
		{
			name: "invalid IPv4 CIDR specified in IngressClassParams InboundCIDRs",
			ing: &ClassifiedIngress{
				IngClassConfig: ClassConfiguration{
					IngClassParams: &elbv2api.IngressClassParams{
						Spec: elbv2api.IngressClassParamsSpec{InboundCIDRs: []string{"10.0.0.11111/18"}},
					},
				},
			},
			wantErr: true,
		},
		{
			name: "invalid IPv4 CIDR specified in annotation alb.ingress.kubernetes.io/inbound-cidrs",
			ing: &ClassifiedIngress{
				Ing: &networking.Ingress{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"alb.ingress.kubernetes.io/inbound-cidrs": "10.0.0.11111/18",
						},
					},
				},
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			task := &defaultModelBuildTask{
				annotationParser: annotations.NewSuffixAnnotationParser("alb.ingress.kubernetes.io"),
			}
			gotIpv4, gotIpv6, err := task.computeIngressExplicitInboundCIDRs(nil, tt.ing)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.Equal(t, tt.want.ipv4CIDRs, gotIpv4)
				assert.Equal(t, tt.want.ipv6CIDRs, gotIpv6)
			}
		})
	}
}

func Test_defaultModelBuildTask_computeIngressExplicitPrefixListIDs(t *testing.T) {
	type describeManagedPrefixListsAsListCall struct {
		names []string
		resp  []ec2types.ManagedPrefixList
		err   error
	}
	tests := []struct {
		name            string
		ing             ClassifiedIngress
		describePLCalls []describeManagedPrefixListsAsListCall
		want            []string
		wantErr         bool
	}{
		{
			name: "no prefix lists",
			ing: ClassifiedIngress{
				Ing: &networking.Ingress{},
			},
		},
		{
			name: "prefix list ids",
			ing: ClassifiedIngress{
				Ing: &networking.Ingress{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"alb.ingress.kubernetes.io/security-group-prefix-lists": "pl-00000000, pl-11111111",
						},
					},
				},
			},
			want: []string{"pl-00000000", "pl-11111111"},
		},
		{
			name: "mixed prefix list name and id",
			ing: ClassifiedIngress{
				Ing: &networking.Ingress{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"alb.ingress.kubernetes.io/security-group-prefix-lists": "pl-00000000, prefix list one",
						},
					},
				},
			},
			describePLCalls: []describeManagedPrefixListsAsListCall{
				{
					names: []string{"prefix list one"},
					resp: []ec2types.ManagedPrefixList{
						{
							PrefixListId:   awssdk.String("pl-0912f63b"),
							PrefixListName: awssdk.String("prefix list one"),
						},
					},
				},
			},
			want: []string{"pl-00000000", "pl-0912f63b"},
		},
		{
			name: "unknown prefix list name",
			ing: ClassifiedIngress{
				Ing: &networking.Ingress{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"alb.ingress.kubernetes.io/security-group-prefix-lists": "prefix list one",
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
		{
			name: "IngressClassParams prefixListsIDs override annotation",
			ing: ClassifiedIngress{
				IngClassConfig: ClassConfiguration{
					IngClassParams: &elbv2api.IngressClassParams{
						Spec: elbv2api.IngressClassParamsSpec{
							PrefixListsIDs: []string{"pl-11111111"},
						},
					},
				},
				Ing: &networking.Ingress{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"alb.ingress.kubernetes.io/security-group-prefix-lists": "prefix list one",
						},
					},
				},
			},
			want: []string{"pl-11111111"},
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
							Name:   awssdk.String("prefix-list-name"),
							Values: call.names,
						},
					},
				}).Return(call.resp, call.err)
			}

			task := &defaultModelBuildTask{
				annotationParser: annotations.NewSuffixAnnotationParser("alb.ingress.kubernetes.io"),
				ec2Client:        ec2Client,
			}
			got, err := task.computeIngressExplicitPrefixListIDs(context.Background(), &tt.ing)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.want, got)
			}
		})
	}
}
