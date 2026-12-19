package aws

import (
	"context"
	"strings"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	route53types "github.com/aws/aws-sdk-go-v2/service/route53/types"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/aws/services"
)

// ValidationRecordManager lists and deletes ACM validation CNAME records in the public hosted zone of a domain.
type ValidationRecordManager interface {
	// ListValidationRecords returns the CNAME records whose name ends with ".<host>".
	ListValidationRecords(ctx context.Context, host string) ([]route53types.ResourceRecordSet, error)
	// DeleteValidationRecords deletes the records ListValidationRecords returns for the host.
	DeleteValidationRecords(ctx context.Context, host string) error
}

// NewValidationRecordManager constructs a ValidationRecordManager on a Route53 client, e.g. one from
// Cloud.GetAssumedRoleRoute53 for the DNS account, or Cloud.Route53() for the test account.
func NewValidationRecordManager(route53Client services.Route53) *defaultValidationRecordManager {
	return &defaultValidationRecordManager{route53Client: route53Client}
}

var _ ValidationRecordManager = &defaultValidationRecordManager{}

type defaultValidationRecordManager struct {
	route53Client services.Route53
}

func (m *defaultValidationRecordManager) ListValidationRecords(ctx context.Context, host string) ([]route53types.ResourceRecordSet, error) {
	zoneID, err := m.route53Client.GetPublicHostedZoneID(ctx, host)
	if err != nil {
		return nil, err
	}
	return m.listCNAMEs(ctx, zoneID, host)
}

func (m *defaultValidationRecordManager) listCNAMEs(ctx context.Context, zoneID *string, host string) ([]route53types.ResourceRecordSet, error) {
	suffix := "." + strings.TrimSuffix(host, ".") + "."
	var records []route53types.ResourceRecordSet
	input := &route53.ListResourceRecordSetsInput{HostedZoneId: zoneID}
	for {
		out, err := m.route53Client.ListResourceRecordSetsWithContext(ctx, input)
		if err != nil {
			return nil, err
		}
		for _, rrs := range out.ResourceRecordSets {
			if rrs.Type == route53types.RRTypeCname && strings.HasSuffix(strings.ToLower(awssdk.ToString(rrs.Name)), suffix) {
				records = append(records, rrs)
			}
		}
		if !out.IsTruncated {
			return records, nil
		}
		input.StartRecordName = out.NextRecordName
		input.StartRecordType = out.NextRecordType
		input.StartRecordIdentifier = out.NextRecordIdentifier
	}
}

func (m *defaultValidationRecordManager) DeleteValidationRecords(ctx context.Context, host string) error {
	zoneID, err := m.route53Client.GetPublicHostedZoneID(ctx, host)
	if err != nil {
		return err
	}
	records, err := m.listCNAMEs(ctx, zoneID, host)
	if err != nil {
		return err
	}
	for _, rrs := range records {
		rrs := rrs
		_, err := m.route53Client.ChangeRecordsWithContext(ctx, &route53.ChangeResourceRecordSetsInput{
			HostedZoneId: zoneID,
			ChangeBatch: &route53types.ChangeBatch{
				Changes: []route53types.Change{{Action: route53types.ChangeActionDelete, ResourceRecordSet: &rrs}},
			},
		})
		if err != nil {
			return err
		}
	}
	return nil
}
