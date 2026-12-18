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
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/config"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/deploy/tracking"
	acmModel "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/acm"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/core"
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

	err := m.DeleteWithValidationRecords(context.Background(), arn)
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

	err := m.DeleteWithValidationRecords(context.Background(), arn)
	assert.NoError(t, err)
}

func Test_defaultCertificateManager_buildValidationResourceRecordSet(t *testing.T) {
	validationOpts := acmtypes.DomainValidation{
		DomainName: awssdk.String("example.com"),
		ResourceRecord: &acmtypes.ResourceRecord{
			Name:  awssdk.String("_abc123.example.com."),
			Type:  acmtypes.RecordTypeCname,
			Value: awssdk.String("_xyz456.acm-validations.aws."),
		},
	}

	tests := []struct {
		name              string
		routingPolicy     string
		clusterName       string
		weight            int64
		wantSetIdentifier *string
		wantWeight        *int64
	}{
		{
			name:              "simple routing policy does not set SetIdentifier or Weight",
			routingPolicy:     config.Route53RoutingPolicySimple,
			clusterName:       "blue-cluster",
			weight:            100,
			wantSetIdentifier: nil,
			wantWeight:        nil,
		},
		{
			name:              "weighted routing policy sets SetIdentifier from cluster name and configured Weight",
			routingPolicy:     config.Route53RoutingPolicyWeighted,
			clusterName:       "blue-cluster",
			weight:            50,
			wantSetIdentifier: awssdk.String("blue-cluster"),
			wantWeight:        awssdk.Int64(50),
		},
		{
			name:              "weighted routing policy with a different cluster name and weight",
			routingPolicy:     config.Route53RoutingPolicyWeighted,
			clusterName:       "green-cluster",
			weight:            100,
			wantSetIdentifier: awssdk.String("green-cluster"),
			wantWeight:        awssdk.Int64(100),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &defaultCertificateManager{
				clusterName:          tt.clusterName,
				route53RoutingPolicy: tt.routingPolicy,
				route53RecordWeight:  tt.weight,
			}

			got := c.buildValidationResourceRecordSet(validationOpts)

			assert.Equal(t, awssdk.ToString(validationOpts.ResourceRecord.Name), awssdk.ToString(got.Name))
			assert.Equal(t, route53types.RRType(validationOpts.ResourceRecord.Type), got.Type)
			assert.Equal(t, int64(validationRecordTTL), awssdk.ToInt64(got.TTL))
			assert.Len(t, got.ResourceRecords, 1)
			assert.Equal(t, awssdk.ToString(validationOpts.ResourceRecord.Value), awssdk.ToString(got.ResourceRecords[0].Value))

			assert.Equal(t, awssdk.ToString(tt.wantSetIdentifier), awssdk.ToString(got.SetIdentifier))
			assert.Equal(t, awssdk.ToInt64(tt.wantWeight), awssdk.ToInt64(got.Weight))
		})
	}
}

// Test_defaultCertificateManager_buildValidationResourceRecordSet_createDeleteParity guards against the
// create and delete paths drifting apart - Route53 requires a DELETE's ResourceRecordSet to be byte-for-byte
// identical (including SetIdentifier/Weight) to what was created, or the delete fails.
func Test_defaultCertificateManager_buildValidationResourceRecordSet_createDeleteParity(t *testing.T) {
	c := &defaultCertificateManager{
		clusterName:          "blue-cluster",
		route53RoutingPolicy: config.Route53RoutingPolicyWeighted,
		route53RecordWeight:  50,
	}
	validationOpts := acmtypes.DomainValidation{
		DomainName: awssdk.String("example.com"),
		ResourceRecord: &acmtypes.ResourceRecord{
			Name:  awssdk.String("_abc123.example.com."),
			Type:  acmtypes.RecordTypeCname,
			Value: awssdk.String("_xyz456.acm-validations.aws."),
		},
	}

	createRRS := c.buildValidationResourceRecordSet(validationOpts)
	deleteRRS := c.buildValidationResourceRecordSet(validationOpts)

	assert.Equal(t, createRRS, deleteRRS)
}

