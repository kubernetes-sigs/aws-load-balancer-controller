package acm

import (
	"context"
	"fmt"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	acmtypes "github.com/aws/aws-sdk-go-v2/service/acm/types"
	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/algorithm"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/deploy/tracking"
	acmModel "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/acm"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/core"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/runtime"
)

const (
	reissueWaitTime = 5 * time.Minute

	validateWaitTime = 30 * time.Minute

	deleteWaitTimeout = 30 * time.Second

	deleteWaitInterval = 5 * time.Second
)

// NewCertificateSynthesizer( constructs new certificateSynthesizer
func NewCertificateSynthesizer(certificateManager CertificateManager, trackingProvider tracking.Provider, taggingManager TaggingManager, logger logr.Logger, stack core.Stack) *certificateSynthesizer {
	return &certificateSynthesizer{
		certificateManager: certificateManager,
		trackingProvider:   trackingProvider,
		taggingManager:     taggingManager,
		logger:             logger,
		stack:              stack,
	}
}

type certificateSynthesizer struct {
	certificateManager CertificateManager
	trackingProvider   tracking.Provider
	taggingManager     TaggingManager
	logger             logr.Logger
	stack              core.Stack
	toDeleteCerts      []CertificateWithTags
	toRepairCerts      []certificateToRepair
}

func (c *certificateSynthesizer) Synthesize(ctx context.Context) error {
	var resCerts []*acmModel.Certificate
	if err := c.stack.ListResources(&resCerts); err != nil {
		return fmt.Errorf("[should never happen] failed to list reosources: %w", err)
	}

	sdkCerts, err := c.findSDKCertificates(ctx)
	if err != nil {
		return err
	}

	matchedCerts, unmatchedResCerts, unmatchedSDKCerts, err := matchResAndSDKCertificates(resCerts, sdkCerts, c.trackingProvider.ResourceIDTagKey())
	if err != nil {
		return err
	}

	// For Certificates, we deleted unmatched ones during post synthesize given below facts:
	// * unmatched certificates migth still be in use by a listener rule until the Listener Synthesizer has run
	c.toDeleteCerts = unmatchedSDKCerts
	c.toRepairCerts = nil

	// Create certs not found in the SDK
	for _, cert := range unmatchedResCerts {
		var certStatus *acmModel.CertificateStatus
		var err error
		if cert.Spec.Type == acmtypes.CertificateTypeAmazonIssued {
			certStatus, err = c.certificateManager.CreateWithValidationRecords(ctx, cert)
		} else {
			certStatus, err = c.certificateManager.Create(ctx, cert)
		}

		if err != nil {
			return err
		}

		err = c.certificateManager.WaitForCertificateIssuedWithContext(ctx, certStatus.CertificateARN, validateWaitTime)
		if err != nil {
			return err
		}

		cert.SetStatus(certStatus)

		// Repair runs in PostSynthesize after obsolete certs are deleted, since that delete can remove a record shared with this cert.
		if cert.Spec.Type == acmtypes.CertificateTypeAmazonIssued {
			c.toRepairCerts = append(c.toRepairCerts, certificateToRepair{resCert: cert, certificateARN: certStatus.CertificateARN})
		}
	}

	// Matched certs are 100% identical but might not be fully issued yet
	// we try to wait for them again or if they haven't been come issued within reissueWaitTime we recreate them
	for _, cert := range matchedCerts {
		certStatus := &acmModel.CertificateStatus{CertificateARN: *cert.sdkCert.Certificate.CertificateArn}
		if cert.sdkCert.Certificate.Status != acmtypes.CertificateStatusIssued {
			if cert.sdkCert.Certificate.CreatedAt.Add(reissueWaitTime).Compare(time.Now()) < 0 {
				// certs not yet issued can't be in-use yet, so we can recreate them without retry
				if cert.sdkCert.Certificate.Type == acmtypes.CertificateTypeAmazonIssued {
					err = c.certificateManager.DeleteWithValidationRecords(ctx, awssdk.ToString(cert.sdkCert.Certificate.CertificateArn))
					if err != nil {
						return err
					}

					certStatus, err = c.certificateManager.CreateWithValidationRecords(ctx, cert.resCert)
					if err != nil {
						return err
					}
				} else {
					err = c.certificateManager.Delete(ctx, awssdk.ToString(cert.sdkCert.Certificate.CertificateArn))
					if err != nil {
						return err
					}

					certStatus, err = c.certificateManager.Create(ctx, cert.resCert)
					if err != nil {
						return err
					}
				}
			} else if cert.sdkCert.Certificate.Type == acmtypes.CertificateTypeAmazonIssued && cert.sdkCert.Certificate.Status == acmtypes.CertificateStatusPendingValidation {
				// A restart between RequestCertificate and the record write leaves a young cert without its record.
				// Write it before waiting. Writing a record that exists is skipped.
				if err := c.certificateManager.EnsureValidationRecords(ctx, cert.resCert, awssdk.ToString(cert.sdkCert.Certificate.CertificateArn)); err != nil {
					return err
				}
			}

			c.logger.Info("waiting for certificate to become issued", "certificateARN", cert.sdkCert.Certificate.CertificateArn)
			err := c.certificateManager.WaitForCertificateIssuedWithContext(ctx, certStatus.CertificateARN, validateWaitTime)
			if err != nil {
				return err
			}
		}

		// The ARN comes from certStatus because a recreated cert has a new ARN.
		if cert.sdkCert.Certificate.Type == acmtypes.CertificateTypeAmazonIssued {
			c.toRepairCerts = append(c.toRepairCerts, certificateToRepair{resCert: cert.resCert, certificateARN: certStatus.CertificateARN})
		}

		cert.resCert.SetStatus(certStatus)
	}

	return nil
}

