package acm

import (
	"context"
	"fmt"
	"strings"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	"k8s.io/apimachinery/pkg/util/sets"

	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/algorithm"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/aws/services"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/config"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/deploy/tracking"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/runtime"

	acmModel "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/acm"

	"github.com/aws/aws-sdk-go-v2/service/acm"
	acmsdk "github.com/aws/aws-sdk-go-v2/service/acm"
	acmtypes "github.com/aws/aws-sdk-go-v2/service/acm/types"
	route53sdk "github.com/aws/aws-sdk-go-v2/service/route53"
	route53types "github.com/aws/aws-sdk-go-v2/service/route53/types"
)

const (
	errNoValidationRecordsFound       = "no validation records found"
	validationRecordTTL               = 60
	retryIntervallDescribeCertificate = 5 * time.Second
	retryTimeoutDescribeCertificate   = 30 * time.Second
)

const (
	// validationZoneIDsTagKey is the base key of the tags that hold the hosted zone IDs of the hosts whose
	// validation records were written through a role of the cross-account map. The IDs are split over
	// numbered tags "<key>-0", "<key>-1", ... because one ACM tag value is limited to 255 characters.
	// Each value is a list of IDs joined by validationZoneIDsTagSeparator.
	validationZoneIDsTagKey = "ingress.k8s.aws/validation-zone-ids"
	// Separator between zone IDs. ACM tag values allow "/" but not ",".
	// Hosted zone IDs are letters and digits only, and the "/hostedzone/" prefix is stripped, so "/" never appears inside one.
	validationZoneIDsTagSeparator = "/"
	// The ACM API accepts 256 characters, the ACM user guide says 255. Use the lower one.
	maxACMTagValueLength = 255
)

// abstraction around certificate operations for ACM
type CertificateManager interface {
	Create(ctx context.Context, certModel *acmModel.Certificate) (*acmModel.CertificateStatus, error)
	CreateWithValidationRecords(ctx context.Context, certModel *acmModel.Certificate) (*acmModel.CertificateStatus, error)

	Delete(ctx context.Context, arn string) error
	DeleteWithValidationRecords(ctx context.Context, arn string) error

	WaitForCertificateIssuedWithContext(ctx context.Context, arn string, waitTime time.Duration) error
}

// NewDefaultTaggingManager constructs new defaultTaggingManager.
func NewDefaultCertificateManager(acmClient services.ACM, route53Client services.Route53, defaultCaArn string, trackingProvider tracking.Provider, logger logr.Logger,
	clusterName string, route53RoutingPolicy string, route53RecordWeight int64,
	cloud services.Cloud, crossAccountDNSValidationsMap config.CrossAccountDNSValidationsMap) *defaultCertificateManager {
	return &defaultCertificateManager{
		acmClient:                     acmClient,
		route53Client:                 route53Client,
		cloud:                         cloud,
		crossAccountDNSValidationsMap: crossAccountDNSValidationsMap,
		defaultCaArn:                  defaultCaArn,
		logger:                        logger,
		trackingProvider:              trackingProvider,
		clusterName:                   clusterName,
		route53RoutingPolicy:          route53RoutingPolicy,
		route53RecordWeight:           route53RecordWeight,
	}
}

var _ CertificateManager = &defaultCertificateManager{}

// default implementation for CertificteManager
type defaultCertificateManager struct {
	acmClient        services.ACM
	route53Client    services.Route53
	defaultCaArn     string
	logger           logr.Logger
	trackingProvider tracking.Provider

	// clusterName uniquely identifies this controller deployment. It's used as the Route53
	// SetIdentifier for validation records when route53RoutingPolicy is "weighted", so that
	// multiple independent LBC controllers (e.g. blue/green clusters) can each own a validation
	// record for the same domain name without conflicting.
	clusterName string

	// route53RoutingPolicy is either "simple" (default) or "weighted".
	route53RoutingPolicy string

	// route53RecordWeight is the weight assigned to this controller's validation records when
	// route53RoutingPolicy is "weighted". Unused otherwise.
	route53RecordWeight int64

	// cloud provides Route53 clients that assume the roles in crossAccountDNSValidationsMap.
	cloud services.Cloud

	// crossAccountDNSValidationsMap names the role to assume for each domain, for Ingresses that set
	// create-acm-cert-use-cross-account-zones. Empty means off.
	crossAccountDNSValidationsMap config.CrossAccountDNSValidationsMap
}

