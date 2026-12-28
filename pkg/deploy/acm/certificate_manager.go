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
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/aws/services"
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

// abstraction around certificate operations for ACM
type CertificateManager interface {
	Create(ctx context.Context, certModel *acmModel.Certificate) (*acmModel.CertificateStatus, error)
	CreateWithValidationRecords(ctx context.Context, certModel *acmModel.Certificate) (*acmModel.CertificateStatus, error)

	Delete(ctx context.Context, arn string) error
	// DeleteWithValidationRecords deletes the certificate and its DNS validation records. ACM reuses the same
	// validation record for a domain across certificates of an account, so records are kept when their domain is
	// in retainedDomains (certificates about to be created) or used by any other certificate in the account.
	DeleteWithValidationRecords(ctx context.Context, arn string, retainedDomains sets.Set[string]) error

	WaitForCertificateIssuedWithContext(ctx context.Context, arn string, waitTime time.Duration) error
}

// NewDefaultTaggingManager constructs new defaultTaggingManager.
func NewDefaultCertificateManager(acmClient services.ACM, route53Client services.Route53, defaultCaArn string, trackingProvider tracking.Provider, logger logr.Logger) *defaultCertificateManager {
	return &defaultCertificateManager{
		acmClient:        acmClient,
		route53Client:    route53Client,
		defaultCaArn:     defaultCaArn,
		logger:           logger,
		trackingProvider: trackingProvider,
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
	// Pre-check: verify hosted zones exist for all domains before requesting the certificate.
	// This prevents creating orphaned PENDING_VALIDATION certs in ACM that can never be issued.
	hostedZoneByDomain := make(map[string]*string)
	allHosts := []string{certModel.Spec.DomainName}
	allHosts = append(allHosts, certModel.Spec.SubjectAlternativeNames...)
	for _, host := range allHosts {
		if _, checked := hostedZoneByDomain[host]; checked {
			continue
		}
		zoneID, err := c.route53Client.GetPublicHostedZoneID(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("pre-check failed for domain %q: %w", host, err)
		}
		hostedZoneByDomain[host] = zoneID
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
			id := hostedZoneByDomain[awssdk.ToString(opts.DomainName)]
			if opts.ResourceRecord == nil {
				// this should no longer happen since we retry the describe above until the records have been populated by AWS
				return nil, fmt.Errorf("resource record to create was nil but validation method was DNS")
			}
			input := &route53sdk.ChangeResourceRecordSetsInput{
				HostedZoneId: id,
				ChangeBatch: &route53types.ChangeBatch{
					Changes: []route53types.Change{
						{
							Action: "CREATE",
							ResourceRecordSet: &route53types.ResourceRecordSet{
								Name: opts.ResourceRecord.Name,
								Type: route53types.RRType(opts.ResourceRecord.Type),
								TTL:  awssdk.Int64(validationRecordTTL),
								ResourceRecords: []route53types.ResourceRecord{
									{
										Value: opts.ResourceRecord.Value,
									},
								},
							},
						},
					},
				},
			}
			_, err = c.route53Client.ChangeRecordsWithContext(ctx, input)
			if err != nil && strings.Contains(err.Error(), "exist") { // ignore other cert having the same validation records
				c.logger.Info("validation record already exists, skipping creation",
					"certificateARN", resp.CertificateArn,
					"record", opts.ResourceRecord.Name)
			} else if err != nil {
				return nil, err
			}
			c.logger.Info("created validation record", "certificateARN", resp.CertificateArn, "record", opts.ResourceRecord)
		}
	}

	return &acmModel.CertificateStatus{
		CertificateARN: awssdk.ToString(resp.CertificateArn),
	}, nil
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

func (c *defaultCertificateManager) DeleteWithValidationRecords(ctx context.Context, arn string, retainedDomains sets.Set[string]) error {
	reqDesc := &acmsdk.DescribeCertificateInput{
		CertificateArn: awssdk.String(arn),
	}

	desc, err := c.acmClient.DescribeCertificateWithContext(ctx, reqDesc)
	if err != nil {
		return err
	}

	// validation domains used by other certificates in the account, looked up once a record would be deleted
	var inUseDomains sets.Set[string]
	for _, opts := range desc.Certificate.DomainValidationOptions {
		if opts.ValidationMethod == acmtypes.ValidationMethodDns {
			if opts.ResourceRecord == nil {
				// ACM populates ResourceRecord asynchronously; a certificate deleted right
				// after creation may not have one yet, so there is no record to clean up.
				c.logger.Info("no resource record on validation option, skipping validation record cleanup", "domain", awssdk.ToString(opts.DomainName))
				continue
			}
			domain := validationDomain(awssdk.ToString(opts.DomainName))
			if retainedDomains.Has(domain) {
				c.logger.Info("validation record still used by a retained certificate, skipping validation record cleanup", "domain", awssdk.ToString(opts.DomainName))
				continue
			}
			if inUseDomains == nil {
				inUseDomains, err = c.validationDomainsOfOtherCertificates(ctx, arn)
				if err != nil {
					return err
				}
			}
			if inUseDomains.Has(domain) {
				c.logger.Info("validation record still used by another certificate in the account, skipping validation record cleanup", "domain", awssdk.ToString(opts.DomainName))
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
								Action: "DELETE",
								ResourceRecordSet: &route53types.ResourceRecordSet{
									Name: opts.ResourceRecord.Name,
									Type: route53types.RRType(opts.ResourceRecord.Type),
									TTL:  awssdk.Int64(validationRecordTTL),
									ResourceRecords: []route53types.ResourceRecord{
										{
											Value: opts.ResourceRecord.Value,
										},
									},
								},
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

// validationDomainsOfOtherCertificates returns the validation domains of all AMAZON_ISSUED certificates in the account
// except the one with the given arn. Certificates that can no longer be issued or renewed don't need their records.
func (c *defaultCertificateManager) validationDomainsOfOtherCertificates(ctx context.Context, arn string) (sets.Set[string], error) {
	certs, err := c.acmClient.ListCertificatesAsList(ctx, &acmsdk.ListCertificatesInput{
		Includes: &acmtypes.Filters{
			KeyTypes: acmtypes.KeyAlgorithm("").Values(),
		},
	})
	if err != nil {
		return nil, err
	}

	domains := sets.New[string]()
	for _, cert := range certs {
		if awssdk.ToString(cert.CertificateArn) == arn {
			continue
		}
		if cert.Type != "" && cert.Type != acmtypes.CertificateTypeAmazonIssued {
			continue
		}
		switch cert.Status {
		case acmtypes.CertificateStatusExpired, acmtypes.CertificateStatusRevoked,
			acmtypes.CertificateStatusFailed, acmtypes.CertificateStatusValidationTimedOut:
			continue
		}

		hosts := append([]string{awssdk.ToString(cert.DomainName)}, cert.SubjectAlternativeNameSummaries...)
		if awssdk.ToBool(cert.HasAdditionalSubjectAlternativeNames) {
			// the summary lists a limited number of SANs only
			desc, err := c.acmClient.DescribeCertificateWithContext(ctx, &acmsdk.DescribeCertificateInput{CertificateArn: cert.CertificateArn})
			if err != nil {
				return nil, err
			}
			hosts = append(hosts, desc.Certificate.SubjectAlternativeNames...)
		}
		for _, host := range hosts {
			domains.Insert(validationDomain(host))
		}
	}

	return domains, nil
}

// validationDomain returns the domain that determines the DNS validation record of a certificate domain.
// ACM uses the same validation record for a wildcard domain and its base domain.
func validationDomain(domain string) string {
	return strings.TrimPrefix(strings.ToLower(domain), "*.")
}

func isValidationRecordsNotFoundError(err error) bool {
	if strings.Contains(err.Error(), errNoValidationRecordsFound) {
		return true
	}

	return false
}