// Split-horizon + weighted routing:
// The weighted record must be sent to both zones. The wrong zone returns "not found".
func TestDeleteWithValidationRecords_SplitHorizonWeightedCleansBothZones(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockACM := services.NewMockACM(ctrl)
	mockRoute53 := services.NewMockRoute53(ctrl)
	m := &defaultCertificateManager{
		acmClient:            mockACM,
		route53Client:        mockRoute53,
		logger:               logr.New(&log.NullLogSink{}),
		clusterName:          "blue-cluster",
		route53RoutingPolicy: config.Route53RoutingPolicyWeighted,
		route53RecordWeight:  100,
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

	mockRoute53.EXPECT().GetHostedZoneID(gomock.Any(), gomock.Eq("app.sub.example.com")).Return(awssdk.String("Z_PRIVATE"), nil)
	mockRoute53.EXPECT().GetPublicHostedZoneID(gomock.Any(), gomock.Eq("app.sub.example.com")).Return(awssdk.String("Z_PUBLIC"), nil)

	// The record was created with weight 50. The controller now runs with weight 100, so the DELETE must carry 50.
	stored := route53types.ResourceRecordSet{
		Name:            awssdk.String("cname-name"),
		Type:            route53types.RRType(acmtypes.RecordTypeCname),
		TTL:             awssdk.Int64(validationRecordTTL),
		SetIdentifier:   awssdk.String("blue-cluster"),
		Weight:          awssdk.Int64(50),
		ResourceRecords: []route53types.ResourceRecord{{Value: awssdk.String("cname-value")}},
	}
	// The private zone holds no record of this cluster, so nothing is deleted there.
	mockRoute53.EXPECT().ListResourceRecordSetsWithContext(gomock.Any(), listInput("Z_PRIVATE")).
		Return(&route53.ListResourceRecordSetsOutput{}, nil)
	mockRoute53.EXPECT().ListResourceRecordSetsWithContext(gomock.Any(), listInput("Z_PUBLIC")).
		Return(&route53.ListResourceRecordSetsOutput{ResourceRecordSets: []route53types.ResourceRecordSet{stored}}, nil)
	mockRoute53.EXPECT().ChangeRecordsWithContext(gomock.Any(), gomock.Eq(&route53.ChangeResourceRecordSetsInput{
		HostedZoneId: awssdk.String("Z_PUBLIC"),
		ChangeBatch: &route53types.ChangeBatch{
			Changes: []route53types.Change{{Action: "DELETE", ResourceRecordSet: &stored}},
		},
	})).Return(&route53.ChangeResourceRecordSetsOutput{}, nil)

	mockACM.EXPECT().DeleteCertificateWithContext(gomock.Any(), gomock.Eq(&acm.DeleteCertificateInput{
		CertificateArn: awssdk.String(arn),
	})).Return(&acm.DeleteCertificateOutput{}, nil)

	err := m.DeleteWithValidationRecords(context.Background(), arn)
	assert.NoError(t, err)
}

type assumeCall struct {
	roleArn    string
	externalID string
}

// fakeCloud implements only GetAssumedRoleRoute53. Any other Cloud method panics on the nil embedded interface.
type fakeCloud struct {
	services.Cloud
	clients map[string]services.Route53 // by role ARN
	err     error
	calls   []assumeCall
}

func (f *fakeCloud) GetAssumedRoleRoute53(_ context.Context, roleArn string, externalID string) (services.Route53, error) {
	f.calls = append(f.calls, assumeCall{roleArn: roleArn, externalID: externalID})
	if f.err != nil {
		return nil, f.err
	}
	return f.clients[roleArn], nil
}

func Test_defaultCertificateManager_route53ForHost(t *testing.T) {
	const (
		roleParent = "arn:aws:iam::111111111111:role/dns"
		roleChild  = "arn:aws:iam::222222222222:role/dns-sub"
		rolePadded = "arn:aws:iam::333333333333:role/dns-padded"
	)
	validationsMap := config.CrossAccountDNSValidationsMap{
		{Domain: "example.com", RoleArn: roleParent, ExternalID: "ext-parent"},
		{Domain: "sub.example.com", RoleArn: roleChild, ExternalID: "ext-child"},
		{Domain: " padded.org ", RoleArn: rolePadded, ExternalID: "ext-padded"},
	}

	tests := []struct {
		name         string
		crossAccount bool
		host         string
		assumeErr    error
		wantOwn      bool
		wantRole     string
		wantExtID    string
		wantErr      string
	}{
		{
			name:         "annotation off uses own client and does not assume a role",
			crossAccount: false,
			host:         "app.example.com",
			wantOwn:      true,
		},
		{
			name:         "annotation on and no map match uses own client",
			crossAccount: true,
			host:         "app.other.org",
			wantOwn:      true,
		},
		{
			name:         "annotation on and match uses assumed client with role and external ID",
			crossAccount: true,
			host:         "app.example.com",
			wantRole:     roleParent,
			wantExtID:    "ext-parent",
		},
		{
			name:         "longest suffix match picks the more specific role",
			crossAccount: true,
			host:         "app.sub.example.com",
			wantRole:     roleChild,
			wantExtID:    "ext-child",
		},
		{
			name:         "domain with surrounding whitespace in the map still matches",
			crossAccount: true,
			host:         "app.padded.org",
			wantRole:     rolePadded,
			wantExtID:    "ext-padded",
		},
		{
			name:         "assume role error is returned with the host",
			crossAccount: true,
			host:         "app.example.com",
			assumeErr:    errors.New("access denied"),
			wantErr:      `assume role failed for domain "app.example.com"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			own := services.NewMockRoute53(ctrl)
			parentClient := services.NewMockRoute53(ctrl)
			childClient := services.NewMockRoute53(ctrl)
			cloud := &fakeCloud{
				clients: map[string]services.Route53{roleParent: parentClient, roleChild: childClient, rolePadded: services.NewMockRoute53(ctrl)},
				err:     tt.assumeErr,
			}
			m := &defaultCertificateManager{
				route53Client:                 own,
				cloud:                         cloud,
				crossAccountDNSValidationsMap: validationsMap,
				logger:                        logr.New(&log.NullLogSink{}),
			}

			got, err := m.route53ForHost(context.Background(), tt.crossAccount, tt.host)

			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				assert.ErrorIs(t, err, tt.assumeErr)
				return
			}
			assert.NoError(t, err)
			if tt.wantOwn {
				assert.Same(t, own, got)
				assert.Empty(t, cloud.calls)
				return
			}
			assert.Equal(t, []assumeCall{{roleArn: tt.wantRole, externalID: tt.wantExtID}}, cloud.calls)
			assert.Same(t, cloud.clients[tt.wantRole], got)
		})
	}
}

func Test_defaultCertificateManager_route53ForHost_defaultRole(t *testing.T) {
	const (
		roleMapped  = "arn:aws:iam::222222222222:role/dns-mapped"
		roleDefault = "arn:aws:iam::333333333333:role/dns-default"
	)
	tests := []struct {
		name         string
		crossAccount bool
		host         string
		wantOwn      bool
		wantCalls    []assumeCall
	}{
		{name: "host without map entry uses the default role", crossAccount: true, host: "app.other.org", wantCalls: []assumeCall{{roleArn: roleDefault, externalID: "ext-default"}}},
		{name: "map entry wins over the default role", crossAccount: true, host: "app.example.com", wantCalls: []assumeCall{{roleArn: roleMapped, externalID: "ext-mapped"}}},
		{name: "not opted in uses the own account", crossAccount: false, host: "app.other.org", wantOwn: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			own := services.NewMockRoute53(ctrl)
			cloud := &fakeCloud{clients: map[string]services.Route53{roleMapped: services.NewMockRoute53(ctrl), roleDefault: services.NewMockRoute53(ctrl)}}
			m := &defaultCertificateManager{
				route53Client:                    own,
				cloud:                            cloud,
				crossAccountDNSValidationsMap:    config.CrossAccountDNSValidationsMap{{Domain: "example.com", RoleArn: roleMapped, ExternalID: "ext-mapped"}},
				defaultCrossAccountDNSValidation: config.CrossAccountDNSValidation{RoleArn: roleDefault, ExternalID: "ext-default"},
				logger:                           logr.New(&log.NullLogSink{}),
			}

			got, err := m.route53ForHost(context.Background(), tt.crossAccount, tt.host)

			assert.NoError(t, err)
			assert.Equal(t, tt.wantCalls, cloud.calls)
			if tt.wantOwn {
				assert.Same(t, own, got)
				return
			}
			assert.Same(t, cloud.clients[tt.wantCalls[0].roleArn], got)
		})
	}
}

func TestCreateWithValidationRecords_DefaultRoleWithEmptyMap(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	roleClient := services.NewMockRoute53(ctrl)
	cloud := &fakeCloud{clients: map[string]services.Route53{testRoleARN: roleClient}}
	m, mockACM, _ := newCreateTestManager(ctrl, cloud, nil)
	m.defaultCrossAccountDNSValidation = config.CrossAccountDNSValidation{RoleArn: testRoleARN}

	roleClient.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.other.org").Return(awssdk.String("Z111"), nil)
	expectRequestAndDescribe(mockACM, "app.other.org")
	roleClient.EXPECT().ChangeRecordsWithContext(gomock.Any(), changeFor("Z111", "CREATE", "_app.other.org")).
		Return(&route53.ChangeResourceRecordSetsOutput{}, nil)

	_, err := m.CreateWithValidationRecords(context.Background(), newTestCertModel(true, "app.other.org"))

	assert.NoError(t, err)
}

func TestCreateWithValidationRecords_DefaultRoleWithoutZone(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	roleClient := services.NewMockRoute53(ctrl)
	cloud := &fakeCloud{clients: map[string]services.Route53{testRoleARN: roleClient}}
	m, _, _ := newCreateTestManager(ctrl, cloud, nil)
	m.defaultCrossAccountDNSValidation = config.CrossAccountDNSValidation{RoleArn: testRoleARN}

	roleClient.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.other.org").Return(nil, errors.New(`no public Route 53 hosted zone found for "app.other.org"`))

	_, err := m.CreateWithValidationRecords(context.Background(), newTestCertModel(true, "app.other.org"))

	assert.ErrorContains(t, err, "pre-check failed for domain \"app.other.org\"")
	assert.NotContains(t, err.Error(), "matched no --cross-account-dns-validations-map entry")
}

const (
	testCertARN = "arn:aws:acm:us-east-1:123456789012:certificate/new"
	testRoleARN = "arn:aws:iam::111111111111:role/dns"
)

func newTestCertModel(crossAccount bool, domain string, sans ...string) *acmModel.Certificate {
	stack := core.NewDefaultStack(core.StackID{Namespace: "ns", Name: "ing"})
	return acmModel.NewCertificate(stack, "cert", acmModel.CertificateSpec{
		Type:                    acmtypes.CertificateTypeAmazonIssued,
		DomainName:              domain,
		SubjectAlternativeNames: sans,
		ValidationMethod:        acmtypes.ValidationMethodDns,
		CrossAccount:            crossAccount,
	})
}

// testValidationOptions returns one DNS validation option per host, with record name "_<host>".
func testValidationOptions(hosts ...string) []acmtypes.DomainValidation {
	var opts []acmtypes.DomainValidation
	for _, h := range hosts {
		opts = append(opts, acmtypes.DomainValidation{
			ValidationMethod: acmtypes.ValidationMethodDns,
			DomainName:       awssdk.String(h),
			ResourceRecord: &acmtypes.ResourceRecord{
				Name:  awssdk.String("_" + h),
				Value: awssdk.String("value-" + h),
				Type:  acmtypes.RecordTypeCname,
			},
		})
	}
	return opts
}

// newCreateTestManager returns a manager wired to mocks; the tracking provider accepts any call.
func newCreateTestManager(ctrl *gomock.Controller, cloud services.Cloud, validationsMap config.CrossAccountDNSValidationsMap) (*defaultCertificateManager, *services.MockACM, *services.MockRoute53) {
	mockACM := services.NewMockACM(ctrl)
	own := services.NewMockRoute53(ctrl)
	tp := tracking.NewMockProvider(ctrl)
	tp.EXPECT().ResourceTags(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[string]string{}).AnyTimes()
	m := &defaultCertificateManager{
		acmClient:                     mockACM,
		route53Client:                 own,
		cloud:                         cloud,
		crossAccountDNSValidationsMap: validationsMap,
		trackingProvider:              tp,
		logger:                        logr.New(&log.NullLogSink{}),
	}
	return m, mockACM, own
}

func expectRequestAndDescribe(mockACM *services.MockACM, hosts ...string) {
	mockACM.EXPECT().RequestCertificateWithContext(gomock.Any(), gomock.Any()).
		Return(&acm.RequestCertificateOutput{CertificateArn: awssdk.String(testCertARN)}, nil)
	mockACM.EXPECT().DescribeCertificateWithContext(gomock.Any(), gomock.Any()).
		Return(&acm.DescribeCertificateOutput{Certificate: &acmtypes.CertificateDetail{
			DomainValidationOptions: testValidationOptions(hosts...),
		}}, nil)
}

// changeFor matches a ChangeResourceRecordSets call for the given zone, action and record name.
func changeFor(zoneID string, action route53types.ChangeAction, recordName string) gomock.Matcher {
	return changeMatcher{zoneID: zoneID, action: action, recordName: recordName}
}

type changeMatcher struct {
	zoneID     string
	action     route53types.ChangeAction
	recordName string
}

func (c changeMatcher) Matches(x interface{}) bool {
	in, ok := x.(*route53.ChangeResourceRecordSetsInput)
	if !ok || awssdk.ToString(in.HostedZoneId) != c.zoneID || len(in.ChangeBatch.Changes) != 1 {
		return false
	}
	ch := in.ChangeBatch.Changes[0]
	return ch.Action == c.action && awssdk.ToString(ch.ResourceRecordSet.Name) == c.recordName
}

func (c changeMatcher) String() string {
	return "change " + string(c.action) + " " + c.recordName + " in zone " + c.zoneID
}

func TestCreateWithValidationRecords_CrossAccountWithEmptyMapErrors(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	// Mocks have no expectations, so any AWS call fails the test.
	m, _, _ := newCreateTestManager(ctrl, &fakeCloud{}, nil)

	_, err := m.CreateWithValidationRecords(context.Background(), newTestCertModel(true, "app.example.com"))

	assert.ErrorContains(t, err, "--cross-account-dns-validations-map is empty")
}

func TestCreateWithValidationRecords_MappedHostUsesRoleClient(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	roleClient := services.NewMockRoute53(ctrl)
	cloud := &fakeCloud{clients: map[string]services.Route53{testRoleARN: roleClient}}
	m, mockACM, _ := newCreateTestManager(ctrl, cloud, config.CrossAccountDNSValidationsMap{
		{Domain: "example.com", RoleArn: testRoleARN, ExternalID: "ext"},
	})

	roleClient.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z111"), nil)
	expectRequestAndDescribe(mockACM, "app.example.com")
	roleClient.EXPECT().ChangeRecordsWithContext(gomock.Any(), changeFor("Z111", "CREATE", "_app.example.com")).
		Return(&route53.ChangeResourceRecordSetsOutput{}, nil)

	status, err := m.CreateWithValidationRecords(context.Background(), newTestCertModel(true, "app.example.com"))

	assert.NoError(t, err)
	assert.Equal(t, testCertARN, status.CertificateARN)
	// The client is requested twice: for the pre-check, and again right before the record is written.
	assert.Equal(t, []assumeCall{{roleArn: testRoleARN, externalID: "ext"}, {roleArn: testRoleARN, externalID: "ext"}}, cloud.calls)
}

func TestCreateWithValidationRecords_EachHostUsesItsOwnClient(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	roleClient := services.NewMockRoute53(ctrl)
	cloud := &fakeCloud{clients: map[string]services.Route53{testRoleARN: roleClient}}
	m, mockACM, own := newCreateTestManager(ctrl, cloud, config.CrossAccountDNSValidationsMap{
		{Domain: "example.com", RoleArn: testRoleARN},
	})

	roleClient.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z111"), nil)
	own.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.other.org").Return(awssdk.String("Z999"), nil)
	expectRequestAndDescribe(mockACM, "app.example.com", "app.other.org")
	roleClient.EXPECT().ChangeRecordsWithContext(gomock.Any(), changeFor("Z111", "CREATE", "_app.example.com")).
		Return(&route53.ChangeResourceRecordSetsOutput{}, nil)
	own.EXPECT().ChangeRecordsWithContext(gomock.Any(), changeFor("Z999", "CREATE", "_app.other.org")).
		Return(&route53.ChangeResourceRecordSetsOutput{}, nil)

	_, err := m.CreateWithValidationRecords(context.Background(), newTestCertModel(true, "app.example.com", "app.other.org"))

	assert.NoError(t, err)
}

func TestCreateWithValidationRecords_MappedHostWithoutPublicZoneFailsPreCheck(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	roleClient := services.NewMockRoute53(ctrl)
	cloud := &fakeCloud{clients: map[string]services.Route53{testRoleARN: roleClient}}
	// No RequestCertificate expectation: calling it fails the test.
	m, _, _ := newCreateTestManager(ctrl, cloud, config.CrossAccountDNSValidationsMap{
		{Domain: "example.com", RoleArn: testRoleARN},
	})

	roleClient.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(nil, errors.New("no hosted zone found"))

	_, err := m.CreateWithValidationRecords(context.Background(), newTestCertModel(true, "app.example.com"))

	assert.ErrorContains(t, err, "pre-check failed")
}

func TestCreateWithValidationRecords_UnmappedHostWithoutOwnZoneNamesMap(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	roleClient := services.NewMockRoute53(ctrl)
	cloud := &fakeCloud{clients: map[string]services.Route53{testRoleARN: roleClient}}
	m, _, own := newCreateTestManager(ctrl, cloud, config.CrossAccountDNSValidationsMap{
		{Domain: "example.com", RoleArn: testRoleARN},
	})

	own.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.other.org").Return(nil, errors.New(`no public Route 53 hosted zone found for "app.other.org"`))

	_, err := m.CreateWithValidationRecords(context.Background(), newTestCertModel(true, "app.other.org"))

	assert.ErrorContains(t, err, "pre-check failed for domain \"app.other.org\"")
	assert.ErrorContains(t, err, "matched no --cross-account-dns-validations-map entry")
}

func TestCreateWithValidationRecords_WeightedRoutingWithMappedHost(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	roleClient := services.NewMockRoute53(ctrl)
	cloud := &fakeCloud{clients: map[string]services.Route53{testRoleARN: roleClient}}
	m, mockACM, _ := newCreateTestManager(ctrl, cloud, config.CrossAccountDNSValidationsMap{
		{Domain: "example.com", RoleArn: testRoleARN},
	})
	m.clusterName = "blue-cluster"
	m.route53RoutingPolicy = config.Route53RoutingPolicyWeighted
	m.route53RecordWeight = 50

	roleClient.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z111"), nil)
	expectRequestAndDescribe(mockACM, "app.example.com")
	var got *route53.ChangeResourceRecordSetsInput
	roleClient.EXPECT().ChangeRecordsWithContext(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, in *route53.ChangeResourceRecordSetsInput) (*route53.ChangeResourceRecordSetsOutput, error) {
			got = in
			return &route53.ChangeResourceRecordSetsOutput{}, nil
		})

	_, err := m.CreateWithValidationRecords(context.Background(), newTestCertModel(true, "app.example.com"))

	assert.NoError(t, err)
	rrs := got.ChangeBatch.Changes[0].ResourceRecordSet
	assert.Equal(t, "blue-cluster", awssdk.ToString(rrs.SetIdentifier))
	assert.Equal(t, int64(50), awssdk.ToInt64(rrs.Weight))
}

func TestCreateWithValidationRecords_CrossAccountFalseUsesOwnClientOnly(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	roleClient := services.NewMockRoute53(ctrl) // no expectations
	cloud := &fakeCloud{clients: map[string]services.Route53{testRoleARN: roleClient}}
	m, mockACM, own := newCreateTestManager(ctrl, cloud, config.CrossAccountDNSValidationsMap{
		{Domain: "example.com", RoleArn: testRoleARN},
	})

	own.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z999"), nil)
	expectRequestAndDescribe(mockACM, "app.example.com")
	own.EXPECT().ChangeRecordsWithContext(gomock.Any(), changeFor("Z999", "CREATE", "_app.example.com")).
		Return(&route53.ChangeResourceRecordSetsOutput{}, nil)

	_, err := m.CreateWithValidationRecords(context.Background(), newTestCertModel(false, "app.example.com"))

	assert.NoError(t, err)
	assert.Empty(t, cloud.calls)
}

func Test_defaultCertificateManager_deleteCrossAccountValidationRecords(t *testing.T) {
	mapped := config.CrossAccountDNSValidationsMap{{Domain: "example.com", RoleArn: testRoleARN, ExternalID: "ext"}}
	nonDNS := testValidationOptions("app.example.com")
	nonDNS[0].ValidationMethod = acmtypes.ValidationMethodEmail
	nilRecord := testValidationOptions("app.example.com")
	nilRecord[0].ResourceRecord = nil

	okOutput := &route53.ChangeResourceRecordSetsOutput{}
	tests := []struct {
		name      string
		validMap  config.CrossAccountDNSValidationsMap
		options   []acmtypes.DomainValidation
		assumeErr error
		setup     func(role *services.MockRoute53)
		wantCalls []assumeCall
		wantErr   string
	}{
		{
			name:     "empty map makes no calls",
			validMap: nil,
			options:  testValidationOptions("app.example.com"),
		},
		{
			name:     "mapped host is deleted with the role client",
			validMap: mapped,
			options:  testValidationOptions("app.example.com"),
			setup: func(role *services.MockRoute53) {
				role.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z111"), nil)
				role.EXPECT().ChangeRecordsWithContext(gomock.Any(), changeFor("Z111", "DELETE", "_app.example.com")).Return(okOutput, nil)
			},
			wantCalls: []assumeCall{{roleArn: testRoleARN, externalID: "ext"}},
		},
		{
			name:     "unmapped host is skipped",
			validMap: mapped,
			options:  testValidationOptions("app.other.org"),
		},
		{
			name:     "no zone in the role account is skipped without error",
			validMap: mapped,
			options:  testValidationOptions("app.example.com"),
			setup: func(role *services.MockRoute53) {
				role.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(nil, errors.New("no hosted zone found"))
			},
			wantCalls: []assumeCall{{roleArn: testRoleARN, externalID: "ext"}},
		},
		{
			name:      "assume role error is skipped and no error is returned",
			validMap:  mapped,
			options:   testValidationOptions("app.example.com"),
			assumeErr: errors.New("access denied"),
			wantCalls: []assumeCall{{roleArn: testRoleARN, externalID: "ext"}},
		},
		{
			name:     "delete not found is ignored",
			validMap: mapped,
			options:  testValidationOptions("app.example.com"),
			setup: func(role *services.MockRoute53) {
				role.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z111"), nil)
				role.EXPECT().ChangeRecordsWithContext(gomock.Any(), gomock.Any()).
					Return(nil, errors.New("InvalidChangeBatch: record set was not found"))
			},
			wantCalls: []assumeCall{{roleArn: testRoleARN, externalID: "ext"}},
		},
		{
			name:     "record reused for another certificate is ignored",
			validMap: mapped,
			options:  testValidationOptions("app.example.com"),
			setup: func(role *services.MockRoute53) {
				role.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z111"), nil)
				role.EXPECT().ChangeRecordsWithContext(gomock.Any(), gomock.Any()).
					Return(nil, errors.New("InvalidChangeBatch: values provided do not match the current values"))
			},
			wantCalls: []assumeCall{{roleArn: testRoleARN, externalID: "ext"}},
		},
		{
			name:     "other delete errors are logged and skipped",
			validMap: mapped,
			options:  testValidationOptions("app.example.com"),
			setup: func(role *services.MockRoute53) {
				role.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z111"), nil)
				role.EXPECT().ChangeRecordsWithContext(gomock.Any(), gomock.Any()).Return(nil, errors.New("throttled"))
			},
			wantCalls: []assumeCall{{roleArn: testRoleARN, externalID: "ext"}},
		},
		{
			name:     "non-DNS option is skipped",
			validMap: mapped,
			options:  nonDNS,
		},
		{
			name:     "nil resource record is skipped",
			validMap: mapped,
			options:  nilRecord,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			role := services.NewMockRoute53(ctrl)
			cloud := &fakeCloud{clients: map[string]services.Route53{testRoleARN: role}, err: tt.assumeErr}
			// Own client and ACM mocks have no expectations: any call fails the test.
			m, _, _ := newCreateTestManager(ctrl, cloud, tt.validMap)
			if tt.setup != nil {
				tt.setup(role)
			}

			err := m.deleteCrossAccountValidationRecords(context.Background(), tt.options)

			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tt.wantCalls, cloud.calls)
		})
	}
}

func TestDeleteWithValidationRecords_MappedAndOwnAccountHosts(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	role := services.NewMockRoute53(ctrl)
	cloud := &fakeCloud{clients: map[string]services.Route53{testRoleARN: role}}
	m, mockACM, own := newCreateTestManager(ctrl, cloud, config.CrossAccountDNSValidationsMap{
		{Domain: "example.com", RoleArn: testRoleARN},
	})

	mockACM.EXPECT().DescribeCertificateWithContext(gomock.Any(), gomock.Any()).
		Return(&acm.DescribeCertificateOutput{Certificate: &acmtypes.CertificateDetail{
			DomainValidationOptions: testValidationOptions("app.example.com", "app.other.org"),
		}}, nil)

	// The role client deletes the mapped host; the own client must not touch it.
	role.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z111"), nil)
	role.EXPECT().ChangeRecordsWithContext(gomock.Any(), changeFor("Z111", "DELETE", "_app.example.com")).Return(&route53.ChangeResourceRecordSetsOutput{}, nil)
	// The own-account loop runs for every DNS option, and then deletes the second host.
	own.EXPECT().GetHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z_OWN_1"), nil)
	own.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z_OWN_1"), nil)
	own.EXPECT().ChangeRecordsWithContext(gomock.Any(), changeFor("Z_OWN_1", "DELETE", "_app.example.com")).
		Return(nil, errors.New("record not found"))
	own.EXPECT().GetHostedZoneID(gomock.Any(), "app.other.org").Return(awssdk.String("Z999"), nil)
	own.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.other.org").Return(awssdk.String("Z999"), nil)
	own.EXPECT().ChangeRecordsWithContext(gomock.Any(), changeFor("Z999", "DELETE", "_app.other.org")).
		Return(&route53.ChangeResourceRecordSetsOutput{}, nil)
	mockACM.EXPECT().DeleteCertificateWithContext(gomock.Any(), gomock.Any()).Return(&acm.DeleteCertificateOutput{}, nil)

	err := m.DeleteWithValidationRecords(context.Background(), testCertARN)

	assert.NoError(t, err)
}

func TestDeleteWithValidationRecords_CrossAccountAssumeFailureSkipsAndDeletesCertificate(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	cloud := &fakeCloud{err: errors.New("access denied")}
	m, mockACM, own := newCreateTestManager(ctrl, cloud, config.CrossAccountDNSValidationsMap{
		{Domain: "example.com", RoleArn: testRoleARN},
	})

	mockACM.EXPECT().DescribeCertificateWithContext(gomock.Any(), gomock.Any()).
		Return(&acm.DescribeCertificateOutput{Certificate: &acmtypes.CertificateDetail{
			DomainValidationOptions: testValidationOptions("app.example.com"),
		}}, nil)
	// The failed AssumeRole is skipped; the own-account loop still runs and the certificate is deleted.
	own.EXPECT().GetHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z_OWN_1"), nil)
	own.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z_OWN_1"), nil)
	own.EXPECT().ChangeRecordsWithContext(gomock.Any(), changeFor("Z_OWN_1", "DELETE", "_app.example.com")).
		Return(nil, errors.New("record not found"))
	mockACM.EXPECT().DeleteCertificateWithContext(gomock.Any(), gomock.Any()).Return(&acm.DeleteCertificateOutput{}, nil)

	err := m.DeleteWithValidationRecords(context.Background(), testCertARN)

	assert.NoError(t, err)
	assert.Len(t, cloud.calls, 1)
}

func TestDeleteWithValidationRecords_MappedDeleteFailureStillDeletesCertificate(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	role := services.NewMockRoute53(ctrl)
	cloud := &fakeCloud{clients: map[string]services.Route53{testRoleARN: role}}
	m, mockACM, own := newCreateTestManager(ctrl, cloud, config.CrossAccountDNSValidationsMap{
		{Domain: "example.com", RoleArn: testRoleARN},
	})

	mockACM.EXPECT().DescribeCertificateWithContext(gomock.Any(), gomock.Any()).
		Return(&acm.DescribeCertificateOutput{Certificate: &acmtypes.CertificateDetail{
			DomainValidationOptions: testValidationOptions("app.example.com"),
		}}, nil)
	// The mapped-account DELETE is denied. The own-account loop and the certificate delete still run.
	role.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z111"), nil)
	role.EXPECT().ChangeRecordsWithContext(gomock.Any(), changeFor("Z111", "DELETE", "_app.example.com")).
		Return(nil, errors.New("AccessDenied"))
	own.EXPECT().GetHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z_OWN_1"), nil)
	own.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z_OWN_1"), nil)
	own.EXPECT().ChangeRecordsWithContext(gomock.Any(), changeFor("Z_OWN_1", "DELETE", "_app.example.com")).
		Return(nil, errors.New("record not found"))
	mockACM.EXPECT().DeleteCertificateWithContext(gomock.Any(), gomock.Any()).Return(&acm.DeleteCertificateOutput{}, nil)

	err := m.DeleteWithValidationRecords(context.Background(), testCertARN)

	assert.NoError(t, err)
}

// listInput is the ListResourceRecordSets request for the validation record "cname-name" in a zone.
func listInput(zoneID string) *route53.ListResourceRecordSetsInput {
	return &route53.ListResourceRecordSetsInput{
		HostedZoneId:    awssdk.String(zoneID),
		StartRecordName: awssdk.String("cname-name"),
		StartRecordType: route53types.RRType(acmtypes.RecordTypeCname),
		MaxItems:        awssdk.Int32(listRecordsPageSize),
	}
}

func Test_defaultCertificateManager_deleteValidationRecord_weighted(t *testing.T) {
	opts := acmtypes.DomainValidation{
		ValidationMethod: acmtypes.ValidationMethodDns,
		DomainName:       awssdk.String("app.example.com"),
		ResourceRecord: &acmtypes.ResourceRecord{
			Name:  awssdk.String("cname-name"),
			Value: awssdk.String("cname-value"),
			Type:  acmtypes.RecordTypeCname,
		},
	}
	record := func(name, setID, value string, weight int64) route53types.ResourceRecordSet {
		rr := route53types.ResourceRecordSet{
			Name:            awssdk.String(name),
			Type:            route53types.RRType(acmtypes.RecordTypeCname),
			TTL:             awssdk.Int64(300),
			Weight:          awssdk.Int64(weight),
			ResourceRecords: []route53types.ResourceRecord{{Value: awssdk.String(value)}},
		}
		if setID != "" {
			rr.SetIdentifier = awssdk.String(setID)
		}
		return rr
	}
	deleteOf := func(rr route53types.ResourceRecordSet) *route53.ChangeResourceRecordSetsInput {
		return &route53.ChangeResourceRecordSetsInput{
			HostedZoneId: awssdk.String("Z1"),
			ChangeBatch:  &route53types.ChangeBatch{Changes: []route53types.Change{{Action: "DELETE", ResourceRecordSet: &rr}}},
		}
	}
	// currentRecord is what the current config (cluster blue, weight 100) would build.
	currentRecord := route53types.ResourceRecordSet{
		Name:            awssdk.String("cname-name"),
		Type:            route53types.RRType(acmtypes.RecordTypeCname),
		TTL:             awssdk.Int64(validationRecordTTL),
		SetIdentifier:   awssdk.String("blue"),
		Weight:          awssdk.Int64(100),
		ResourceRecords: []route53types.ResourceRecord{{Value: awssdk.String("cname-value")}},
	}
	blue50 := record("cname-name.", "blue", "cname-value.", 50)

	tests := []struct {
		name    string
		setup   func(r *services.MockRoute53)
		wantErr string
	}{
		{
			name: "deletes the record of this cluster with its stored weight",
			setup: func(r *services.MockRoute53) {
				r.EXPECT().ListResourceRecordSetsWithContext(gomock.Any(), listInput("Z1")).Return(&route53.ListResourceRecordSetsOutput{
					ResourceRecordSets: []route53types.ResourceRecordSet{
						record("cname-name.", "green", "cname-value.", 70),
						blue50,
					},
				}, nil)
				r.EXPECT().ChangeRecordsWithContext(gomock.Any(), gomock.Eq(deleteOf(blue50))).Return(&route53.ChangeResourceRecordSetsOutput{}, nil)
			},
		},
		{
			name: "no record of this cluster: nothing is deleted",
			setup: func(r *services.MockRoute53) {
				r.EXPECT().ListResourceRecordSetsWithContext(gomock.Any(), listInput("Z1")).Return(&route53.ListResourceRecordSetsOutput{
					ResourceRecordSets: []route53types.ResourceRecordSet{record("cname-name.", "green", "cname-value.", 70)},
				}, nil)
			},
		},
		{
			name: "record of this cluster with another value is not deleted",
			setup: func(r *services.MockRoute53) {
				r.EXPECT().ListResourceRecordSetsWithContext(gomock.Any(), listInput("Z1")).Return(&route53.ListResourceRecordSetsOutput{
					ResourceRecordSets: []route53types.ResourceRecordSet{record("cname-name.", "blue", "other-value.", 50)},
				}, nil)
			},
		},
		{
			name: "reading stops at a record with another name",
			setup: func(r *services.MockRoute53) {
				r.EXPECT().ListResourceRecordSetsWithContext(gomock.Any(), listInput("Z1")).Return(&route53.ListResourceRecordSetsOutput{
					ResourceRecordSets: []route53types.ResourceRecordSet{record("other-name.", "blue", "cname-value.", 50)},
				}, nil)
			},
		},
		{
			name: "follows the next page",
			setup: func(r *services.MockRoute53) {
				r.EXPECT().ListResourceRecordSetsWithContext(gomock.Any(), listInput("Z1")).Return(&route53.ListResourceRecordSetsOutput{
					ResourceRecordSets:   []route53types.ResourceRecordSet{record("cname-name.", "green", "cname-value.", 70)},
					IsTruncated:          true,
					NextRecordName:       awssdk.String("cname-name."),
					NextRecordType:       route53types.RRType(acmtypes.RecordTypeCname),
					NextRecordIdentifier: awssdk.String("zulu"),
				}, nil)
				page2 := listInput("Z1")
				page2.StartRecordName = awssdk.String("cname-name.")
				page2.StartRecordIdentifier = awssdk.String("zulu")
				r.EXPECT().ListResourceRecordSetsWithContext(gomock.Any(), page2).Return(&route53.ListResourceRecordSetsOutput{
					ResourceRecordSets: []route53types.ResourceRecordSet{blue50},
				}, nil)
				r.EXPECT().ChangeRecordsWithContext(gomock.Any(), gomock.Eq(deleteOf(blue50))).Return(&route53.ChangeResourceRecordSetsOutput{}, nil)
			},
		},
		{
			name: "list error falls back to the record built from the current settings",
			setup: func(r *services.MockRoute53) {
				r.EXPECT().ListResourceRecordSetsWithContext(gomock.Any(), listInput("Z1")).Return(nil, errors.New("AccessDenied"))
				r.EXPECT().ChangeRecordsWithContext(gomock.Any(), gomock.Eq(deleteOf(currentRecord))).Return(&route53.ChangeResourceRecordSetsOutput{}, nil)
			},
		},
		{
			name: "delete error is returned",
			setup: func(r *services.MockRoute53) {
				r.EXPECT().ListResourceRecordSetsWithContext(gomock.Any(), listInput("Z1")).Return(&route53.ListResourceRecordSetsOutput{
					ResourceRecordSets: []route53types.ResourceRecordSet{blue50},
				}, nil)
				r.EXPECT().ChangeRecordsWithContext(gomock.Any(), gomock.Any()).Return(nil, errors.New("throttled"))
			},
			wantErr: "throttled",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			r := services.NewMockRoute53(ctrl)
			m := &defaultCertificateManager{
				logger:               logr.New(&log.NullLogSink{}),
				clusterName:          "blue",
				route53RoutingPolicy: config.Route53RoutingPolicyWeighted,
				route53RecordWeight:  100,
			}
			tt.setup(r)

			err := m.deleteValidationRecord(context.Background(), r, awssdk.String("Z1"), opts)

			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func Test_defaultCertificateManager_deleteValidationRecord_simpleDoesNotList(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	r := services.NewMockRoute53(ctrl) // a ListResourceRecordSets call has no expectation and fails the test
	m := &defaultCertificateManager{logger: logr.New(&log.NullLogSink{})}
	r.EXPECT().ChangeRecordsWithContext(gomock.Any(), changeFor("Z1", "DELETE", "_app.example.com")).Return(&route53.ChangeResourceRecordSetsOutput{}, nil)

	err := m.deleteValidationRecord(context.Background(), r, awssdk.String("Z1"), testValidationOptions("app.example.com")[0])

	assert.NoError(t, err)
}

func Test_defaultCertificateManager_EnsureValidationRecords(t *testing.T) {
	mapped := config.CrossAccountDNSValidationsMap{{Domain: "example.com", RoleArn: testRoleARN, ExternalID: "ext"}}
	okOutput := &route53.ChangeResourceRecordSetsOutput{}
	nonDNS := testValidationOptions("app.example.com")
	nonDNS[0].ValidationMethod = acmtypes.ValidationMethodEmail
	nilRecord := testValidationOptions("app.example.com")
	nilRecord[0].ResourceRecord = nil
	success := testValidationOptions("app.example.com")
	success[0].ValidationStatus = acmtypes.DomainStatusSuccess

	type env struct {
		acm  *services.MockACM
		role *services.MockRoute53
		own  *services.MockRoute53
	}
	tests := []struct {
		name         string
		crossAccount bool
		assumeErr    error
		options      []acmtypes.DomainValidation
		describeErr  error
		setup        func(e env)
		wantErr      string
		wantAssumes  int
	}{
		{
			name:         "mapped host: zone lookup and CREATE go to the assumed-role client",
			crossAccount: true,
			options:      testValidationOptions("app.example.com"),
			setup: func(e env) {
				e.role.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z111"), nil)
				e.role.EXPECT().ChangeRecordsWithContext(gomock.Any(), changeFor("Z111", "CREATE", "_app.example.com")).Return(okOutput, nil)
			},
			wantAssumes: 1,
		},
		{
			name:         "annotation off: own client is used even for a mapped domain",
			crossAccount: false,
			options:      testValidationOptions("app.example.com"),
			setup: func(e env) {
				e.own.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z999"), nil)
				e.own.EXPECT().ChangeRecordsWithContext(gomock.Any(), changeFor("Z999", "CREATE", "_app.example.com")).Return(okOutput, nil)
			},
		},
		{
			name:         "no map match: own client is used",
			crossAccount: true,
			options:      testValidationOptions("app.other.org"),
			setup: func(e env) {
				e.own.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.other.org").Return(awssdk.String("Z999"), nil)
				e.own.EXPECT().ChangeRecordsWithContext(gomock.Any(), changeFor("Z999", "CREATE", "_app.other.org")).Return(okOutput, nil)
			},
		},
		{
			name:         "two hosts, one mapped: each uses its own client",
			crossAccount: true,
			options:      testValidationOptions("app.example.com", "app.other.org"),
			setup: func(e env) {
				e.role.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z111"), nil)
				e.role.EXPECT().ChangeRecordsWithContext(gomock.Any(), changeFor("Z111", "CREATE", "_app.example.com")).Return(okOutput, nil)
				e.own.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.other.org").Return(awssdk.String("Z999"), nil)
				e.own.EXPECT().ChangeRecordsWithContext(gomock.Any(), changeFor("Z999", "CREATE", "_app.other.org")).Return(okOutput, nil)
			},
			wantAssumes: 1,
		},
		{
			name:         "record already exists is skipped without error",
			crossAccount: true,
			options:      testValidationOptions("app.example.com"),
			setup: func(e env) {
				e.role.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z111"), nil)
				e.role.EXPECT().ChangeRecordsWithContext(gomock.Any(), gomock.Any()).
					Return(nil, errors.New("Tried to create resource record set but it already exists"))
			},
			wantAssumes: 1,
		},
		{
			name:         "non-DNS option is skipped",
			crossAccount: true,
			options:      nonDNS,
		},
		{
			name:         "nil resource record is skipped",
			crossAccount: true,
			options:      nilRecord,
		},
		{
			name:         "option with status SUCCESS is written too",
			crossAccount: true,
			options:      success,
			setup: func(e env) {
				e.role.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z111"), nil)
				e.role.EXPECT().ChangeRecordsWithContext(gomock.Any(), changeFor("Z111", "CREATE", "_app.example.com")).Return(okOutput, nil)
			},
			wantAssumes: 1,
		},
		{
			name:         "no public zone is skipped without error",
			crossAccount: true,
			options:      testValidationOptions("app.example.com"),
			setup: func(e env) {
				e.role.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(nil, errors.New("no hosted zone found"))
			},
			wantAssumes: 1,
		},
		{
			name:         "AssumeRole failure is skipped without error",
			crossAccount: true,
			assumeErr:    errors.New("access denied"),
			options:      testValidationOptions("app.example.com"),
			wantAssumes:  1,
		},
		{
			name:         "DescribeCertificate failure is skipped without error",
			crossAccount: true,
			describeErr:  errors.New("describe throttled"),
		},
		{
			name:         "other CREATE error is skipped without error",
			crossAccount: true,
			options:      testValidationOptions("app.example.com"),
			setup: func(e env) {
				e.role.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z111"), nil)
				e.role.EXPECT().ChangeRecordsWithContext(gomock.Any(), gomock.Any()).Return(nil, errors.New("Throttling: rate exceeded"))
			},
			wantAssumes: 1,
		},
		{
			name:         "failing first host does not stop the next host",
			crossAccount: true,
			options:      testValidationOptions("app.example.com", "app.other.org"),
			setup: func(e env) {
				e.role.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(nil, errors.New("no hosted zone found"))
				e.own.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.other.org").Return(awssdk.String("Z999"), nil)
				e.own.EXPECT().ChangeRecordsWithContext(gomock.Any(), changeFor("Z999", "CREATE", "_app.other.org")).Return(okOutput, nil)
			},
			wantAssumes: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			role := services.NewMockRoute53(ctrl)
			cloud := &fakeCloud{clients: map[string]services.Route53{testRoleARN: role}, err: tt.assumeErr}
			m, mockACM, own := newCreateTestManager(ctrl, cloud, mapped)
			mockACM.EXPECT().DescribeCertificateWithContext(gomock.Any(), &acm.DescribeCertificateInput{CertificateArn: awssdk.String(testCertARN)}).
				Return(&acm.DescribeCertificateOutput{Certificate: &acmtypes.CertificateDetail{DomainValidationOptions: tt.options}}, tt.describeErr)
			if tt.setup != nil {
				tt.setup(env{acm: mockACM, role: role, own: own})
			}

			err := m.EnsureValidationRecords(context.Background(), newTestCertModel(tt.crossAccount, "app.example.com"), testCertARN)

			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
			} else {
				assert.NoError(t, err)
			}
			assert.Len(t, cloud.calls, tt.wantAssumes)
		})
	}
}

func Test_defaultCertificateManager_EnsureValidationRecords_weighted(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	role := services.NewMockRoute53(ctrl)
	cloud := &fakeCloud{clients: map[string]services.Route53{testRoleARN: role}}
	m, mockACM, _ := newCreateTestManager(ctrl, cloud, config.CrossAccountDNSValidationsMap{{Domain: "example.com", RoleArn: testRoleARN}})
	m.clusterName = "blue-cluster"
	m.route53RoutingPolicy = config.Route53RoutingPolicyWeighted
	m.route53RecordWeight = 50
	mockACM.EXPECT().DescribeCertificateWithContext(gomock.Any(), gomock.Any()).
		Return(&acm.DescribeCertificateOutput{Certificate: &acmtypes.CertificateDetail{DomainValidationOptions: testValidationOptions("app.example.com")}}, nil)
	role.EXPECT().GetPublicHostedZoneID(gomock.Any(), "app.example.com").Return(awssdk.String("Z111"), nil)
	var got *route53.ChangeResourceRecordSetsInput
	role.EXPECT().ChangeRecordsWithContext(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, in *route53.ChangeResourceRecordSetsInput) (*route53.ChangeResourceRecordSetsOutput, error) {
			got = in
			return &route53.ChangeResourceRecordSetsOutput{}, nil
		})

	err := m.EnsureValidationRecords(context.Background(), newTestCertModel(true, "app.example.com"), testCertARN)

	assert.NoError(t, err)
	rrs := got.ChangeBatch.Changes[0].ResourceRecordSet
	assert.Equal(t, "blue-cluster", awssdk.ToString(rrs.SetIdentifier))
	assert.Equal(t, int64(50), awssdk.ToInt64(rrs.Weight))
}