// buildValidationResourceRecordSet builds the Route53 ResourceRecordSet for a DNS validation
// record, applying this controller's configured routing policy. It's used by both create and
// delete so the two stay in lock-step. Route53 requires a DELETE's ResourceRecordSet to exactly
// match what was created, including SetIdentifier and Weight for weighted records.
func (c *defaultCertificateManager) buildValidationResourceRecordSet(opts acmtypes.DomainValidation) *route53types.ResourceRecordSet {
	rrs := &route53types.ResourceRecordSet{
		Name: opts.ResourceRecord.Name,
		Type: route53types.RRType(opts.ResourceRecord.Type),
		TTL:  awssdk.Int64(validationRecordTTL),
		ResourceRecords: []route53types.ResourceRecord{
			{
				Value: opts.ResourceRecord.Value,
			},
		},
	}
	if c.route53RoutingPolicy == config.Route53RoutingPolicyWeighted {
		rrs.SetIdentifier = awssdk.String(c.clusterName)
		rrs.Weight = awssdk.Int64(c.route53RecordWeight)
	}
	return rrs
}

func (c *defaultCertificateManager) Create(ctx context.Context, certModel *acmModel.Certificate) (*acmModel.CertificateStatus, error) {
	resp, err := c.create(ctx, certModel, nil)
	if err != nil {
		return nil, err
	}

	return &acmModel.CertificateStatus{
		CertificateARN: awssdk.ToString(resp.CertificateArn),
	}, nil
}

