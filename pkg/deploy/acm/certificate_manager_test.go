package acm

import (
	"context"
	"errors"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/acm"
	acmtypes "github.com/aws/aws-sdk-go-v2/service/acm/types"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	route53types "github.com/aws/aws-sdk-go-v2/service/route53/types"
	"github.com/go-logr/logr"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/aws/services"
	acmModel "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/acm"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Split-horizon cleanup: the unfiltered lookup resolves the private zone (legacy
// records) while the public lookup resolves the public zone (records written by
// current controllers). Delete must attempt cleanup in both zones.
func TestDeleteWithValidationRecords_SplitHorizonCleansBothZones(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockACM := services.NewMockACM(ctrl)
	mockRoute53 := services.NewMockRoute53(ctrl)
	m := &defaultCertificateManager{
		acmClient:     mockACM,
		route53Client: mockRoute53,
		logger:        logr.New(&log.NullLogSink{}),
	}

	arn := "arn:aws:acm:us-east-1:123456789012:certificate/test"
	mockACM.EXPECT().DescribeCertificateWithContext(gomock.Any(), gomock.Eq(&acm.DescribeCertificateInput{
		CertificateArn: awssdk.String(arn),
	})).Return(&acm.DescribeCertificateOutput{
		Certificate: &acmtypes.CertificateDetail{
			DomainValidationOptions: []acmtypes.DomainValidation{
				{
					ValidationMethod: acmtypes.ValidationMethodDns,
					DomainName:       awssdk.String("app.sub.example.com"),
					ResourceRecord: &acmtypes.ResourceRecord{
						Name:  awssdk.String("cname-name"),
						Value: awssdk.String("cname-value"),
						Type:  acmtypes.RecordTypeCname,
					},
				},
			},
		},
	}, nil)

	// no other certificate in the account uses the validation records
	mockACM.EXPECT().ListCertificatesAsList(gomock.Any(), gomock.Eq(listAllCertificatesInput)).
		Return([]acmtypes.CertificateSummary{{CertificateArn: awssdk.String(arn), DomainName: awssdk.String("app.sub.example.com")}}, nil)

	mockRoute53.EXPECT().GetHostedZoneID(gomock.Any(), gomock.Eq("app.sub.example.com")).Return(awssdk.String("Z_PRIVATE"), nil)
	mockRoute53.EXPECT().GetPublicHostedZoneID(gomock.Any(), gomock.Eq("app.sub.example.com")).Return(awssdk.String("Z_PUBLIC"), nil)

	deleteInput := func(zoneID string) *route53.ChangeResourceRecordSetsInput {
		return &route53.ChangeResourceRecordSetsInput{
			HostedZoneId: awssdk.String(zoneID),
			ChangeBatch: &route53types.ChangeBatch{
				Changes: []route53types.Change{
					{
						Action: "DELETE",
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
		}
	}
	// record was written to the public zone: private-zone delete fails "not found" (tolerated)
	mockRoute53.EXPECT().ChangeRecordsWithContext(gomock.Any(), gomock.Eq(deleteInput("Z_PRIVATE"))).
		Return(nil, errors.New("InvalidChangeBatch: Tried to delete resource record set but it was not found"))
	mockRoute53.EXPECT().ChangeRecordsWithContext(gomock.Any(), gomock.Eq(deleteInput("Z_PUBLIC"))).
		Return(&route53.ChangeResourceRecordSetsOutput{}, nil)

	mockACM.EXPECT().DeleteCertificateWithContext(gomock.Any(), gomock.Eq(&acm.DeleteCertificateInput{
		CertificateArn: awssdk.String(arn),
	})).Return(&acm.DeleteCertificateOutput{}, nil)

	err := m.DeleteWithValidationRecords(context.Background(), arn, nil)
	assert.NoError(t, err)
}

// A DNS validation option may have no ResourceRecord yet (ACM populates it
// asynchronously); delete must skip record cleanup instead of panicking.
func TestDeleteWithValidationRecords_NilResourceRecordSkipsCleanup(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockACM := services.NewMockACM(ctrl)
	mockRoute53 := services.NewMockRoute53(ctrl)
	m := &defaultCertificateManager{
		acmClient:     mockACM,
		route53Client: mockRoute53,
		logger:        logr.New(&log.NullLogSink{}),
	}

	arn := "arn:aws:acm:us-east-1:123456789012:certificate/test"
	mockACM.EXPECT().DescribeCertificateWithContext(gomock.Any(), gomock.Eq(&acm.DescribeCertificateInput{
		CertificateArn: awssdk.String(arn),
	})).Return(&acm.DescribeCertificateOutput{
		Certificate: &acmtypes.CertificateDetail{
			DomainValidationOptions: []acmtypes.DomainValidation{
				{
					ValidationMethod: acmtypes.ValidationMethodDns,
					DomainName:       awssdk.String("app.sub.example.com"),
					ResourceRecord:   nil,
				},
			},
		},
	}, nil)

	mockACM.EXPECT().DeleteCertificateWithContext(gomock.Any(), gomock.Eq(&acm.DeleteCertificateInput{
		CertificateArn: awssdk.String(arn),
	})).Return(&acm.DeleteCertificateOutput{}, nil)

	err := m.DeleteWithValidationRecords(context.Background(), arn, nil)
	assert.NoError(t, err)
}

// ACM reuses the validation record of a domain across certificates (a wildcard shares it with its base domain);
// records of domains still used by a retained certificate must be kept, the others deleted.
func TestDeleteWithValidationRecords_KeepsRecordsOfRetainedDomains(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockACM := services.NewMockACM(ctrl)
	mockRoute53 := services.NewMockRoute53(ctrl)
	m := &defaultCertificateManager{
		acmClient:     mockACM,
		route53Client: mockRoute53,
		logger:        logr.New(&log.NullLogSink{}),
	}

	arn := "arn:aws:acm:us-east-1:123456789012:certificate/test"
	mockACM.EXPECT().DescribeCertificateWithContext(gomock.Any(), gomock.Eq(&acm.DescribeCertificateInput{
		CertificateArn: awssdk.String(arn),
	})).Return(&acm.DescribeCertificateOutput{
		Certificate: &acmtypes.CertificateDetail{
			DomainValidationOptions: []acmtypes.DomainValidation{
				{
					ValidationMethod: acmtypes.ValidationMethodDns,
					DomainName:       awssdk.String("*.example.com"),
					ResourceRecord: &acmtypes.ResourceRecord{
						Name:  awssdk.String("retained-name"),
						Value: awssdk.String("retained-value"),
						Type:  acmtypes.RecordTypeCname,
					},
				},
				{
					ValidationMethod: acmtypes.ValidationMethodDns,
					DomainName:       awssdk.String("old.example.org"),
					ResourceRecord: &acmtypes.ResourceRecord{
						Name:  awssdk.String("old-name"),
						Value: awssdk.String("old-value"),
						Type:  acmtypes.RecordTypeCname,
					},
				},
			},
		},
	}, nil)

	// no other certificate in the account uses the validation records
	mockACM.EXPECT().ListCertificatesAsList(gomock.Any(), gomock.Eq(listAllCertificatesInput)).
		Return([]acmtypes.CertificateSummary{{CertificateArn: awssdk.String(arn), DomainName: awssdk.String("old.example.org")}}, nil)

	// only the record of the domain no longer needed is deleted
	mockRoute53.EXPECT().GetHostedZoneID(gomock.Any(), gomock.Eq("old.example.org")).Return(awssdk.String("Z_ORG"), nil)
	mockRoute53.EXPECT().GetPublicHostedZoneID(gomock.Any(), gomock.Eq("old.example.org")).Return(awssdk.String("Z_ORG"), nil)
	mockRoute53.EXPECT().ChangeRecordsWithContext(gomock.Any(), gomock.Eq(&route53.ChangeResourceRecordSetsInput{
		HostedZoneId: awssdk.String("Z_ORG"),
		ChangeBatch: &route53types.ChangeBatch{
			Changes: []route53types.Change{
				{
					Action: "DELETE",
					ResourceRecordSet: &route53types.ResourceRecordSet{
						Name: awssdk.String("old-name"),
						Type: route53types.RRType(acmtypes.RecordTypeCname),
						TTL:  awssdk.Int64(validationRecordTTL),
						ResourceRecords: []route53types.ResourceRecord{
							{Value: awssdk.String("old-value")},
						},
					},
				},
			},
		},
	})).Return(nil, nil)

	mockACM.EXPECT().DeleteCertificateWithContext(gomock.Any(), gomock.Eq(&acm.DeleteCertificateInput{
		CertificateArn: awssdk.String(arn),
	})).Return(&acm.DeleteCertificateOutput{}, nil)

	err := m.DeleteWithValidationRecords(context.Background(), arn, retainedValidationDomains([]*acmModel.Certificate{{
		Spec: acmModel.CertificateSpec{
			Type:       acmtypes.CertificateTypeAmazonIssued,
			DomainName: "example.com",
		},
	}}))
	assert.NoError(t, err)
}

var listAllCertificatesInput = &acm.ListCertificatesInput{Includes: &acmtypes.Filters{KeyTypes: acmtypes.KeyAlgorithm("").Values()}}

// Validation records are shared by all certificates of the account, e.g. ones managed by other stacks;
// they must be kept while any certificate that can still be issued or renewed uses them.
func TestDeleteWithValidationRecords_KeepsRecordsUsedByOtherCertificatesInAccount(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockACM := services.NewMockACM(ctrl)
	mockRoute53 := services.NewMockRoute53(ctrl)
	m := &defaultCertificateManager{
		acmClient:     mockACM,
		route53Client: mockRoute53,
		logger:        logr.New(&log.NullLogSink{}),
	}

	arn := "arn:aws:acm:us-east-1:123456789012:certificate/test"
	validationOption := func(domain, record string) acmtypes.DomainValidation {
		return acmtypes.DomainValidation{
			ValidationMethod: acmtypes.ValidationMethodDns,
			DomainName:       awssdk.String(domain),
			ResourceRecord: &acmtypes.ResourceRecord{
				Name:  awssdk.String(record + "-name"),
				Value: awssdk.String(record + "-value"),
				Type:  acmtypes.RecordTypeCname,
			},
		}
	}
	mockACM.EXPECT().DescribeCertificateWithContext(gomock.Any(), gomock.Eq(&acm.DescribeCertificateInput{
		CertificateArn: awssdk.String(arn),
	})).Return(&acm.DescribeCertificateOutput{
		Certificate: &acmtypes.CertificateDetail{
			DomainValidationOptions: []acmtypes.DomainValidation{
				validationOption("shared.example.com", "shared"),
				validationOption("listed.example.com", "listed"),
				validationOption("expired.example.com", "expired"),
			},
		},
	}, nil)

	mockACM.EXPECT().ListCertificatesAsList(gomock.Any(), gomock.Eq(listAllCertificatesInput)).
		Return([]acmtypes.CertificateSummary{
			{
				CertificateArn: awssdk.String(arn),
				DomainName:     awssdk.String("shared.example.com"),
			},
			{
				// SANs beyond the summary are looked up
				CertificateArn:                       awssdk.String("other-stack"),
				DomainName:                           awssdk.String("other.example.com"),
				SubjectAlternativeNameSummaries:      []string{"other.example.com"},
				HasAdditionalSubjectAlternativeNames: awssdk.Bool(true),
				Type:                                 acmtypes.CertificateTypeAmazonIssued,
				Status:                               acmtypes.CertificateStatusIssued,
			},
			{
				CertificateArn:                  awssdk.String("pending"),
				DomainName:                      awssdk.String("listed.example.com"),
				SubjectAlternativeNameSummaries: []string{"listed.example.com"},
				Type:                            acmtypes.CertificateTypeAmazonIssued,
				Status:                          acmtypes.CertificateStatusPendingValidation,
			},
			{
				// can't be renewed anymore, so its records aren't needed
				CertificateArn: awssdk.String("expired"),
				DomainName:     awssdk.String("expired.example.com"),
				Type:           acmtypes.CertificateTypeAmazonIssued,
				Status:         acmtypes.CertificateStatusExpired,
			},
		}, nil)
	mockACM.EXPECT().DescribeCertificateWithContext(gomock.Any(), gomock.Eq(&acm.DescribeCertificateInput{
		CertificateArn: awssdk.String("other-stack"),
	})).Return(&acm.DescribeCertificateOutput{
		Certificate: &acmtypes.CertificateDetail{
			SubjectAlternativeNames: []string{"other.example.com", "*.shared.example.com"},
		},
	}, nil)

	// only the record of the expired certificate's domain is deleted
	mockRoute53.EXPECT().GetHostedZoneID(gomock.Any(), gomock.Eq("expired.example.com")).Return(awssdk.String("Z"), nil)
	mockRoute53.EXPECT().GetPublicHostedZoneID(gomock.Any(), gomock.Eq("expired.example.com")).Return(awssdk.String("Z"), nil)
	mockRoute53.EXPECT().ChangeRecordsWithContext(gomock.Any(), gomock.Eq(&route53.ChangeResourceRecordSetsInput{
		HostedZoneId: awssdk.String("Z"),
		ChangeBatch: &route53types.ChangeBatch{
			Changes: []route53types.Change{
				{
					Action: "DELETE",
					ResourceRecordSet: &route53types.ResourceRecordSet{
						Name: awssdk.String("expired-name"),
						Type: route53types.RRType(acmtypes.RecordTypeCname),
						TTL:  awssdk.Int64(validationRecordTTL),
						ResourceRecords: []route53types.ResourceRecord{
							{Value: awssdk.String("expired-value")},
						},
					},
				},
			},
		},
	})).Return(nil, nil)

	mockACM.EXPECT().DeleteCertificateWithContext(gomock.Any(), gomock.Eq(&acm.DeleteCertificateInput{
		CertificateArn: awssdk.String(arn),
	})).Return(&acm.DeleteCertificateOutput{}, nil)

	err := m.DeleteWithValidationRecords(context.Background(), arn, nil)
	assert.NoError(t, err)
}
