package verifier

import (
	"context"
	"fmt"
	"strings"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	elbv2types "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	. "github.com/onsi/gomega"
	"github.com/pkg/errors"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/utils"
)

// secretArnServicePrefix is the Secrets Manager name prefix the load balancer uses for the
// secrets it creates to hold QUIC CID encryption keys. Asserting on it proves the secret came
// from the load balancer service rather than from a caller-supplied ARN.
const secretArnServicePrefix = "secret:elasticloadbalancing-nlb"

// QuicCidEncryptionExpectation is the expected QUIC CID encryption state of a target group.
//
// The describe and create shapes are asymmetric: CreateTargetGroup takes a flat
// QuicCidEncryptionEnabled bool, while DescribeTargetGroups returns a nested QuicCidEncryption
// block with no Enabled field. Enablement is therefore read off the presence of that block and
// of a secret ARN within it, which is the same rule the controller applies when populating
// TargetGroupBinding status.
type QuicCidEncryptionExpectation struct {
	// Enabled is whether the target group is expected to carry QUIC CID encryption at all.
	// When false, the target group must have no QuicCidEncryption block, or a block with an
	// empty secret ARN.
	Enabled bool

	// SecretStatus is the expected secret status, e.g. "active". Ignored when empty, and
	// ignored entirely when Enabled is false.
	SecretStatus elbv2types.QuicCidEncryptionSecretStatusEnum
}

// VerifyTargetGroupQuicCidEncryption verifies the QUIC CID encryption state of a single target
// group against the expectation. It polls, because the secret is created asynchronously by the
// load balancer after the target group itself exists, so an immediate read can legitimately
// show an empty secret ARN on a target group that was created with encryption enabled.
func VerifyTargetGroupQuicCidEncryption(ctx context.Context, f *framework.Framework, lbARN string, tgARN string, expected QuicCidEncryptionExpectation) error {
	var lastObserved string

	// The disabled case is asserted with Consistently, not Eventually, and deliberately so. An
	// encryption-ENABLED target group also reports an empty secret ARN for a short while after
	// creation, because the load balancer creates the secret asynchronously. Eventually stops at
	// the first success, so it would accept that pending state as proof encryption is off - and a
	// control spec would pass even if encryption had been switched on by mistake. Requiring the
	// absence to hold across the provisioning window closes that hole.
	if !expected.Enabled {
		Consistently(func() bool {
			tg, err := findTargetGroupByARN(ctx, f, lbARN, tgARN)
			if err != nil {
				lastObserved = "target group lookup failed: " + err.Error()
				return false
			}
			enc := tg.QuicCidEncryption
			if enc == nil || awssdk.ToString(enc.SecretArn) == "" {
				return true
			}
			lastObserved = "found secretArn " + awssdk.ToString(enc.SecretArn)
			return false
		}, utils.PollTimeoutShort, utils.PollIntervalMedium).Should(BeTrue(), func() string {
			return fmt.Sprintf("expected no QUIC CID encryption on target group %v, but it appeared during the provisioning window: %v",
				tgARN, lastObserved)
		})
		return nil
	}

	Eventually(func() bool {
		tg, err := findTargetGroupByARN(ctx, f, lbARN, tgARN)
		if err != nil {
			lastObserved = "target group lookup failed: " + err.Error()
			return false
		}

		enc := tg.QuicCidEncryption
		if enc == nil {
			lastObserved = "QuicCidEncryption block absent"
			return false
		}
		secretARN := awssdk.ToString(enc.SecretArn)
		if secretARN == "" {
			lastObserved = "QuicCidEncryption block present but secretArn empty"
			return false
		}
		if !strings.Contains(secretARN, secretArnServicePrefix) {
			lastObserved = "secretArn is not a load-balancer-managed secret: " + secretARN
			return false
		}
		if expected.SecretStatus != "" && enc.SecretStatus != expected.SecretStatus {
			lastObserved = "secretStatus is " + string(enc.SecretStatus) + ", want " + string(expected.SecretStatus)
			return false
		}
		return true
	}, utils.PollTimeoutLong, utils.PollIntervalMedium).Should(BeTrue(), func() string {
		// Built lazily: Gomega invokes this only on failure, so lastObserved carries the reason
		// recorded by the final poll. Passing &lastObserved as a "%v" argument instead renders
		// the pointer address and silently discards the diagnostic.
		return fmt.Sprintf("QUIC CID encryption expectation not met for target group %v: %v",
			tgARN, lastObserved)
	})

	return nil
}

// GetTargetGroupQuicCidEncryptionSecretARN returns the load-balancer-managed secret ARN currently
// reported on the target group, or the empty string when encryption is not enabled. Use it to
// cross-check the AWS-side ARN against the one the controller surfaces on TargetGroupBinding
// status.
func GetTargetGroupQuicCidEncryptionSecretARN(ctx context.Context, f *framework.Framework, lbARN string, tgARN string) (string, error) {
	tg, err := findTargetGroupByARN(ctx, f, lbARN, tgARN)
	if err != nil {
		return "", err
	}
	if tg.QuicCidEncryption == nil {
		return "", nil
	}
	return awssdk.ToString(tg.QuicCidEncryption.SecretArn), nil
}

// findTargetGroupByARN resolves a single target group off the load balancer. The framework's
// TargetGroupManager exposes target groups only by load balancer, so the ARN is matched here
// rather than issuing a separate DescribeTargetGroups call.
func findTargetGroupByARN(ctx context.Context, f *framework.Framework, lbARN string, tgARN string) (*elbv2types.TargetGroup, error) {
	targetGroups, err := f.TGManager.GetTargetGroupsForLoadBalancer(ctx, lbARN)
	if err != nil {
		return nil, err
	}
	for i := range targetGroups {
		if awssdk.ToString(targetGroups[i].TargetGroupArn) == tgARN {
			return &targetGroups[i], nil
		}
	}
	return nil, errors.Errorf("target group %v not found on load balancer %v", tgARN, lbARN)
}