func (c *defaultCertificateManager) CreateWithValidationRecords(ctx context.Context, certModel *acmModel.Certificate) (*acmModel.CertificateStatus, error) {
	if certModel.Spec.CrossAccount && len(c.crossAccountDNSValidationsMap) == 0 {
		return nil, fmt.Errorf("ingress cert %q sets create-acm-cert-use-cross-account-zones=true, but no validation roles are configured (--cross-account-dns-validations-map is empty)", certModel.ID())
	}

	// Pre-check: verify hosted zones exist for all domains before requesting the certificate.
	// This prevents creating orphaned PENDING_VALIDATION certs in ACM that can never be issued.
	// Each host uses the Route53 client of its own account, and the same client writes its record below.
	zoneByDomain := make(map[string]validationZone)
	allHosts := []string{certModel.Spec.DomainName}
	allHosts = append(allHosts, certModel.Spec.SubjectAlternativeNames...)
	for _, host := range allHosts {
		if _, checked := zoneByDomain[host]; checked {
			continue
		}
		route53Client, mapped, err := c.route53ForHost(ctx, certModel.Spec.CrossAccount, host)
		if err != nil {
			return nil, err
		}
		zoneID, err := route53Client.GetPublicHostedZoneID(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("pre-check failed for domain %q: %w", host, err)
		}
		zoneByDomain[host] = validationZone{route53Client: route53Client, zoneID: zoneID, mapped: mapped}
	}

	extraTags, err := validationZoneIDsTags(zoneByDomain)
	if err != nil {
		return nil, err
	}

	resp, err := c.create(ctx, certModel, extraTags)
	if err != nil {
		return &acmModel.CertificateStatus{}, err
	}

	var desc *acm.DescribeCertificateOutput
	if err := runtime.RetryImmediateOnError(retryIntervallDescribeCertificate, retryTimeoutDescribeCertificate, isValidationRecordsNotFoundError, func() error {
		reqDesc := &acm.DescribeCertificateInput{
			CertificateArn: resp.CertificateArn,
		}
		desc, err = c.acmClient.DescribeCertificateWithContext(ctx, reqDesc)
		if err != nil {
			return err
		}

		// look for missing record infos
		if len(desc.Certificate.DomainValidationOptions) == 0 {
			return fmt.Errorf(errNoValidationRecordsFound)
		}
		for _, opts := range desc.Certificate.DomainValidationOptions {
			if opts.ValidationMethod == acmtypes.ValidationMethodDns {
				if opts.ResourceRecord == nil {
					return fmt.Errorf(errNoValidationRecordsFound)
				}
			}
		}

		return nil
	}); err != nil {
		return &acmModel.CertificateStatus{}, errors.Wrap(err, "failed to find validation records for AMAZON_ISSUED certificate")
	}

	for _, opts := range desc.Certificate.DomainValidationOptions {
		if opts.ValidationMethod == acmtypes.ValidationMethodDns {
			c.logger.Info("creating validation record", "certificateARN", resp.CertificateArn, "record", opts.ResourceRecord)
			zone := zoneByDomain[awssdk.ToString(opts.DomainName)]
			if opts.ResourceRecord == nil {
				// this should no longer happen since we retry the describe above until the records have been populated by AWS
				return nil, fmt.Errorf("resource record to create was nil but validation method was DNS")
			}
			input := &route53sdk.ChangeResourceRecordSetsInput{
				HostedZoneId: zone.zoneID,
				ChangeBatch: &route53types.ChangeBatch{
					Changes: []route53types.Change{
						{
							Action:            "CREATE",
							ResourceRecordSet: c.buildValidationResourceRecordSet(opts),
						},
					},
				},
			}
			_, err = zone.route53Client.ChangeRecordsWithContext(ctx, input)
			// Only skip Route53's duplicate-record error, e.g. when another certificate for the same domain already
			// created the same validation record. Other conflicts, such as a weighted record colliding with an existing
			// simple record ("... a non-weighted set exists ..."), must be returned, as no record was written.
			if err != nil && strings.Contains(err.Error(), "but it already exists") {
				c.logger.Info("validation record already exists, skipping creation",
					"certificateARN", resp.CertificateArn,
					"record", opts.ResourceRecord.Name)
				continue
			}
			if err != nil {
				return nil, err
			}
			c.logger.Info("created validation record", "certificateARN", resp.CertificateArn, "record", opts.ResourceRecord)
		}
	}

	return &acmModel.CertificateStatus{
		CertificateARN: awssdk.ToString(resp.CertificateArn),
	}, nil
}

// validationZone is the public hosted zone of a host, and the Route53 client that can reach it.
type validationZone struct {
	route53Client services.Route53
	zoneID        *string
	// mapped is true when the zone was reached through a role of crossAccountDNSValidationsMap.
	mapped bool
}

// route53ForHost returns the Route53 client to use for a host's validation record, and whether it
// came from a role of the map. Without crossAccount, or when no map entry matches the host, it is
// this controller's own client. A matched host never falls back to the own account.
func (c *defaultCertificateManager) route53ForHost(ctx context.Context, crossAccount bool, host string) (services.Route53, bool, error) {
	if !crossAccount {
		return c.route53Client, false, nil
	}
	entry, ok := lookupDomainRole(c.crossAccountDNSValidationsMap, host)
	if !ok {
		return c.route53Client, false, nil
	}
	client, err := c.cloud.GetAssumedRoleRoute53(ctx, entry.RoleArn, entry.ExternalID)
	if err != nil {
		return nil, false, fmt.Errorf("assume role failed for domain %q: %w", host, err)
	}
	return client, true, nil
}

