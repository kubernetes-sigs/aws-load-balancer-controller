package acm

import (
	"context"
	"fmt"
	"strings"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/go-logr/logr"
	"github.com/pkg/errors"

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
	errNoValidationRecordsFound = "no validation records found"
	validationRecordTTL         = 60
	// listRecordsPageSize is the page size of ListResourceRecordSets when looking up a stored validation record.
	listRecordsPageSize               = 100
	retryIntervallDescribeCertificate = 5 * time.Second
	retryTimeoutDescribeCertificate   = 30 * time.Second
)

// abstraction around certificate operations for ACM
type CertificateManager interface {
	Create(ctx context.Context, certModel *acmModel.Certificate) (*acmModel.CertificateStatus, error)
	CreateWithValidationRecords(ctx context.Context, certModel *acmModel.Certificate) (*acmModel.CertificateStatus, error)

	// EnsureValidationRecords writes again the validation records of an Amazon-issued certificate that are missing in Route53.
	// It covers issued certificates, since renewal needs the records.
	// Repair is best effort: a failed DescribeCertificate, AssumeRole, zone lookup or record write logs a warning and skips
	// (the host, or the whole repair for DescribeCertificate), so it returns nil in these cases.
	EnsureValidationRecords(ctx context.Context, certModel *acmModel.Certificate, arn string) error

	Delete(ctx context.Context, arn string) error
	DeleteWithValidationRecords(ctx context.Context, arn string) error

	WaitForCertificateIssuedWithContext(ctx context.Context, arn string, waitTime time.Duration) error
}

// NewDefaultTaggingManager constructs new defaultTaggingManager.
func NewDefaultCertificateManager(acmClient services.ACM, route53Client services.Route53, defaultCaArn string, trackingProvider tracking.Provider, logger logr.Logger,
	clusterName string, route53RoutingPolicy string, route53RecordWeight int64,
	cloud services.Cloud, crossAccountDNSValidationsMap config.CrossAccountDNSValidationsMap, defaultCrossAccountDNSValidation config.CrossAccountDNSValidation) *defaultCertificateManager {
	return &defaultCertificateManager{
		acmClient:                        acmClient,
		route53Client:                    route53Client,
		cloud:                            cloud,
		crossAccountDNSValidationsMap:    crossAccountDNSValidationsMap,
		defaultCrossAccountDNSValidation: defaultCrossAccountDNSValidation,
		defaultCaArn:                     defaultCaArn,
		logger:                           logger,
		trackingProvider:                 trackingProvider,
		clusterName:                      clusterName,
		route53RoutingPolicy:             route53RoutingPolicy,
		route53RecordWeight:              route53RecordWeight,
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

	// defaultCrossAccountDNSValidation is the role for opted-in hosts that match no map entry. Empty RoleArn means off.
	// While it is set, those hosts never use the own account.
	defaultCrossAccountDNSValidation config.CrossAccountDNSValidation
}

// roleForHost returns the map entry for host, else the default role. ok is false when neither applies.
func (c *defaultCertificateManager) roleForHost(host string) (config.CrossAccountDNSValidation, bool) {
	if entry, ok := lookupDomainRole(c.crossAccountDNSValidationsMap, host); ok {
		return entry, true
	}
	return c.defaultCrossAccountDNSValidation, c.defaultCrossAccountDNSValidation.RoleArn != ""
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
	resp, err := c.create(ctx, certModel)
	if err != nil {
		return nil, err
	}

	return &acmModel.CertificateStatus{
		CertificateARN: awssdk.ToString(resp.CertificateArn),
	}, nil
}

func (c *defaultCertificateManager) CreateWithValidationRecords(ctx context.Context, certModel *acmModel.Certificate) (*acmModel.CertificateStatus, error) {
	if certModel.Spec.CrossAccount && len(c.crossAccountDNSValidationsMap) == 0 && c.defaultCrossAccountDNSValidation.RoleArn == "" {
		return nil, fmt.Errorf("ingress cert %q sets create-acm-cert-use-cross-account-zones=true, but no validation roles are configured (--cross-account-dns-validations-map is empty and no default role is set)", certModel.ID())
	}

	// Pre-check: verify hosted zones exist for all domains before requesting the certificate.
	// This prevents creating orphaned PENDING_VALIDATION certs in ACM that can never be issued.
	// Each host uses the Route53 client of its own account. Only the zone ID is kept: the write below gets a fresh
	// client, because the describe wait can outlast the credentials of a client cached before it.
	zoneByDomain := make(map[string]*string)
	allHosts := []string{certModel.Spec.DomainName}
	allHosts = append(allHosts, certModel.Spec.SubjectAlternativeNames...)
	for _, host := range allHosts {
		if _, checked := zoneByDomain[host]; checked {
			continue
		}
		route53Client, err := c.route53ForHost(ctx, certModel.Spec.CrossAccount, host)
		if err != nil {
			return nil, err
		}
		zoneID, err := route53Client.GetPublicHostedZoneID(ctx, host)
		if err != nil {
			if _, matched := c.roleForHost(host); certModel.Spec.CrossAccount && !matched && strings.Contains(err.Error(), "no public Route 53 hosted zone found") {
				return nil, fmt.Errorf("pre-check failed for domain %q: %w (the host opted into cross-account zones, matched no --cross-account-dns-validations-map entry, and has no zone in the controller's own account)", host, err)
			}
			return nil, fmt.Errorf("pre-check failed for domain %q: %w", host, err)
		}
		zoneByDomain[host] = zoneID
	}

	resp, err := c.create(ctx, certModel)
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
			host := awssdk.ToString(opts.DomainName)
			if opts.ResourceRecord == nil {
				// this should no longer happen since we retry the describe above until the records have been populated by AWS
				return nil, fmt.Errorf("resource record to create was nil but validation method was DNS")
			}
			route53Client, err := c.route53ForHost(ctx, certModel.Spec.CrossAccount, host)
			if err != nil {
				return nil, err
			}
			if err := c.createValidationRecord(ctx, route53Client, zoneByDomain[host], awssdk.ToString(resp.CertificateArn), opts); err != nil {
				return nil, err
			}
		}
	}

	return &acmModel.CertificateStatus{
		CertificateARN: awssdk.ToString(resp.CertificateArn),
	}, nil
}