func (c *certificateSynthesizer) PostSynthesize(ctx context.Context) error {
	for _, cert := range c.toDeleteCerts {
		if err := runtime.RetryImmediateOnError(deleteWaitInterval, deleteWaitTimeout, isInUseError, func() error {
			var err error
			if cert.Certificate.Type == acmtypes.CertificateTypeAmazonIssued {
				err = c.certificateManager.DeleteWithValidationRecords(ctx, awssdk.ToString(cert.Certificate.CertificateArn))
			} else {
				err = c.certificateManager.Delete(ctx, awssdk.ToString(cert.Certificate.CertificateArn))
			}
			if err != nil {
				return err
			}

			return nil
		}); err != nil {
			return errors.Wrap(err, "waited too long for the ALB to release the certificate")
		}
	}

	// ACM renewal needs the validation record to exist, so a record deleted after issue is written again.
	// Running after the deletes keeps a record shared with a deleted cert.
	// Repair failures are logged as warnings and skipped inside EnsureValidationRecords, so an error here is unexpected and is returned.
	for _, cert := range c.toRepairCerts {
		if err := c.certificateManager.EnsureValidationRecords(ctx, cert.resCert, cert.certificateARN); err != nil {
			return err
		}
	}

	return nil
}

// find existing certificates that match the tags of the tracking provider
func (c *certificateSynthesizer) findSDKCertificates(ctx context.Context) ([]CertificateWithTags, error) {
	stackTags := c.trackingProvider.StackTags(c.stack)
	stackTagsLegacy := c.trackingProvider.StackTagsLegacy(c.stack)
	certs, err := c.taggingManager.ListCertificates(ctx, tracking.TagsAsTagFilter(stackTagsLegacy), tracking.TagsAsTagFilter(stackTags))
	if err != nil {
		return nil, err
	}

	return certs, nil
}

// helper to return all hosts set on a certificate (DomainName + SANs)
func getAllHostsFromCert(cert *acmModel.Certificate) []string {
	var hosts []string
	hosts = append(hosts, cert.Spec.DomainName)
	for _, host := range cert.Spec.SubjectAlternativeNames {
		hosts = append(hosts, host)
	}

	return hosts
}