// validationZoneIDsTags returns the numbered validation-zone-ids tags for the hosted zones reached through a
// mapped role, or nil when no host was mapped. IDs are deduplicated and sorted. Route53 returns zone IDs
// as "/hostedzone/<id>"; only "<id>" is stored. IDs are packed in sorted order into tags
// "<key>-0", "<key>-1", ...; a new tag starts when the next ID would push a value over maxACMTagValueLength.
func validationZoneIDsTags(zoneByDomain map[string]validationZone) (map[string]string, error) {
	ids := sets.New[string]()
	for _, zone := range zoneByDomain {
		if zone.mapped {
			ids.Insert(strings.TrimPrefix(awssdk.ToString(zone.zoneID), "/hostedzone/"))
		}
	}
	if ids.Len() == 0 {
		return nil, nil
	}
	var values []string
	for _, id := range sets.List(ids) {
		if len(id) > maxACMTagValueLength {
			return nil, fmt.Errorf("cannot tag certificate: hosted zone ID %q is longer than the %d characters an ACM tag value holds",
				id, maxACMTagValueLength)
		}
		last := len(values) - 1
		if last >= 0 && len(values[last])+len(validationZoneIDsTagSeparator)+len(id) <= maxACMTagValueLength {
			values[last] += validationZoneIDsTagSeparator + id
		} else {
			values = append(values, id)
		}
	}
	tags := make(map[string]string, len(values))
	for i, value := range values {
		tags[fmt.Sprintf("%s-%d", validationZoneIDsTagKey, i)] = value
	}
	return tags, nil
}

func (c *defaultCertificateManager) create(ctx context.Context, certModel *acmModel.Certificate, extraTags map[string]string) (*acm.RequestCertificateOutput, error) {
	certTags := c.trackingProvider.ResourceTags(certModel.Stack(), certModel, certModel.Spec.Tags)
	certTags = algorithm.MergeStringMap(extraTags, certTags)
	sdkTags := convertTagsToSDKTags(certTags)

	req := &acmsdk.RequestCertificateInput{
		DomainName: awssdk.String(certModel.Spec.DomainName),
		Tags:       sdkTags,
	}
	if certModel.Spec.ValidationMethod != "" {
		req.ValidationMethod = certModel.Spec.ValidationMethod
	}
	if certModel.Spec.Type == acmtypes.CertificateTypePrivate {
		req.CertificateAuthorityArn = awssdk.String(certModel.Spec.CertificateAuthorityARN)
	}
	if len(certModel.Spec.SubjectAlternativeNames) > 0 {
		req.SubjectAlternativeNames = certModel.Spec.SubjectAlternativeNames
	}
	if certModel.Spec.KeyAlgorithm != "" {
		req.KeyAlgorithm = certModel.Spec.KeyAlgorithm
	}

	c.logger.Info("requesting certificate", "resourceID", certModel.ID())
	resp, err := c.acmClient.RequestCertificateWithContext(ctx, req)
	if err != nil {
		var limitErr *acmtypes.LimitExceededException
		if errors.As(err, &limitErr) {
			return nil, fmt.Errorf("ACM certificate request failed: too many Subject Alternative Names (SANs): %w", err)
		}
		return nil, err
	}

	c.logger.Info("requested certificate", "resourceID", certModel.ID(), "certificateARN", resp.CertificateArn)

	return resp, nil
}

func (c *defaultCertificateManager) WaitForCertificateIssuedWithContext(ctx context.Context, arn string, waitTime time.Duration) error {
	c.logger.Info("waiting for certificate to be issued", "certificateARN", arn)
	err := c.acmClient.WaitForCertificateIssuedWithContext(ctx, arn, waitTime)
	if err != nil {
		return err
	}

	c.logger.Info("certificate was successfully validated", "certificateARN", arn)
	return nil
}