// createValidationRecord writes a validation record into a hosted zone.
func (c *defaultCertificateManager) createValidationRecord(ctx context.Context, client services.Route53, zoneID *string, arn string, opts acmtypes.DomainValidation) error {
	input := &route53sdk.ChangeResourceRecordSetsInput{
		HostedZoneId: zoneID,
		ChangeBatch: &route53types.ChangeBatch{
			Changes: []route53types.Change{
				{
					Action:            "CREATE",
					ResourceRecordSet: c.buildValidationResourceRecordSet(opts),
				},
			},
		},
	}
	_, err := client.ChangeRecordsWithContext(ctx, input)
	// Only skip Route53's duplicate-record error, e.g. when another certificate for the same domain already
	// created the same validation record. Other conflicts, such as a weighted record colliding with an existing
	// simple record ("... a non-weighted set exists ..."), must be returned, as no record was written.
	if err != nil && strings.Contains(err.Error(), "but it already exists") {
		c.logger.Info("validation record already exists, skipping creation",
			"certificateARN", arn,
			"record", opts.ResourceRecord.Name)
		return nil
	}
	if err != nil {
		return err
	}
	c.logger.Info("created validation record", "certificateARN", arn, "record", opts.ResourceRecord)
	return nil
}

func (c *defaultCertificateManager) EnsureValidationRecords(ctx context.Context, certModel *acmModel.Certificate, arn string) error {
	desc, err := c.acmClient.DescribeCertificateWithContext(ctx, &acmsdk.DescribeCertificateInput{
		CertificateArn: awssdk.String(arn),
	})
	if err != nil {
		c.logger.Info("WARNING: failed to describe certificate, skipping validation record repair", "certificateARN", arn, "error", err.Error())
		return nil
	}
	for _, opts := range desc.Certificate.DomainValidationOptions {
		if opts.ValidationMethod != acmtypes.ValidationMethodDns || opts.ResourceRecord == nil {
			continue
		}
		// All DNS options with a record, whatever their status (issued certs show SUCCESS). Same client and public zone as on create. Writing a record that still exists is skipped by createValidationRecord.
		// A failing host is logged and skipped, so the next host is still repaired.
		host := awssdk.ToString(opts.DomainName)
		client, err := c.route53ForHost(ctx, certModel.Spec.CrossAccount, host)
		if err != nil {
			c.logger.Info("WARNING: failed to get route53 client, skipping validation record repair", "domain", host, "certificateARN", arn, "error", err.Error())
			continue
		}
		zoneID, err := client.GetPublicHostedZoneID(ctx, host)
		if err != nil {
			c.logger.Info("WARNING: no public hosted zone found, skipping validation record repair", "domain", host, "certificateARN", arn, "error", err.Error())
			continue
		}
		if err := c.createValidationRecord(ctx, client, zoneID, arn, opts); err != nil {
			c.logger.Info("WARNING: failed to repair validation record, skipping", "domain", host, "certificateARN", arn, "error", err.Error())
			continue
		}
	}
	return nil
}