type certificateToRepair struct {
	resCert        *acmModel.Certificate
	certificateARN string
}

type resAndSDKCertificatePair struct {
	resCert *acmModel.Certificate
	sdkCert CertificateWithTags
}

func matchResAndSDKCertificates(resCerts []*acmModel.Certificate, sdkCerts []CertificateWithTags, resourceIDTagKey string) ([]resAndSDKCertificatePair, []*acmModel.Certificate, []CertificateWithTags, error) {
	var matchedCerts []resAndSDKCertificatePair   // certs that are identical in the model and sdk
	var unmatchedResCerts []*acmModel.Certificate // certs that are in the model but don't exist yet
	var unmatchedSDKCerts []CertificateWithTags   // certs that we own according to trackingProvider but are orphaned

	resCertsByID := mapResCertificateByResourceID(resCerts)
	sdkCertsByID, err := mapSDKCertificatesByResourceID(sdkCerts, resourceIDTagKey)
	if err != nil {
		return nil, nil, nil, err
	}

	resCertIDs := sets.StringKeySet(resCertsByID)
	sdkCertIDs := sets.StringKeySet(sdkCertsByID)
	for _, resID := range resCertIDs.Intersection(sdkCertIDs).List() {
		resCert := resCertsByID[resID]
		sdkCerts := sdkCertsByID[resID]
		for _, sdkCert := range sdkCerts {
			if isSDKCertificateRequiresReplacement(sdkCert, resCert) {
				unmatchedSDKCerts = append(unmatchedSDKCerts, sdkCert)
				unmatchedResCerts = append(unmatchedResCerts, resCert)
				continue
			} else {
				matchedCerts = append(matchedCerts, resAndSDKCertificatePair{
					resCert: resCert,
					sdkCert: sdkCert,
				})
			}
		}
	}
	for _, resID := range resCertIDs.Difference(sdkCertIDs).List() {
		unmatchedResCerts = append(unmatchedResCerts, resCertsByID[resID])
	}
	for _, resID := range sdkCertIDs.Difference(resCertIDs).List() {
		unmatchedSDKCerts = append(unmatchedSDKCerts, sdkCertsByID[resID]...)
	}

	return matchedCerts, unmatchedResCerts, unmatchedSDKCerts, nil
}

// isSDKCertificateRequiresReplacement checks whether a sdk Certificate requires replacement to fulfill a Certificate resource.
func isSDKCertificateRequiresReplacement(sdkCert CertificateWithTags, resCert *acmModel.Certificate) bool {
	// ensure all SANs are identical
	if !algorithm.IsDiffStringSlice(sdkCert.Certificate.SubjectAlternativeNameSummaries, resCert.Spec.SubjectAlternativeNames) {
		return true
	}

	return false
}

func mapResCertificateByResourceID(resCerts []*acmModel.Certificate) map[string]*acmModel.Certificate {
	resCertsByID := make(map[string]*acmModel.Certificate, len(resCerts))
	for _, resCert := range resCerts {
		resCertsByID[resCert.ID()] = resCert
	}
	return resCertsByID
}

func mapSDKCertificatesByResourceID(sdkCerts []CertificateWithTags, resourceIDTagKey string) (map[string][]CertificateWithTags, error) {
	sdkCertsByID := make(map[string][]CertificateWithTags, len(sdkCerts))
	for _, sdkCert := range sdkCerts {
		resourceID, ok := sdkCert.Tags[resourceIDTagKey]
		if !ok {
			return nil, errors.Errorf("unexpected certificate with no resourceID: %s", awssdk.ToString(sdkCert.Certificate.CertificateArn))
		}
		sdkCertsByID[resourceID] = append(sdkCertsByID[resourceID], sdkCert)
	}

	return sdkCertsByID, nil
}

func isInUseError(err error) bool {
	var inUseErr *acmtypes.ResourceInUseException
	return errors.As(err, &inUseErr)
}