func (c *defaultCertificateManager) DeleteWithValidationRecords(ctx context.Context, arn string) error {
	reqDesc := &acmsdk.DescribeCertificateInput{
		CertificateArn: awssdk.String(arn),
	}

	desc, err := c.acmClient.DescribeCertificateWithContext(ctx, reqDesc)
	if err != nil {
		return err
	}

	for _, opts := range desc.Certificate.DomainValidationOptions {
		if opts.ValidationMethod == acmtypes.ValidationMethodDns {
			if opts.ResourceRecord == nil {
				// ACM populates ResourceRecord asynchronously; a certificate deleted right
				// after creation may not have one yet, so there is no record to clean up.
				c.logger.Info("no resource record on validation option, skipping validation record cleanup", "domain", awssdk.ToString(opts.DomainName))
				continue
			}
			c.logger.Info("deleting validation records for certificate", "certificateARN", arn)
			id, err := c.route53Client.GetHostedZoneID(ctx, awssdk.ToString(opts.DomainName))
			if err != nil {
				// If no hosted zone exists for this domain, skip validation records cleanup and
				// proceed to delete the certificate itself.
				if strings.Contains(err.Error(), "no hosted zone found") {
					c.logger.Info("no hosted zone found for domain, skipping validation record cleanup", "domain", awssdk.ToString(opts.DomainName))
					continue
				}
				return err
			}
			// The validation record lives in the nearest public zone (written by current
			// controllers) or, for certificates created by controller versions that
			// predate the public-zone selection fix (issue #4840), in the most-specific
			// zone regardless of visibility. Attempt cleanup in both when they differ;
			// a delete against the wrong zone fails with "not found", which is
			// tolerated below.
			zoneIDs := []*string{id}
			if publicID, err := c.route53Client.GetPublicHostedZoneID(ctx, awssdk.ToString(opts.DomainName)); err == nil && awssdk.ToString(publicID) != awssdk.ToString(id) {
				zoneIDs = append(zoneIDs, publicID)
			}
			for _, zoneID := range zoneIDs {
				input := &route53sdk.ChangeResourceRecordSetsInput{
					HostedZoneId: zoneID,
					ChangeBatch: &route53types.ChangeBatch{
						Changes: []route53types.Change{
							{
								Action:            "DELETE",
								ResourceRecordSet: c.buildValidationResourceRecordSet(opts),
							},
						},
					},
				}
				_, err = c.route53Client.ChangeRecordsWithContext(ctx, input)
				if err != nil && strings.Contains(err.Error(), "not found") {
					c.logger.Info("validation records no longer found, ignoring", "name", opts.ResourceRecord.Name, "value", opts.ResourceRecord.Value, "type", opts.ResourceRecord.Type)
					continue
				}
				if err != nil && strings.Contains(err.Error(), "do not match the current values") {
					c.logger.Info("validation records have been reused for another certificate, ignoring", "name", opts.ResourceRecord.Name, "value", opts.ResourceRecord.Value, "type", opts.ResourceRecord.Type)
					continue
				}
				if err != nil {
					return err
				}
			}
		}
	}

	err = c.delete(ctx, arn)
	if err != nil {
		return err
	}

	return nil
}

func (c *defaultCertificateManager) Delete(ctx context.Context, arn string) error {
	err := c.delete(ctx, arn)
	if err != nil {
		return err
	}

	return nil
}

// internal wrapper function for Delete
func (c *defaultCertificateManager) delete(ctx context.Context, arn string) error {
	req := &acmsdk.DeleteCertificateInput{
		CertificateArn: awssdk.String(arn),
	}

	c.logger.Info("deleting certificate", "certificateARN", arn)
	_, err := c.acmClient.DeleteCertificateWithContext(ctx, req)
	if err != nil {
		return err
	}

	c.logger.Info("deleted certificate", "certificateARN", arn)

	return nil
}

func isValidationRecordsNotFoundError(err error) bool {
	if strings.Contains(err.Error(), errNoValidationRecordsFound) {
		return true
	}

	return false
}