// route53ForHost returns the Route53 client to use for a host's validation record. Without crossAccount, or when neither a map entry nor the default
// role applies to the host, it is this controller's own client. A host with a role never falls back to the own account.
func (c *defaultCertificateManager) route53ForHost(ctx context.Context, crossAccount bool, host string) (services.Route53, error) {
	if !crossAccount {
		return c.route53Client, nil
	}
	entry, ok := c.roleForHost(host)
	if !ok {
		c.logger.V(1).Info(fmt.Sprintf("host %q opted into cross-account zones but matched no entry in --cross-account-dns-validations-map; using the controller's own account", host))
		return c.route53Client, nil
	}
	client, err := c.cloud.GetAssumedRoleRoute53(ctx, entry.RoleArn, entry.ExternalID)
	if err != nil {
		return nil, fmt.Errorf("assume role failed for domain %q: %w", host, err)
	}
	return client, nil
}

func (c *defaultCertificateManager) create(ctx context.Context, certModel *acmModel.Certificate) (*acm.RequestCertificateOutput, error) {
	certTags := c.trackingProvider.ResourceTags(certModel.Stack(), certModel, certModel.Spec.Tags)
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

	if err := c.deleteCrossAccountValidationRecords(ctx, desc.Certificate.DomainValidationOptions); err != nil {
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
				if err := c.deleteValidationRecord(ctx, c.route53Client, zoneID, opts); err != nil {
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

// deleteCrossAccountValidationRecords deletes the validation records of the hosts that the current
// crossAccountDNSValidationsMap or the default role maps to a role, in the public zone of that role's account.
// Hosts without a role are left to the own-account cleanup. A host whose role can't be assumed
// is skipped with a warning, and so is a host whose zone can't be found or whose record can't be deleted.
// None of these block the deletion of the certificate.
func (c *defaultCertificateManager) deleteCrossAccountValidationRecords(ctx context.Context, options []acmtypes.DomainValidation) error {
	if len(c.crossAccountDNSValidationsMap) == 0 && c.defaultCrossAccountDNSValidation.RoleArn == "" {
		return nil
	}
	for _, opts := range options {
		if opts.ValidationMethod != acmtypes.ValidationMethodDns || opts.ResourceRecord == nil {
			continue
		}
		host := awssdk.ToString(opts.DomainName)
		entry, ok := c.roleForHost(host)
		if !ok {
			continue
		}
		client, err := c.cloud.GetAssumedRoleRoute53(ctx, entry.RoleArn, entry.ExternalID)
		if err != nil {
			c.logger.Info("WARNING: assume role failed, skipping validation record cleanup", "domain", host, "roleArn", entry.RoleArn, "error", err.Error())
			continue
		}
		zoneID, err := client.GetPublicHostedZoneID(ctx, host)
		if err != nil {
			c.logger.Info("no public hosted zone found in the mapped account, skipping validation record cleanup", "domain", host, "error", err.Error())
			continue
		}
		if err := c.deleteValidationRecord(ctx, client, zoneID, opts); err != nil {
			c.logger.Info("WARNING: failed to delete cross-account validation record, continuing certificate deletion", "domain", host, "error", err.Error())
			continue
		}
	}
	return nil
}

// deleteValidationRecord deletes a validation record from a hosted zone, ignoring a record that is
// already gone or that was reused for another certificate.
func (c *defaultCertificateManager) deleteValidationRecord(ctx context.Context, client services.Route53, zoneID *string, opts acmtypes.DomainValidation) error {
	recordSet := c.buildValidationResourceRecordSet(opts)
	if c.route53RoutingPolicy == config.Route53RoutingPolicyWeighted {
		// Route53 matches a DELETE on every attribute, and the weight may have changed since the record was created.
		// So delete the record as it is stored.
		stored, err := c.findStoredValidationRecord(ctx, client, zoneID, opts)
		switch {
		case err != nil:
			// e.g. a role without route53:ListResourceRecordSets. Try the record as the current config would build it.
			c.logger.Info("WARNING: failed to read the stored validation record, deleting it with the current routing settings",
				"name", awssdk.ToString(opts.ResourceRecord.Name), "error", err.Error())
		case stored == nil:
			c.logger.Info("no validation record of this cluster found in the zone, nothing to delete",
				"name", awssdk.ToString(opts.ResourceRecord.Name), "value", awssdk.ToString(opts.ResourceRecord.Value), "setIdentifier", c.clusterName)
			return nil
		default:
			recordSet = stored
		}
	}
	input := &route53sdk.ChangeResourceRecordSetsInput{
		HostedZoneId: zoneID,
		ChangeBatch: &route53types.ChangeBatch{
			Changes: []route53types.Change{
				{
					Action:            "DELETE",
					ResourceRecordSet: recordSet,
				},
			},
		},
	}
	_, err := client.ChangeRecordsWithContext(ctx, input)
	if err != nil && strings.Contains(err.Error(), "not found") {
		c.logger.Info("validation records no longer found, ignoring", "name", opts.ResourceRecord.Name, "value", opts.ResourceRecord.Value, "type", opts.ResourceRecord.Type)
		return nil
	}
	if err != nil && strings.Contains(err.Error(), "do not match the current values") {
		c.logger.Info("validation records have been reused for another certificate, ignoring", "name", opts.ResourceRecord.Name, "value", opts.ResourceRecord.Value, "type", opts.ResourceRecord.Type)
		return nil
	}
	return err
}

// findStoredValidationRecord returns the record of this cluster (SetIdentifier is the cluster name) for the validation
// record's name and type, if its value is the one ACM expects. It returns nil when there is no such record.
// ListResourceRecordSets starts at the given name and type and goes on to later records, so reading stops at the first
// record with another name or type.
func (c *defaultCertificateManager) findStoredValidationRecord(ctx context.Context, client services.Route53, zoneID *string, opts acmtypes.DomainValidation) (*route53types.ResourceRecordSet, error) {
	name := normalizeRecordText(awssdk.ToString(opts.ResourceRecord.Name))
	value := normalizeRecordText(awssdk.ToString(opts.ResourceRecord.Value))
	rrType := route53types.RRType(opts.ResourceRecord.Type)
	input := &route53sdk.ListResourceRecordSetsInput{
		HostedZoneId:    zoneID,
		StartRecordName: opts.ResourceRecord.Name,
		StartRecordType: rrType,
		MaxItems:        awssdk.Int32(listRecordsPageSize),
	}
	for {
		out, err := client.ListResourceRecordSetsWithContext(ctx, input)
		if err != nil {
			return nil, err
		}
		for i := range out.ResourceRecordSets {
			rr := out.ResourceRecordSets[i]
			if rr.Type != rrType || normalizeRecordText(awssdk.ToString(rr.Name)) != name {
				return nil, nil
			}
			if awssdk.ToString(rr.SetIdentifier) != c.clusterName {
				continue
			}
			for _, v := range rr.ResourceRecords {
				if normalizeRecordText(awssdk.ToString(v.Value)) == value {
					return &rr, nil
				}
			}
		}
		if !out.IsTruncated {
			return nil, nil
		}
		input.StartRecordName = out.NextRecordName
		input.StartRecordType = out.NextRecordType
		input.StartRecordIdentifier = out.NextRecordIdentifier
	}
}

// normalizeRecordText makes record names and values comparable: Route53 and ACM may differ in case and trailing dot.
func normalizeRecordText(s string) string {
	return strings.ToLower(strings.TrimSuffix(s, "."))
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
