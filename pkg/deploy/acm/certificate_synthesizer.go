package acm

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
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
	// retainedDomains are the validation domains of all certificates retained in the stack,
	// whose DNS validation records must survive the deletion of replaced or duplicate certificates.
	retainedDomains sets.Set[string]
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

	c.retainedDomains = retainedValidationDomains(resCerts)

	// For Certificates, we deleted issued unmatched ones during post synthesize given below facts:
	// * unmatched certificates migth still be in use by a listener rule until the Listener Synthesizer has run
	// Certificates that aren't issued can't be in use, so they are deleted right away: this bounds the number of
	// redundant certificates left behind by failed replacements, as a failure below prevents post synthesize.
	c.toDeleteCerts = nil
	for _, cert := range unmatchedSDKCerts {
		if cert.Certificate.Status == acmtypes.CertificateStatusIssued {
			c.toDeleteCerts = append(c.toDeleteCerts, cert)
			continue
		}
		if err := c.deleteCertificate(ctx, cert); err != nil {
			return err
		}
	}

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
	}

	// Matched certs are 100% identical but might not be fully issued yet
	// we try to wait for them again or if they haven't been come issued within reissueWaitTime we recreate them
	for _, cert := range matchedCerts {
		certStatus := &acmModel.CertificateStatus{CertificateARN: *cert.sdkCert.Certificate.CertificateArn}
		if cert.sdkCert.Certificate.Status != acmtypes.CertificateStatusIssued {
			if cert.sdkCert.Certificate.CreatedAt.Add(reissueWaitTime).Compare(time.Now()) < 0 {
				// the stale cert is only deleted after its replacement has been created, so that it and its
				// validation records stay discoverable for cleanup if the replacement fails.
				// It isn't issued, so it can't be in use and is deleted right away.
				if cert.sdkCert.Certificate.Type == acmtypes.CertificateTypeAmazonIssued {
					certStatus, err = c.certificateManager.CreateWithValidationRecords(ctx, cert.resCert)
				} else {
					certStatus, err = c.certificateManager.Create(ctx, cert.resCert)
				}
				if err != nil {
					return err
				}
				if err := c.deleteCertificate(ctx, cert.sdkCert); err != nil {
					return err
				}
			}

			c.logger.Info("waiting for certificate to become issued", "certificateARN", cert.sdkCert.Certificate.CertificateArn)
			err := c.certificateManager.WaitForCertificateIssuedWithContext(ctx, certStatus.CertificateARN, validateWaitTime)
			if err != nil {
				return err
			}
		}

		cert.resCert.SetStatus(certStatus)
	}

	return nil
}

func (c *certificateSynthesizer) PostSynthesize(ctx context.Context) error {
	for _, cert := range c.toDeleteCerts {
		if err := runtime.RetryImmediateOnError(deleteWaitInterval, deleteWaitTimeout, isInUseError, func() error {
			return c.deleteCertificate(ctx, cert)
		}); err != nil {
			return errors.Wrap(err, "waited too long for the ALB to release the certificate")
		}
	}

	return nil
}

// deleteCertificate deletes a certificate, along with its validation records unless they are still needed.
func (c *certificateSynthesizer) deleteCertificate(ctx context.Context, cert CertificateWithTags) error {
	if cert.Certificate.Type == acmtypes.CertificateTypeAmazonIssued {
		return c.certificateManager.DeleteWithValidationRecords(ctx, awssdk.ToString(cert.Certificate.CertificateArn), c.retainedDomains)
	}
	return c.certificateManager.Delete(ctx, awssdk.ToString(cert.Certificate.CertificateArn))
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

// retainedValidationDomains returns the validation domains of all AMAZON_ISSUED certificates in the stack.
// Each of them is retained (matched or created), so their DNS validation records are still needed.
func retainedValidationDomains(resCerts []*acmModel.Certificate) sets.Set[string] {
	domains := sets.New[string]()
	for _, resCert := range resCerts {
		if resCert.Spec.Type != acmtypes.CertificateTypeAmazonIssued {
			continue
		}
		for _, host := range getAllHostsFromCert(resCert) {
			domains.Insert(validationDomain(host))
		}
	}
	return domains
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
		// there can be multiple certificates for the same resource, e.g. if a replacement got interrupted.
		// keep the best match only, so that all others are cleaned up.
		sdkCerts := slices.SortedFunc(slices.Values(sdkCertsByID[resID]), compareSDKCertificatePreference)
		hasMatch := false
		for _, sdkCert := range sdkCerts {
			if hasMatch || isSDKCertificateRequiresReplacement(sdkCert, resCert) {
				unmatchedSDKCerts = append(unmatchedSDKCerts, sdkCert)
				continue
			}
			hasMatch = true
			matchedCerts = append(matchedCerts, resAndSDKCertificatePair{
				resCert: resCert,
				sdkCert: sdkCert,
			})
		}
		if !hasMatch {
			unmatchedResCerts = append(unmatchedResCerts, resCert)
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

// compareSDKCertificatePreference orders certificates by which one to keep if multiple fulfill the same resource:
// issued ones first, then ones already in use, then the newest. The ARN is used as tie-breaker to have a stable result.
func compareSDKCertificatePreference(a, b CertificateWithTags) int {
	return cmp.Or(
		compareTrueFirst(a.Certificate.Status == acmtypes.CertificateStatusIssued, b.Certificate.Status == acmtypes.CertificateStatusIssued),
		compareTrueFirst(awssdk.ToBool(a.Certificate.InUse), awssdk.ToBool(b.Certificate.InUse)),
		awssdk.ToTime(b.Certificate.CreatedAt).Compare(awssdk.ToTime(a.Certificate.CreatedAt)),
		cmp.Compare(awssdk.ToString(a.Certificate.CertificateArn), awssdk.ToString(b.Certificate.CertificateArn)),
	)
}

func compareTrueFirst(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	default:
		return 1
	}
}

// isSDKCertificateRequiresReplacement checks whether a sdk Certificate requires replacement to fulfill a Certificate resource.
func isSDKCertificateRequiresReplacement(sdkCert CertificateWithTags, resCert *acmModel.Certificate) bool {
	// ensure all SANs are identical
	if !algorithm.IsDiffStringSlice(sdkCert.Certificate.SubjectAlternativeNameSummaries, resCert.Spec.SubjectAlternativeNames) {
		return true
	}

	// ensure the key algorithm is identical, ACM uses RSA_2048 if none was requested
	desiredKeyAlgorithm := resCert.Spec.KeyAlgorithm
	if desiredKeyAlgorithm == "" {
		desiredKeyAlgorithm = acmtypes.KeyAlgorithmRsa2048
	}
	sdkKeyAlgorithm := normalizeSDKKeyAlgorithm(sdkCert.Certificate.KeyAlgorithm)
	if sdkKeyAlgorithm != "" && sdkKeyAlgorithm != desiredKeyAlgorithm {
		return true
	}

	return false
}

// normalizeSDKKeyAlgorithm converts a key algorithm returned by ACM into the form defined by the SDK.
// ACM expects underscores in requests (RSA_2048) but returns hyphens in responses (RSA-2048).
func normalizeSDKKeyAlgorithm(keyAlgorithm acmtypes.KeyAlgorithm) acmtypes.KeyAlgorithm {
	return acmtypes.KeyAlgorithm(strings.ReplaceAll(string(keyAlgorithm), "-", "_"))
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
