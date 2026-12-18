package acm

import (
	"fmt"
	"slices"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/acm"
	acmtypes "github.com/aws/aws-sdk-go-v2/service/acm/types"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	route53types "github.com/aws/aws-sdk-go-v2/service/route53/types"
	"github.com/go-logr/logr"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/util/cache"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/aws/services"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/deploy/tracking"
	acmModel "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/acm"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/core"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func Test_Synthesizer(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	logger := logr.New(&log.NullLogSink{})

	staleCertCreatedAt := time.Now().Add(-reissueWaitTime)

	tests := []struct {
		name                     string
		defaultCaArn             string
		setup                    func(core.Stack, *services.MockACM, *services.MockRoute53, *tracking.MockProvider)
		checkStack               func(s core.Stack)
		wantErr                  error
		wantToDeleteCertificates []CertificateWithTags
	}{
		{
			name: "happy path with simple amazon issued certificate",
			setup: func(s core.Stack, mockACM *services.MockACM, mockRoute53 *services.MockRoute53, mockTracking *tracking.MockProvider) {
				acmModel.NewCertificate(s, "amazon_issued/example.com", acmModel.CertificateSpec{
					Type:                    acmtypes.CertificateTypeAmazonIssued,
					DomainName:              "example.com",
					SubjectAlternativeNames: []string{"example.com"},
					ValidationMethod:        acmtypes.ValidationMethodDns,
					Tags:                    map[string]string{},
				})

				mockTracking.EXPECT().StackTags(gomock.Any()).Return(map[string]string{"foo": "bar"})

				mockTracking.EXPECT().StackTagsLegacy(gomock.Any()).Return(map[string]string(nil))

				mockACM.EXPECT().ListCertificatesAsList(gomock.Any(), gomock.Eq(&acm.ListCertificatesInput{Includes: &acmtypes.Filters{KeyTypes: acmtypes.KeyAlgorithm("").Values()}})).
					Return([]acmtypes.CertificateSummary{}, nil)

				mockTracking.EXPECT().ResourceIDTagKey().Return("foo")

				mockTracking.EXPECT().ResourceTags(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(map[string]string{"foo": "bar"})

				mockACM.EXPECT().RequestCertificateWithContext(gomock.Any(), gomock.Eq(&acm.RequestCertificateInput{
					DomainName:              awssdk.String("example.com"),
					ValidationMethod:        acmtypes.ValidationMethodDns,
					SubjectAlternativeNames: []string{"example.com"},
					Tags:                    []acmtypes.Tag{{Key: awssdk.String("foo"), Value: awssdk.String("bar")}},
				})).Return(&acm.RequestCertificateOutput{CertificateArn: awssdk.String("arn-1")}, nil)

				mockACM.EXPECT().DescribeCertificateWithContext(gomock.Any(), gomock.Eq(&acm.DescribeCertificateInput{
					CertificateArn: awssdk.String("arn-1"),
				})).Return(&acm.DescribeCertificateOutput{
					Certificate: &acmtypes.CertificateDetail{
						DomainValidationOptions: []acmtypes.DomainValidation{
							{
								ValidationMethod: acmtypes.ValidationMethodDns,
								DomainName:       awssdk.String("example.com"),
								ResourceRecord: &acmtypes.ResourceRecord{
									Name:  awssdk.String("cname-name"),
									Value: awssdk.String("cname-value"),
									Type:  acmtypes.RecordTypeCname,
								},
							},
						},
					},
				}, nil)

				mockRoute53.EXPECT().GetPublicHostedZoneID(gomock.Any(), gomock.Eq("example.com")).Return(awssdk.String("Z0382403B3S5MSK4SVXX"), nil)

				mockRoute53.EXPECT().ChangeRecordsWithContext(gomock.Any(), gomock.Eq(&route53.ChangeResourceRecordSetsInput{
					HostedZoneId: awssdk.String("Z0382403B3S5MSK4SVXX"),
					ChangeBatch: &route53types.ChangeBatch{
						Changes: []route53types.Change{
							{
								Action: "CREATE",
								ResourceRecordSet: &route53types.ResourceRecordSet{
									Name: awssdk.String("cname-name"),
									Type: route53types.RRType(acmtypes.RecordTypeCname),
									TTL:  awssdk.Int64(validationRecordTTL),
									ResourceRecords: []route53types.ResourceRecord{
										{Value: awssdk.String("cname-value")},
									},
								},
							},
						},
					},
				})).Return(nil, nil)

				mockACM.EXPECT().WaitForCertificateIssuedWithContext(gomock.Any(), gomock.Eq("arn-1"), gomock.AssignableToTypeOf(time.Second)).Return(nil)
			},
			checkStack: func(s core.Stack) {
				var resCerts []*acmModel.Certificate
				err := s.ListResources(&resCerts)
				assert.NoError(t, err)
				assert.Len(t, resCerts, 1)
				arn, err := resCerts[0].CertificateARN().Resolve(t.Context())
				assert.NoError(t, err)
				assert.Equal(t, arn, "arn-1")
			},
			wantErr:                  nil,
			wantToDeleteCertificates: []CertificateWithTags(nil),
		},
		{
			name: "happy path with existing certificate",
			setup: func(s core.Stack, mockACM *services.MockACM, mockRoute53 *services.MockRoute53, mockTracking *tracking.MockProvider) {
				acmModel.NewCertificate(s, "amazon_issued/example.com", acmModel.CertificateSpec{
					Type:                    acmtypes.CertificateTypeAmazonIssued,
					DomainName:              "example.com",
					SubjectAlternativeNames: []string{"example.com"},
					ValidationMethod:        acmtypes.ValidationMethodDns,
					Tags:                    map[string]string{},
				})

				mockTracking.EXPECT().StackTags(gomock.Any()).Return(map[string]string{"foo": "bar"})

				mockTracking.EXPECT().StackTagsLegacy(gomock.Any()).Return(map[string]string(nil))

				mockACM.EXPECT().ListCertificatesAsList(gomock.Any(), gomock.Eq(&acm.ListCertificatesInput{Includes: &acmtypes.Filters{KeyTypes: acmtypes.KeyAlgorithm("").Values()}})).
					Return([]acmtypes.CertificateSummary{{
						CertificateArn:                  awssdk.String("arn-1"),
						DomainName:                      awssdk.String("example.com"),
						SubjectAlternativeNameSummaries: []string{"example.com"},
						KeyAlgorithm:                    "RSA-2048", // ACM returns hyphens
						Type:                            acmtypes.CertificateTypeAmazonIssued,
						Status:                          acmtypes.CertificateStatusIssued,
					}}, nil)

				mockACM.EXPECT().ListTagsForCertificate(gomock.Any(), gomock.Eq(&acm.ListTagsForCertificateInput{
					CertificateArn: awssdk.String("arn-1"),
				})).
					Return(&acm.ListTagsForCertificateOutput{Tags: []acmtypes.Tag{
						{
							Key:   awssdk.String("foo"),
							Value: awssdk.String("amazon_issued/example.com"),
						},
					}}, nil)

				mockTracking.EXPECT().ResourceIDTagKey().Return("foo")
				// no further describe/wait calls needed as the required cert is already present
			},
			checkStack: func(s core.Stack) {
				var resCerts []*acmModel.Certificate
				err := s.ListResources(&resCerts)
				assert.NoError(t, err)
				assert.Len(t, resCerts, 1)
				arn, err := resCerts[0].CertificateARN().Resolve(t.Context())
				assert.NoError(t, err)
				assert.Equal(t, arn, "arn-1")
			},
			wantErr:                  nil,
			wantToDeleteCertificates: []CertificateWithTags(nil),
		},
		{
			name: "existing certificate but not enough SANs",
			setup: func(s core.Stack, mockACM *services.MockACM, mockRoute53 *services.MockRoute53, mockTracking *tracking.MockProvider) {
				// add something to the stack
				acmModel.NewCertificate(s, "amazon_issued/example.com", acmModel.CertificateSpec{
					Type:                    acmtypes.CertificateTypeAmazonIssued,
					DomainName:              "example.com",
					SubjectAlternativeNames: []string{"example.com", "otherexample.com"},
					ValidationMethod:        acmtypes.ValidationMethodDns,
					Tags:                    map[string]string{},
				})

				mockTracking.EXPECT().StackTags(gomock.Any()).Return(map[string]string{"foo": "bar"})

				mockTracking.EXPECT().StackTagsLegacy(gomock.Any()).Return(map[string]string(nil))

				mockACM.EXPECT().ListCertificatesAsList(gomock.Any(), gomock.Eq(&acm.ListCertificatesInput{Includes: &acmtypes.Filters{KeyTypes: acmtypes.KeyAlgorithm("").Values()}})).
					Return([]acmtypes.CertificateSummary{{
						CertificateArn:                  awssdk.String("arn-1"),
						DomainName:                      awssdk.String("example.com"),
						SubjectAlternativeNameSummaries: []string{"example.com"},
						KeyAlgorithm:                    "RSA-2048", // ACM returns hyphens
						Type:                            acmtypes.CertificateTypeAmazonIssued,
						Status:                          acmtypes.CertificateStatusIssued,
					}}, nil)

				mockACM.EXPECT().ListTagsForCertificate(gomock.Any(), gomock.Eq(&acm.ListTagsForCertificateInput{
					CertificateArn: awssdk.String("arn-1"),
				})).
					Return(&acm.ListTagsForCertificateOutput{Tags: []acmtypes.Tag{
						{
							Key:   awssdk.String("foo"),
							Value: awssdk.String("amazon_issued/example.com"),
						},
					}}, nil)

				mockTracking.EXPECT().ResourceIDTagKey().Return("foo")

				// calls for requesting a replacment cert
				mockTracking.EXPECT().ResourceTags(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(map[string]string{"foo": "bar"})

				mockACM.EXPECT().RequestCertificateWithContext(gomock.Any(), gomock.Eq(&acm.RequestCertificateInput{
					DomainName:              awssdk.String("example.com"),
					ValidationMethod:        acmtypes.ValidationMethodDns,
					SubjectAlternativeNames: []string{"example.com", "otherexample.com"},
					Tags:                    []acmtypes.Tag{{Key: awssdk.String("foo"), Value: awssdk.String("bar")}},
				})).Return(&acm.RequestCertificateOutput{CertificateArn: awssdk.String("arn-2")}, nil)

				mockACM.EXPECT().DescribeCertificateWithContext(gomock.Any(), gomock.Eq(&acm.DescribeCertificateInput{
					CertificateArn: awssdk.String("arn-2"),
				})).Return(&acm.DescribeCertificateOutput{
					Certificate: &acmtypes.CertificateDetail{
						DomainValidationOptions: []acmtypes.DomainValidation{
							{
								ValidationMethod: acmtypes.ValidationMethodDns,
								DomainName:       awssdk.String("example.com"),
								ResourceRecord: &acmtypes.ResourceRecord{
									Name:  awssdk.String("cname-name"),
									Value: awssdk.String("cname-value"),
									Type:  acmtypes.RecordTypeCname,
								},
							},
							{
								ValidationMethod: acmtypes.ValidationMethodDns,
								DomainName:       awssdk.String("otherexample.com"),
								ResourceRecord: &acmtypes.ResourceRecord{
									Name:  awssdk.String("cname-name"),
									Value: awssdk.String("cname-value"),
									Type:  acmtypes.RecordTypeCname,
								},
							},
						},
					},
				}, nil)

				mockRoute53.EXPECT().GetPublicHostedZoneID(gomock.Any(), gomock.Eq("example.com")).Return(awssdk.String("Z0382403B3S5MSK4SVXX"), nil)
				mockRoute53.EXPECT().GetPublicHostedZoneID(gomock.Any(), gomock.Eq("otherexample.com")).Return(awssdk.String("Z0922506B3S0MGK4SALX"), nil)
				mockRoute53.EXPECT().ChangeRecordsWithContext(gomock.Any(), gomock.Eq(&route53.ChangeResourceRecordSetsInput{
					HostedZoneId: awssdk.String("Z0382403B3S5MSK4SVXX"),
					ChangeBatch: &route53types.ChangeBatch{
						Changes: []route53types.Change{
							{
								Action: "CREATE",
								ResourceRecordSet: &route53types.ResourceRecordSet{
									Name: awssdk.String("cname-name"),
									Type: route53types.RRType(acmtypes.RecordTypeCname),
									TTL:  awssdk.Int64(validationRecordTTL),
									ResourceRecords: []route53types.ResourceRecord{
										{Value: awssdk.String("cname-value")},
									},
								},
							},
						},
					},
				})).Return(nil, nil)
				mockRoute53.EXPECT().ChangeRecordsWithContext(gomock.Any(), gomock.Eq(&route53.ChangeResourceRecordSetsInput{
					HostedZoneId: awssdk.String("Z0922506B3S0MGK4SALX"),
					ChangeBatch: &route53types.ChangeBatch{
						Changes: []route53types.Change{
							{
								Action: "CREATE",
								ResourceRecordSet: &route53types.ResourceRecordSet{
									Name: awssdk.String("cname-name"),
									Type: route53types.RRType(acmtypes.RecordTypeCname),
									TTL:  awssdk.Int64(validationRecordTTL),
									ResourceRecords: []route53types.ResourceRecord{
										{Value: awssdk.String("cname-value")},
									},
								},
							},
						},
					},
				})).Return(nil, nil)

				mockACM.EXPECT().WaitForCertificateIssuedWithContext(gomock.Any(), gomock.Eq("arn-2"), gomock.AssignableToTypeOf(time.Second)).Return(nil)
			},
			checkStack: func(s core.Stack) {
				var resCerts []*acmModel.Certificate
				err := s.ListResources(&resCerts)
				assert.NoError(t, err)
				assert.Len(t, resCerts, 1)
				arn, err := resCerts[0].CertificateARN().Resolve(t.Context())
				assert.NoError(t, err)
				assert.Equal(t, arn, "arn-2")
			},
			wantErr: nil,
			wantToDeleteCertificates: []CertificateWithTags{{
				Certificate: &acmtypes.CertificateSummary{
					CertificateArn:                  awssdk.String("arn-1"),
					DomainName:                      awssdk.String("example.com"),
					SubjectAlternativeNameSummaries: []string{"example.com"},
					KeyAlgorithm:                    "RSA-2048", // ACM returns hyphens
					Status:                          acmtypes.CertificateStatusIssued,
					Type:                            acmtypes.CertificateTypeAmazonIssued,
				},
				Tags: map[string]string{"foo": "amazon_issued/example.com"},
			}},
		},
		{
			name: "existing certificate but not issued within reissueWaitTime",
			setup: func(s core.Stack, mockACM *services.MockACM, mockRoute53 *services.MockRoute53, mockTracking *tracking.MockProvider) {
				// add something to the stack
				acmModel.NewCertificate(s, "amazon_issued/example.com", acmModel.CertificateSpec{
					Type:                    acmtypes.CertificateTypeAmazonIssued,
					DomainName:              "example.com",
					SubjectAlternativeNames: []string{"example.com"},
					ValidationMethod:        acmtypes.ValidationMethodDns,
					Tags:                    map[string]string{},
				})

				mockTracking.EXPECT().StackTags(gomock.Any()).Return(map[string]string{"foo": "bar"})

				mockTracking.EXPECT().StackTagsLegacy(gomock.Any()).Return(map[string]string(nil))

				mockACM.EXPECT().ListCertificatesAsList(gomock.Any(), gomock.Eq(&acm.ListCertificatesInput{Includes: &acmtypes.Filters{KeyTypes: acmtypes.KeyAlgorithm("").Values()}})).
					Return([]acmtypes.CertificateSummary{{
						CertificateArn:                  awssdk.String("arn-1"),
						DomainName:                      awssdk.String("example.com"),
						SubjectAlternativeNameSummaries: []string{"example.com"},
						KeyAlgorithm:                    "RSA-2048", // ACM returns hyphens
						Type:                            acmtypes.CertificateTypeAmazonIssued,
						CreatedAt:                       awssdk.Time(staleCertCreatedAt),
						Status:                          acmtypes.CertificateStatusPendingValidation,
					}}, nil)

				mockACM.EXPECT().ListTagsForCertificate(gomock.Any(), gomock.Eq(&acm.ListTagsForCertificateInput{
					CertificateArn: awssdk.String("arn-1"),
				})).
					Return(&acm.ListTagsForCertificateOutput{Tags: []acmtypes.Tag{
						{
							Key:   awssdk.String("foo"),
							Value: awssdk.String("amazon_issued/example.com"),
						},
					}}, nil)

				mockTracking.EXPECT().ResourceIDTagKey().Return("foo")

				// calls for requesting a replacment cert
				mockTracking.EXPECT().ResourceTags(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(map[string]string{"foo": "bar"})

				// create new cert
				mockACM.EXPECT().RequestCertificateWithContext(gomock.Any(), gomock.Eq(&acm.RequestCertificateInput{
					DomainName:              awssdk.String("example.com"),
					ValidationMethod:        acmtypes.ValidationMethodDns,
					SubjectAlternativeNames: []string{"example.com"},
					Tags:                    []acmtypes.Tag{{Key: awssdk.String("foo"), Value: awssdk.String("bar")}},
				})).Return(&acm.RequestCertificateOutput{CertificateArn: awssdk.String("arn-2")}, nil)

				mockACM.EXPECT().DescribeCertificateWithContext(gomock.Any(), gomock.Eq(&acm.DescribeCertificateInput{
					CertificateArn: awssdk.String("arn-2"),
				})).Return(&acm.DescribeCertificateOutput{
					Certificate: &acmtypes.CertificateDetail{
						DomainValidationOptions: []acmtypes.DomainValidation{{
							ValidationMethod: acmtypes.ValidationMethodDns,
							DomainName:       awssdk.String("example.com"),
							ResourceRecord: &acmtypes.ResourceRecord{
								Name:  awssdk.String("cname-name"),
								Value: awssdk.String("cname-value"),
								Type:  acmtypes.RecordTypeCname,
							},
						}},
					},
				}, nil)

				mockRoute53.EXPECT().GetPublicHostedZoneID(gomock.Any(), gomock.Eq("example.com")).Return(awssdk.String("Z0382403B3S5MSK4SVXX"), nil)

				mockRoute53.EXPECT().ChangeRecordsWithContext(gomock.Any(), gomock.Eq(&route53.ChangeResourceRecordSetsInput{
					HostedZoneId: awssdk.String("Z0382403B3S5MSK4SVXX"),
					ChangeBatch: &route53types.ChangeBatch{
						Changes: []route53types.Change{
							{
								Action: "CREATE",
								ResourceRecordSet: &route53types.ResourceRecordSet{
									Name: awssdk.String("cname-name"),
									Type: route53types.RRType(acmtypes.RecordTypeCname),
									TTL:  awssdk.Int64(validationRecordTTL),
									ResourceRecords: []route53types.ResourceRecord{
										{Value: awssdk.String("cname-value")},
									},
								},
							},
						},
					},
				})).Return(nil, nil)

				// the stale cert is deleted once its replacement has been created; the validation record is
				// kept, since the replacement uses the same one
				mockACM.EXPECT().DescribeCertificateWithContext(gomock.Any(), gomock.Eq(&acm.DescribeCertificateInput{
					CertificateArn: awssdk.String("arn-1"),
				})).Return(&acm.DescribeCertificateOutput{
					Certificate: &acmtypes.CertificateDetail{
						DomainValidationOptions: []acmtypes.DomainValidation{{
							ValidationMethod: acmtypes.ValidationMethodDns,
							DomainName:       awssdk.String("example.com"),
							ResourceRecord: &acmtypes.ResourceRecord{
								Name:  awssdk.String("cname-name"),
								Value: awssdk.String("cname-value"),
								Type:  acmtypes.RecordTypeCname,
							},
						}},
					},
				}, nil)
				mockACM.EXPECT().DeleteCertificateWithContext(gomock.Any(), gomock.Eq(&acm.DeleteCertificateInput{CertificateArn: awssdk.String("arn-1")})).Return(&acm.DeleteCertificateOutput{}, nil)

				mockACM.EXPECT().WaitForCertificateIssuedWithContext(gomock.Any(), gomock.Eq("arn-2"), gomock.AssignableToTypeOf(time.Second)).Return(nil)
			},
			checkStack: func(s core.Stack) {
				var resCerts []*acmModel.Certificate
				err := s.ListResources(&resCerts)
				assert.NoError(t, err)
				assert.Len(t, resCerts, 1)
				arn, err := resCerts[0].CertificateARN().Resolve(t.Context())
				assert.NoError(t, err)
				assert.Equal(t, arn, "arn-2")
			},
			wantErr:                  nil,
			wantToDeleteCertificates: []CertificateWithTags(nil),
		},
		{
			name: "redundant pending certificate left by a failed replacement is deleted although synthesize fails",
			setup: func(s core.Stack, mockACM *services.MockACM, mockRoute53 *services.MockRoute53, mockTracking *tracking.MockProvider) {
				acmModel.NewCertificate(s, "amazon_issued/example.com", acmModel.CertificateSpec{
					Type:                    acmtypes.CertificateTypeAmazonIssued,
					DomainName:              "example.com",
					SubjectAlternativeNames: []string{"example.com"},
					ValidationMethod:        acmtypes.ValidationMethodDns,
					Tags:                    map[string]string{},
				})

				mockTracking.EXPECT().StackTags(gomock.Any()).Return(map[string]string{"foo": "bar"})
				mockTracking.EXPECT().StackTagsLegacy(gomock.Any()).Return(map[string]string(nil))

				pendingCert := func(arn string, createdAt time.Time) acmtypes.CertificateSummary {
					return acmtypes.CertificateSummary{
						CertificateArn:                  awssdk.String(arn),
						DomainName:                      awssdk.String("example.com"),
						SubjectAlternativeNameSummaries: []string{"example.com"},
						KeyAlgorithm:                    "RSA-2048",
						Type:                            acmtypes.CertificateTypeAmazonIssued,
						CreatedAt:                       awssdk.Time(createdAt),
						Status:                          acmtypes.CertificateStatusPendingValidation,
					}
				}
				mockACM.EXPECT().ListCertificatesAsList(gomock.Any(), gomock.Eq(&acm.ListCertificatesInput{Includes: &acmtypes.Filters{KeyTypes: acmtypes.KeyAlgorithm("").Values()}})).
					Return([]acmtypes.CertificateSummary{
						pendingCert("arn-1", staleCertCreatedAt),
						pendingCert("arn-2", time.Now()),
					}, nil)
				for _, arn := range []string{"arn-1", "arn-2"} {
					mockACM.EXPECT().ListTagsForCertificate(gomock.Any(), gomock.Eq(&acm.ListTagsForCertificateInput{
						CertificateArn: awssdk.String(arn),
					})).Return(&acm.ListTagsForCertificateOutput{Tags: []acmtypes.Tag{{
						Key:   awssdk.String("foo"),
						Value: awssdk.String("amazon_issued/example.com"),
					}}}, nil)
				}

				mockTracking.EXPECT().ResourceIDTagKey().Return("foo")

				// the older, redundant cert is deleted right away; the shared validation record is kept
				mockACM.EXPECT().DescribeCertificateWithContext(gomock.Any(), gomock.Eq(&acm.DescribeCertificateInput{
					CertificateArn: awssdk.String("arn-1"),
				})).Return(&acm.DescribeCertificateOutput{
					Certificate: &acmtypes.CertificateDetail{
						DomainValidationOptions: []acmtypes.DomainValidation{{
							ValidationMethod: acmtypes.ValidationMethodDns,
							DomainName:       awssdk.String("example.com"),
							ResourceRecord: &acmtypes.ResourceRecord{
								Name:  awssdk.String("cname-name"),
								Value: awssdk.String("cname-value"),
								Type:  acmtypes.RecordTypeCname,
							},
						}},
					},
				}, nil)
				mockACM.EXPECT().DeleteCertificateWithContext(gomock.Any(), gomock.Eq(&acm.DeleteCertificateInput{CertificateArn: awssdk.String("arn-1")})).Return(&acm.DeleteCertificateOutput{}, nil)

				// the newer cert is kept, but still fails to become issued
				mockACM.EXPECT().WaitForCertificateIssuedWithContext(gomock.Any(), gomock.Eq("arn-2"), gomock.AssignableToTypeOf(time.Second)).
					Return(fmt.Errorf("timed out waiting for certificate"))
			},
			checkStack:               func(s core.Stack) {},
			wantErr:                  fmt.Errorf("timed out waiting for certificate"),
			wantToDeleteCertificates: []CertificateWithTags(nil),
		},
		{
			name: "no certificate, cleaning orphaned resources",
			setup: func(s core.Stack, mockACM *services.MockACM, mockRoute53 *services.MockRoute53, mockTracking *tracking.MockProvider) {
				mockTracking.EXPECT().StackTags(gomock.Any()).Return(map[string]string{"foo": "bar"})

				mockTracking.EXPECT().StackTagsLegacy(gomock.Any()).Return(map[string]string(nil))

				mockACM.EXPECT().ListCertificatesAsList(gomock.Any(), gomock.Eq(&acm.ListCertificatesInput{Includes: &acmtypes.Filters{KeyTypes: acmtypes.KeyAlgorithm("").Values()}})).
					Return([]acmtypes.CertificateSummary{{
						CertificateArn:                  awssdk.String("arn-1"),
						DomainName:                      awssdk.String("example.com"),
						SubjectAlternativeNameSummaries: []string{"example.com"},
						KeyAlgorithm:                    "RSA-2048", // ACM returns hyphens
						Type:                            acmtypes.CertificateTypeAmazonIssued,
						Status:                          acmtypes.CertificateStatusIssued,
					}}, nil)

				mockACM.EXPECT().ListTagsForCertificate(gomock.Any(), gomock.Eq(&acm.ListTagsForCertificateInput{
					CertificateArn: awssdk.String("arn-1"),
				})).
					Return(&acm.ListTagsForCertificateOutput{
						Tags: []acmtypes.Tag{{
							Key:   awssdk.String("foo"),
							Value: awssdk.String("amazon_issued/example.com"),
						}},
					}, nil)

				mockTracking.EXPECT().ResourceIDTagKey().Return("foo")
			},
			checkStack: func(s core.Stack) {
				var resCerts []*acmModel.Certificate
				err := s.ListResources(&resCerts)
				assert.NoError(t, err)
				assert.Len(t, resCerts, 0)
			},
			wantErr: nil,
			wantToDeleteCertificates: []CertificateWithTags{{
				Certificate: &acmtypes.CertificateSummary{
					CertificateArn:                  awssdk.String("arn-1"),
					DomainName:                      awssdk.String("example.com"),
					SubjectAlternativeNameSummaries: []string{"example.com"},
					KeyAlgorithm:                    "RSA-2048", // ACM returns hyphens
					Status:                          acmtypes.CertificateStatusIssued,
					Type:                            acmtypes.CertificateTypeAmazonIssued,
				},
				Tags: map[string]string{"foo": "amazon_issued/example.com"},
			}},
		},
		{
			name: "pre-check fails when hosted zone not found — no cert created in ACM",
			setup: func(s core.Stack, mockACM *services.MockACM, mockRoute53 *services.MockRoute53, mockTracking *tracking.MockProvider) {
				acmModel.NewCertificate(s, "amazon_issued/wrong.nonexistent-domain.com", acmModel.CertificateSpec{
					Type:                    acmtypes.CertificateTypeAmazonIssued,
					DomainName:              "wrong.nonexistent-domain.com",
					SubjectAlternativeNames: []string{"wrong.nonexistent-domain.com"},
					ValidationMethod:        acmtypes.ValidationMethodDns,
					Tags:                    map[string]string{},
				})

				mockTracking.EXPECT().ResourceIDTagKey().Return("foo")
				mockTracking.EXPECT().StackTags(gomock.Any()).Return(map[string]string(nil))
				mockTracking.EXPECT().StackTagsLegacy(gomock.Any()).Return(map[string]string(nil))

				mockACM.EXPECT().ListCertificatesAsList(gomock.Any(), gomock.Eq(&acm.ListCertificatesInput{Includes: &acmtypes.Filters{KeyTypes: acmtypes.KeyAlgorithm("").Values()}})).
					Return([]acmtypes.CertificateSummary{}, nil)

				// Pre-check: GetPublicHostedZoneID fails — no cert should be requested
				mockRoute53.EXPECT().GetPublicHostedZoneID(gomock.Any(), gomock.Eq("wrong.nonexistent-domain.com")).
					Return(nil, fmt.Errorf("no hosted zone found for validation records"))

				// RequestCertificate should NOT be called
			},
			checkStack: func(s core.Stack) {
				var resCerts []*acmModel.Certificate
				_ = s.ListResources(&resCerts)
				for _, cert := range resCerts {
					assert.Nil(t, cert.Status, "cert status should not be set when pre-check fails")
				}
			},
			wantErr:                  fmt.Errorf("pre-check failed for domain \"wrong.nonexistent-domain.com\": no hosted zone found for validation records"),
			wantToDeleteCertificates: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := core.NewDefaultStack(core.StackID{Namespace: "namespace", Name: "name"})
			mockACM := services.NewMockACM(ctrl)
			mockRoute53 := services.NewMockRoute53(ctrl)
			mockTracking := tracking.NewMockProvider(ctrl)

			// Setup stack and expectations
			tt.setup(s, mockACM, mockRoute53, mockTracking)

			m := &defaultCertificateManager{
				acmClient:        mockACM,
				route53Client:    mockRoute53,
				logger:           logger,
				trackingProvider: mockTracking,
			}

			if tt.defaultCaArn != "" {
				m.defaultCaArn = tt.defaultCaArn
			}

			c := &certificateSynthesizer{
				certificateManager: m,
				logger:             logger,
				stack:              s,
				taggingManager: &defaultTaggingManager{
					acmClient:            mockACM,
					logger:               logger,
					resourceTagsCache:    cache.NewExpiring(),
					resourceTagsCacheTTL: defaultResourceTagsCacheTTL,
				},
				trackingProvider: mockTracking,
			}

			err := c.Synthesize(t.Context())

			if tt.wantErr == nil {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, tt.wantErr, err.Error())
			}
			assert.Equal(t, tt.wantToDeleteCertificates, c.toDeleteCerts)

			tt.checkStack(s)
		})
	}
}

func Test_matchResAndSDKCertificates(t *testing.T) {
	stack := core.NewDefaultStack(core.StackID{Namespace: "namespace", Name: "name"})

	createdAtTimeNow := time.Now()
	createdAtTimeBefore := time.Now().Add(-reissueWaitTime)
	type args struct {
		resCerts         []*acmModel.Certificate
		sdkCerts         []CertificateWithTags
		resourceIDTagKey string
	}
	tests := []struct {
		name    string
		args    args
		want    []resAndSDKCertificatePair
		want1   []*acmModel.Certificate
		want2   []CertificateWithTags
		wantErr error
	}{
		{
			name: "all certificates have match",
			args: args{
				resCerts: []*acmModel.Certificate{
					{
						ResourceMeta: core.NewResourceMeta(stack, "AWS::ACM::Certificate", "id-1"),
						Spec: acmModel.CertificateSpec{
							Type:                    acmtypes.CertificateTypeAmazonIssued,
							DomainName:              "example.com",
							SubjectAlternativeNames: []string{"example.com"},
							ValidationMethod:        acmtypes.ValidationMethodDns,
						},
					},
				},
				sdkCerts: []CertificateWithTags{
					{
						Certificate: &acmtypes.CertificateSummary{
							CertificateArn:                  awssdk.String("arn-1"),
							DomainName:                      awssdk.String("example.com"),
							SubjectAlternativeNameSummaries: []string{"example.com"},
							Status:                          acmtypes.CertificateStatusIssued,
							Type:                            acmtypes.CertificateTypeAmazonIssued,
						},
						Tags: map[string]string{
							"ingress.k8s.aws/resource": "id-1",
						},
					},
				},
				resourceIDTagKey: "ingress.k8s.aws/resource",
			},
			want: []resAndSDKCertificatePair{
				{
					resCert: &acmModel.Certificate{
						ResourceMeta: core.NewResourceMeta(stack, "AWS::ACM::Certificate", "id-1"),
						Spec: acmModel.CertificateSpec{
							Type:                    acmtypes.CertificateTypeAmazonIssued,
							DomainName:              "example.com",
							SubjectAlternativeNames: []string{"example.com"},
							ValidationMethod:        acmtypes.ValidationMethodDns,
						},
					},
					sdkCert: CertificateWithTags{
						Certificate: &acmtypes.CertificateSummary{
							CertificateArn:                  awssdk.String("arn-1"),
							DomainName:                      awssdk.String("example.com"),
							SubjectAlternativeNameSummaries: []string{"example.com"},
							Status:                          acmtypes.CertificateStatusIssued,
							Type:                            acmtypes.CertificateTypeAmazonIssued,
						},
						Tags: map[string]string{
							"ingress.k8s.aws/resource": "id-1",
						},
					},
				},
			},
		},
		{
			name: "certificate with missing SANs",
			args: args{
				resCerts: []*acmModel.Certificate{
					{
						ResourceMeta: core.NewResourceMeta(stack, "AWS::ACM::Certificate", "id-2"),
						Spec: acmModel.CertificateSpec{
							Type:                    acmtypes.CertificateTypeAmazonIssued,
							DomainName:              "example.com",
							SubjectAlternativeNames: []string{"example.com", "otherexample.com"},
							ValidationMethod:        acmtypes.ValidationMethodDns,
						},
					},
				},
				sdkCerts: []CertificateWithTags{
					{
						Certificate: &acmtypes.CertificateSummary{
							CertificateArn:                  awssdk.String("arn-2"),
							DomainName:                      awssdk.String("example.com"),
							SubjectAlternativeNameSummaries: []string{"example.com"},
							Status:                          acmtypes.CertificateStatusIssued,
							Type:                            acmtypes.CertificateTypeAmazonIssued,
						},
						Tags: map[string]string{
							"ingress.k8s.aws/resource": "id-2",
						},
					},
				},
				resourceIDTagKey: "ingress.k8s.aws/resource",
			},
			want1: []*acmModel.Certificate{
				{
					ResourceMeta: core.NewResourceMeta(stack, "AWS::ACM::Certificate", "id-2"),
					Spec: acmModel.CertificateSpec{
						Type:                    acmtypes.CertificateTypeAmazonIssued,
						DomainName:              "example.com",
						SubjectAlternativeNames: []string{"example.com", "otherexample.com"},
						ValidationMethod:        acmtypes.ValidationMethodDns,
					},
				},
			},
			want2: []CertificateWithTags{
				{
					Certificate: &acmtypes.CertificateSummary{
						CertificateArn:                  awssdk.String("arn-2"),
						DomainName:                      awssdk.String("example.com"),
						SubjectAlternativeNameSummaries: []string{"example.com"},
						Status:                          acmtypes.CertificateStatusIssued,
						Type:                            acmtypes.CertificateTypeAmazonIssued,
					},
					Tags: map[string]string{
						"ingress.k8s.aws/resource": "id-2",
					},
				},
			},
		},
		{
			name: "certificate with pending validation but age smaller than reissueWaitTime",
			args: args{
				resCerts: []*acmModel.Certificate{
					{
						ResourceMeta: core.NewResourceMeta(stack, "AWS::ACM::Certificate", "id-3"),
						Spec: acmModel.CertificateSpec{
							Type:                    acmtypes.CertificateTypeAmazonIssued,
							DomainName:              "example.com",
							SubjectAlternativeNames: []string{"example.com"},
							ValidationMethod:        acmtypes.ValidationMethodDns,
						},
					},
				},
				sdkCerts: []CertificateWithTags{
					{
						Certificate: &acmtypes.CertificateSummary{
							CertificateArn:                  awssdk.String("arn-3"),
							DomainName:                      awssdk.String("example.com"),
							SubjectAlternativeNameSummaries: []string{"example.com"},
							Type:                            acmtypes.CertificateTypeAmazonIssued,
							Status:                          acmtypes.CertificateStatusPendingValidation,
							CreatedAt:                       awssdk.Time(createdAtTimeNow), // at the time the test runs, this cert should be yong enough to add it as match
						},
						Tags: map[string]string{
							"ingress.k8s.aws/resource": "id-3",
						},
					},
				},
				resourceIDTagKey: "ingress.k8s.aws/resource",
			},
			want: []resAndSDKCertificatePair{
				{
					resCert: &acmModel.Certificate{
						ResourceMeta: core.NewResourceMeta(stack, "AWS::ACM::Certificate", "id-3"),
						Spec: acmModel.CertificateSpec{
							Type:                    acmtypes.CertificateTypeAmazonIssued,
							DomainName:              "example.com",
							SubjectAlternativeNames: []string{"example.com"},
							ValidationMethod:        acmtypes.ValidationMethodDns,
						},
					},
					sdkCert: CertificateWithTags{
						Certificate: &acmtypes.CertificateSummary{
							CertificateArn:                  awssdk.String("arn-3"),
							DomainName:                      awssdk.String("example.com"),
							SubjectAlternativeNameSummaries: []string{"example.com"},
							Type:                            acmtypes.CertificateTypeAmazonIssued,
							Status:                          acmtypes.CertificateStatusPendingValidation,
							CreatedAt:                       awssdk.Time(createdAtTimeNow),
						},
						Tags: map[string]string{
							"ingress.k8s.aws/resource": "id-3",
						},
					},
				},
			},
		},

		{
			name: "certificate with pending validation and age older than reissueWaitTime",
			args: args{
				resCerts: []*acmModel.Certificate{
					{
						ResourceMeta: core.NewResourceMeta(stack, "AWS::ACM::Certificate", "id-4"),
						Spec: acmModel.CertificateSpec{
							Type:                    acmtypes.CertificateTypeAmazonIssued,
							DomainName:              "example.com",
							SubjectAlternativeNames: []string{"example.com"},
							ValidationMethod:        acmtypes.ValidationMethodDns,
						},
					},
				},
				sdkCerts: []CertificateWithTags{
					{
						Certificate: &acmtypes.CertificateSummary{
							CertificateArn:                  awssdk.String("arn-4"),
							DomainName:                      awssdk.String("example.com"),
							SubjectAlternativeNameSummaries: []string{"example.com"},
							Type:                            acmtypes.CertificateTypeAmazonIssued,
							Status:                          acmtypes.CertificateStatusPendingValidation,
							CreatedAt:                       awssdk.Time(createdAtTimeBefore), // older than reissueWaitTime and still pending -> trigger recreate
						},
						Tags: map[string]string{
							"ingress.k8s.aws/resource": "id-4",
						},
					},
				},
				resourceIDTagKey: "ingress.k8s.aws/resource",
			},
			want: []resAndSDKCertificatePair{
				{
					resCert: &acmModel.Certificate{
						ResourceMeta: core.NewResourceMeta(stack, "AWS::ACM::Certificate", "id-4"),
						Spec: acmModel.CertificateSpec{
							Type:                    acmtypes.CertificateTypeAmazonIssued,
							DomainName:              "example.com",
							SubjectAlternativeNames: []string{"example.com"},
							ValidationMethod:        acmtypes.ValidationMethodDns,
						},
					},
					sdkCert: CertificateWithTags{
						Certificate: &acmtypes.CertificateSummary{
							CertificateArn:                  awssdk.String("arn-4"),
							DomainName:                      awssdk.String("example.com"),
							SubjectAlternativeNameSummaries: []string{"example.com"},
							Type:                            acmtypes.CertificateTypeAmazonIssued,
							Status:                          acmtypes.CertificateStatusPendingValidation,
							CreatedAt:                       awssdk.Time(createdAtTimeBefore),
						},
						Tags: map[string]string{
							"ingress.k8s.aws/resource": "id-4",
						},
					},
				},
			},
		},
		{
			name: "certificate amazon issued but want private one",
			args: args{
				resCerts: []*acmModel.Certificate{
					{
						ResourceMeta: core.NewResourceMeta(stack, "AWS::ACM::Certificate", "private/example.com"),
						Spec: acmModel.CertificateSpec{
							Type:                    acmtypes.CertificateTypePrivate,
							CertificateAuthorityARN: "arn:aws:acm-pca:::::my-ca",
							DomainName:              "example.com",
							SubjectAlternativeNames: []string{"example.com"},
						},
					},
				},
				sdkCerts: []CertificateWithTags{
					{
						Certificate: &acmtypes.CertificateSummary{
							CertificateArn:                  awssdk.String("arn-5"),
							DomainName:                      awssdk.String("example.com"),
							SubjectAlternativeNameSummaries: []string{"example.com"},
							Type:                            acmtypes.CertificateTypeAmazonIssued,
							Status:                          acmtypes.CertificateStatusIssued,
						},
						Tags: map[string]string{
							"ingress.k8s.aws/resource": "amazon_issued/example.com",
						},
					},
				},
				resourceIDTagKey: "ingress.k8s.aws/resource",
			},
			want1: []*acmModel.Certificate{
				{
					ResourceMeta: core.NewResourceMeta(stack, "AWS::ACM::Certificate", "private/example.com"),
					Spec: acmModel.CertificateSpec{
						Type:                    acmtypes.CertificateTypePrivate,
						CertificateAuthorityARN: "arn:aws:acm-pca:::::my-ca",
						DomainName:              "example.com",
						SubjectAlternativeNames: []string{"example.com"},
					},
				},
			},
			want2: []CertificateWithTags{
				{
					Certificate: &acmtypes.CertificateSummary{
						CertificateArn:                  awssdk.String("arn-5"),
						DomainName:                      awssdk.String("example.com"),
						SubjectAlternativeNameSummaries: []string{"example.com"},
						Type:                            acmtypes.CertificateTypeAmazonIssued,
						Status:                          acmtypes.CertificateStatusIssued,
					},
					Tags: map[string]string{
						"ingress.k8s.aws/resource": "amazon_issued/example.com",
					},
				},
			},
		},

		{
			name: "certificate domainname changes",
			args: args{
				resCerts: []*acmModel.Certificate{
					{
						ResourceMeta: core.NewResourceMeta(stack, "AWS::ACM::Certificate", "private/otherexample.com"),
						Spec: acmModel.CertificateSpec{
							Type:                    acmtypes.CertificateTypePrivate,
							CertificateAuthorityARN: "arn:aws:acm-pca:::::my-ca",
							DomainName:              "otherexample.com",
							SubjectAlternativeNames: []string{"otherexample.com"},
						},
					},
				},
				sdkCerts: []CertificateWithTags{
					{
						Certificate: &acmtypes.CertificateSummary{
							CertificateArn:                  awssdk.String("arn-6"),
							DomainName:                      awssdk.String("example.com"),
							SubjectAlternativeNameSummaries: []string{"example.com"},
							Type:                            acmtypes.CertificateTypePrivate,
							Status:                          acmtypes.CertificateStatusIssued,
						},
						Tags: map[string]string{
							"ingress.k8s.aws/resource": "private/example.com",
						},
					},
				},
				resourceIDTagKey: "ingress.k8s.aws/resource",
			},
			want1: []*acmModel.Certificate{
				{
					ResourceMeta: core.NewResourceMeta(stack, "AWS::ACM::Certificate", "private/otherexample.com"),
					Spec: acmModel.CertificateSpec{
						Type:                    acmtypes.CertificateTypePrivate,
						CertificateAuthorityARN: "arn:aws:acm-pca:::::my-ca",
						DomainName:              "otherexample.com",
						SubjectAlternativeNames: []string{"otherexample.com"},
					},
				},
			},
			want2: []CertificateWithTags{
				{
					Certificate: &acmtypes.CertificateSummary{
						CertificateArn:                  awssdk.String("arn-6"),
						DomainName:                      awssdk.String("example.com"),
						SubjectAlternativeNameSummaries: []string{"example.com"},
						Type:                            acmtypes.CertificateTypePrivate,
						Status:                          acmtypes.CertificateStatusIssued,
					},
					Tags: map[string]string{
						"ingress.k8s.aws/resource": "private/example.com",
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, got1, got2, err := matchResAndSDKCertificates(tt.args.resCerts, tt.args.sdkCerts, tt.args.resourceIDTagKey)
			if tt.wantErr != nil {
				assert.EqualError(t, err, tt.wantErr.Error())
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.want, got)
				assert.Equal(t, tt.want1, got1)
				assert.Equal(t, tt.want2, got2)
			}
		})
	}
}

func Test_isSDKCertificateRequiresReplacement(t *testing.T) {
	tests := []struct {
		name            string
		sdkSANs         []string
		sdkKeyAlgorithm acmtypes.KeyAlgorithm
		resSANs         []string
		resKeyAlgorithm acmtypes.KeyAlgorithm
		want            bool
	}{
		{
			name:            "identical SANs and key algorithm",
			sdkSANs:         []string{"example.com"},
			sdkKeyAlgorithm: acmtypes.KeyAlgorithmEcPrime256v1,
			resSANs:         []string{"example.com"},
			resKeyAlgorithm: acmtypes.KeyAlgorithmEcPrime256v1,
			want:            false,
		},
		{
			name:            "different SANs",
			sdkSANs:         []string{"example.com"},
			sdkKeyAlgorithm: acmtypes.KeyAlgorithmRsa2048,
			resSANs:         []string{"example.com", "www.example.com"},
			resKeyAlgorithm: acmtypes.KeyAlgorithmRsa2048,
			want:            true,
		},
		{
			name:            "different key algorithm",
			sdkSANs:         []string{"example.com"},
			sdkKeyAlgorithm: acmtypes.KeyAlgorithmRsa2048,
			resSANs:         []string{"example.com"},
			resKeyAlgorithm: acmtypes.KeyAlgorithmEcPrime256v1,
			want:            true,
		},
		{
			name:            "empty desired key algorithm matches RSA_2048",
			sdkSANs:         []string{"example.com"},
			sdkKeyAlgorithm: acmtypes.KeyAlgorithmRsa2048,
			resSANs:         []string{"example.com"},
			want:            false,
		},
		{
			name:            "empty desired key algorithm does not match EC certificate",
			sdkSANs:         []string{"example.com"},
			sdkKeyAlgorithm: acmtypes.KeyAlgorithmEcSecp384r1,
			resSANs:         []string{"example.com"},
			want:            true,
		},
		{
			name:            "unknown sdk key algorithm is not replaced",
			sdkSANs:         []string{"example.com"},
			resSANs:         []string{"example.com"},
			resKeyAlgorithm: acmtypes.KeyAlgorithmEcPrime256v1,
			want:            false,
		},
		{
			name:            "hyphenated RSA key algorithm as returned by ACM matches",
			sdkSANs:         []string{"example.com"},
			sdkKeyAlgorithm: "RSA-2048",
			resSANs:         []string{"example.com"},
			resKeyAlgorithm: acmtypes.KeyAlgorithmRsa2048,
			want:            false,
		},
		{
			name:            "hyphenated EC key algorithm matches",
			sdkSANs:         []string{"example.com"},
			sdkKeyAlgorithm: "EC-prime256v1",
			resSANs:         []string{"example.com"},
			resKeyAlgorithm: acmtypes.KeyAlgorithmEcPrime256v1,
			want:            false,
		},
		{
			name:            "empty desired key algorithm matches hyphenated RSA-2048",
			sdkSANs:         []string{"example.com"},
			sdkKeyAlgorithm: "RSA-2048",
			resSANs:         []string{"example.com"},
			want:            false,
		},
		{
			name:            "different hyphenated key algorithm",
			sdkSANs:         []string{"example.com"},
			sdkKeyAlgorithm: "RSA-2048",
			resSANs:         []string{"example.com"},
			resKeyAlgorithm: acmtypes.KeyAlgorithmEcPrime256v1,
			want:            true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sdkCert := CertificateWithTags{
				Certificate: &acmtypes.CertificateSummary{
					SubjectAlternativeNameSummaries: tt.sdkSANs,
					KeyAlgorithm:                    tt.sdkKeyAlgorithm,
				},
			}
			resCert := &acmModel.Certificate{
				Spec: acmModel.CertificateSpec{
					SubjectAlternativeNames: tt.resSANs,
					KeyAlgorithm:            tt.resKeyAlgorithm,
				},
			}
			assert.Equal(t, tt.want, isSDKCertificateRequiresReplacement(sdkCert, resCert))
		})
	}
}

func Test_matchResAndSDKCertificates_multipleSDKCertificates(t *testing.T) {
	now := time.Now()
	sdkCert := func(arn string, keyAlgorithm acmtypes.KeyAlgorithm, status acmtypes.CertificateStatus, inUse bool, age time.Duration) CertificateWithTags {
		return CertificateWithTags{
			Certificate: &acmtypes.CertificateSummary{
				CertificateArn:                  awssdk.String(arn),
				SubjectAlternativeNameSummaries: []string{"example.com"},
				KeyAlgorithm:                    keyAlgorithm,
				Status:                          status,
				InUse:                           awssdk.Bool(inUse),
				CreatedAt:                       awssdk.Time(now.Add(-age)),
			},
			Tags: map[string]string{"ingress.k8s.aws/resource": "id-1"},
		}
	}
	const issued, pending = acmtypes.CertificateStatusIssued, acmtypes.CertificateStatusPendingValidation

	tests := []struct {
		name          string
		sdkCerts      []CertificateWithTags
		wantMatched   string // empty if a new certificate has to be requested
		wantUnmatched []string
	}{
		{
			name: "interrupted replacement: outdated certificate doesn't trigger another request",
			sdkCerts: []CertificateWithTags{
				sdkCert("old-rsa", "RSA-2048", issued, true, time.Hour),
				sdkCert("new-ec", "EC-prime256v1", issued, false, time.Minute),
			},
			wantMatched:   "new-ec",
			wantUnmatched: []string{"old-rsa"},
		},
		{
			name: "only outdated certificates request a single new certificate",
			sdkCerts: []CertificateWithTags{
				sdkCert("rsa-1", "RSA-2048", issued, true, time.Hour),
				sdkCert("rsa-2", "RSA-2048", issued, false, time.Minute),
			},
			wantUnmatched: []string{"rsa-1", "rsa-2"},
		},
		{
			name: "issued certificate is preferred over a newer pending one",
			sdkCerts: []CertificateWithTags{
				sdkCert("pending", "EC-prime256v1", pending, false, time.Minute),
				sdkCert("issued", "EC-prime256v1", issued, false, time.Hour),
			},
			wantMatched:   "issued",
			wantUnmatched: []string{"pending"},
		},
		{
			name: "certificate in use is preferred over a newer unused one",
			sdkCerts: []CertificateWithTags{
				sdkCert("unused", "EC-prime256v1", issued, false, time.Minute),
				sdkCert("in-use", "EC-prime256v1", issued, true, time.Hour),
			},
			wantMatched:   "in-use",
			wantUnmatched: []string{"unused"},
		},
		{
			name: "newest certificate is preferred otherwise",
			sdkCerts: []CertificateWithTags{
				sdkCert("old", "EC-prime256v1", issued, true, time.Hour),
				sdkCert("new", "EC-prime256v1", issued, true, time.Minute),
			},
			wantMatched:   "new",
			wantUnmatched: []string{"old"},
		},
	}
	for _, tt := range tests {
		for _, reversed := range []bool{false, true} { // the result must not depend on the order
			t.Run(fmt.Sprintf("%s (reversed=%t)", tt.name, reversed), func(t *testing.T) {
				sdkCerts := slices.Clone(tt.sdkCerts)
				if reversed {
					slices.Reverse(sdkCerts)
				}
				stack := core.NewDefaultStack(core.StackID{Namespace: "namespace", Name: "name"})
				resCert := acmModel.NewCertificate(stack, "id-1", acmModel.CertificateSpec{
					SubjectAlternativeNames: []string{"example.com"},
					KeyAlgorithm:            acmtypes.KeyAlgorithmEcPrime256v1,
				})

				matched, unmatchedRes, unmatchedSDK, err := matchResAndSDKCertificates([]*acmModel.Certificate{resCert}, sdkCerts, "ingress.k8s.aws/resource")
				assert.NoError(t, err)
				if tt.wantMatched != "" {
					if assert.Len(t, matched, 1) {
						assert.Equal(t, tt.wantMatched, awssdk.ToString(matched[0].sdkCert.Certificate.CertificateArn))
					}
					assert.Empty(t, unmatchedRes)
				} else {
					assert.Empty(t, matched)
					assert.Equal(t, []*acmModel.Certificate{resCert}, unmatchedRes)
				}
				var unmatchedARNs []string
				for _, cert := range unmatchedSDK {
					unmatchedARNs = append(unmatchedARNs, awssdk.ToString(cert.Certificate.CertificateArn))
				}
				assert.ElementsMatch(t, tt.wantUnmatched, unmatchedARNs)
			})
		}
	}
}
