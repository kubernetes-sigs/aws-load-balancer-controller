package nlb_tests

import (
	"context"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	elbv2types "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	elbv2api "sigs.k8s.io/aws-load-balancer-controller/v3/apis/elbv2/v1beta1"
	elbv2gw "sigs.k8s.io/aws-load-balancer-controller/v3/apis/gateway/v1"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/utils"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/verifier"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// quicCidGatewayListenerPort is the UDP listener and Service port the QUIC gateway fixtures use.
const quicCidGatewayListenerPort = 8080

// Gateway-path counterparts of the Service-path control-plane specs. Control plane only: the
// key-delivery specs live in nlb_quic_cid_key_delivery.go.
var _ = Describe("test nlb gateway with QUIC CID encryption", func() {
	var (
		ctx     context.Context
		stack   NLBTestStack
		dnsName string
		lbARN   string
		tgARN   string
	)

	BeforeEach(func() {
		if !tf.Options.EnableGatewayTests {
			Skip("Skipping gateway tests")
		}
		if !tf.Options.EnableQuicCidTests {
			Skip("Skipping QUIC CID encryption tests; pass --enable-quic-cid-tests on a cluster in a region where QUIC CID encryption is available")
		}
		if tf.Options.IPFamily == framework.IPv6 {
			Skip("QUIC does not support IPv6")
		}
		ctx = context.Background()
		stack = NLBTestStack{}
	})

	AfterEach(func() {
		// A spec that skips before DeployQUIC leaves Resources nil.
		if stack.Resources == nil {
			return
		}
		stack.Cleanup(ctx, tf)
	})

	// buildLBConfSpec returns the QUIC-enabled UDP listener config shared by every spec here.
	buildLBConfSpec := func() elbv2gw.LoadBalancerConfigurationSpec {
		interf := elbv2gw.LoadBalancerSchemeInternetFacing
		quicEnabled := true
		return elbv2gw.LoadBalancerConfigurationSpec{
			Scheme:               &interf,
			DisableSecurityGroup: awssdk.Bool(true),
			ListenerConfigurations: &[]elbv2gw.ListenerConfiguration{
				{
					ProtocolPort: "UDP:8080",
					QuicEnabled:  &quicEnabled,
				},
			},
		}
	}

	// deployAndResolveLB deploys the gateway stack and resolves the load balancer and its single
	// target group, which every spec needs before it can assert anything.
	deployAndResolveLB := func(tgConfSpec elbv2gw.TargetGroupConfigurationSpec) {
		By("deploying gateway stack", func() {
			err := stack.DeployQUIC(ctx, tf, buildLBConfSpec(), tgConfSpec, map[string]string{
				"elbv2.k8s.aws/quic-server-id-inject": "enabled",
			})
			Expect(err).NotTo(HaveOccurred())
		})

		By("checking gateway status for lb dns name", func() {
			dnsName = stack.GetLoadBalancerIngressHostName()
			Expect(dnsName).ToNot(BeEmpty())
		})

		By("querying AWS loadbalancer from the dns name", func() {
			var err error
			lbARN, err = tf.LBManager.FindLoadBalancerByDNSName(ctx, dnsName)
			Expect(err).NotTo(HaveOccurred())
			Expect(lbARN).ToNot(BeEmpty())
		})

		By("verifying the load balancer upgraded the UDP listener to QUIC", func() {
			targetNumber := int(*stack.Resources.CommonStack.Dps[0].Spec.Replicas)
			err := verifier.VerifyAWSLoadBalancerResources(ctx, tf, lbARN, verifier.LoadBalancerExpectation{
				Type:   "network",
				Scheme: "internet-facing",
				Listeners: map[string]string{
					"8080": "QUIC",
				},
				TargetGroups: []verifier.ExpectedTargetGroup{
					{
						Protocol:   "QUIC",
						Port:       quicCidGatewayListenerPort,
						NumTargets: targetNumber,
						TargetType: "ip",
					},
				},
			})
			Expect(err).NotTo(HaveOccurred())
		})

		By("resolving the target group ARN", func() {
			targetGroups, err := tf.TGManager.GetTargetGroupsForLoadBalancer(ctx, lbARN)
			Expect(err).NotTo(HaveOccurred())
			Expect(len(targetGroups)).To(Equal(1))
			tgARN = awssdk.ToString(targetGroups[0].TargetGroupArn)
			Expect(tgARN).ToNot(BeEmpty())
		})
	}

	// getTargetGroupBinding returns the TargetGroupBinding for the resolved target group. Gateway
	// target groups are keyed per route, so the ARN is what identifies it.
	getTargetGroupBinding := func() *elbv2api.TargetGroupBinding {
		tgbList := &elbv2api.TargetGroupBindingList{}
		err := tf.K8sClient.List(ctx, tgbList, client.InNamespace(stack.GetNamespace()))
		Expect(err).NotTo(HaveOccurred())

		var matched []elbv2api.TargetGroupBinding
		for _, tgb := range tgbList.Items {
			if tgb.Spec.TargetGroupARN == tgARN {
				matched = append(matched, tgb)
			}
		}
		Expect(len(matched)).To(Equal(1), "expected exactly one TargetGroupBinding for target group %v", tgARN)
		return &matched[0]
	}

	Context("with QUIC CID encryption enabled", func() {
		It("should enable encryption on the target group and surface the managed secret", func() {
			ipTargetType := elbv2gw.TargetTypeIP
			deployAndResolveLB(elbv2gw.TargetGroupConfigurationSpec{
				DefaultConfiguration: elbv2gw.TargetGroupProps{
					TargetType: &ipTargetType,
					QuicCidEncryption: &elbv2gw.QuicCidEncryptionConfiguration{
						Enabled: true,
					},
				},
			})

			By("verifying the target group has QUIC CID encryption with an active managed secret", func() {
				err := verifier.VerifyTargetGroupQuicCidEncryption(ctx, tf, lbARN, tgARN, verifier.QuicCidEncryptionExpectation{
					Enabled:      true,
					SecretStatus: elbv2types.QuicCidEncryptionSecretStatusEnumActive,
				})
				Expect(err).NotTo(HaveOccurred())
			})

			By("verifying targets have QUIC server IDs", func() {
				targetNumber := int(*stack.Resources.CommonStack.Dps[0].Spec.Replicas)
				err := verifier.VerifyTargetsHaveQUICServerIDs(ctx, tf, tgARN, targetNumber)
				Expect(err).NotTo(HaveOccurred())
			})

			By("verifying TargetGroupBinding status mirrors the target group", func() {
				awsSecretARN, err := verifier.GetTargetGroupQuicCidEncryptionSecretARN(ctx, tf, lbARN, tgARN)
				Expect(err).NotTo(HaveOccurred())
				Expect(awsSecretARN).ToNot(BeEmpty())

				Eventually(func() bool {
					tgb := getTargetGroupBinding()
					if tgb.Status.QuicCidEncryption == nil {
						return false
					}
					return tgb.Status.QuicCidEncryption.SecretArn == awsSecretARN &&
						tgb.Status.QuicCidEncryption.SecretStatus == string(elbv2types.QuicCidEncryptionSecretStatusEnumActive)
				}, utils.PollTimeoutLong, utils.PollIntervalMedium).Should(BeTrue(),
					"TargetGroupBinding status should report secretArn %v with status active", awsSecretARN)
			})
		})
	})

	Context("with QUIC CID encryption enabled and CustomerManaged delivery", func() {
		It("should enable encryption and record CustomerManaged delivery on the TargetGroupBinding", func() {
			// Unlike the Service path, key delivery is a typed field here rather than a JSON
			// annotation, so there is no parsing step that can reject the value.
			ipTargetType := elbv2gw.TargetTypeIP
			deployAndResolveLB(elbv2gw.TargetGroupConfigurationSpec{
				DefaultConfiguration: elbv2gw.TargetGroupProps{
					TargetType: &ipTargetType,
					QuicCidEncryption: &elbv2gw.QuicCidEncryptionConfiguration{
						Enabled: true,
					},
					QuicCidEncryptionKeyDelivery: &elbv2gw.QuicCidEncryptionKeyDelivery{
						Mode: elbv2gw.QuicCidEncryptionKeyDeliveryModeCustomerManaged,
					},
				},
			})

			By("verifying the target group still has encryption enabled", func() {
				// Key delivery decides who hands the key to the pods, never whether the load
				// balancer encrypts connection IDs.
				err := verifier.VerifyTargetGroupQuicCidEncryption(ctx, tf, lbARN, tgARN, verifier.QuicCidEncryptionExpectation{
					Enabled:      true,
					SecretStatus: elbv2types.QuicCidEncryptionSecretStatusEnumActive,
				})
				Expect(err).NotTo(HaveOccurred())
			})

			By("verifying the TargetGroupBinding records CustomerManaged delivery", func() {
				Eventually(func() bool {
					tgb := getTargetGroupBinding()
					return tgb.Spec.QuicCidEncryptionKeyDelivery != nil &&
						tgb.Spec.QuicCidEncryptionKeyDelivery.Mode ==
							elbv2api.QuicCidEncryptionKeyDeliveryModeCustomerManaged
				}, utils.PollTimeoutShort, utils.PollIntervalMedium).Should(BeTrue(),
					"TargetGroupBinding spec should record CustomerManaged key delivery")
			})

			By("verifying the secret ARN is still surfaced for the customer to consume", func() {
				// With CustomerManaged delivery the ARN on status is the entire contract.
				Eventually(func() bool {
					tgb := getTargetGroupBinding()
					return tgb.Status.QuicCidEncryption != nil && tgb.Status.QuicCidEncryption.SecretArn != ""
				}, utils.PollTimeoutLong, utils.PollIntervalMedium).Should(BeTrue())
			})
		})
	})

	Context("without QUIC CID encryption", func() {
		It("should create a QUIC target group with no encryption (control test)", func() {
			ipTargetType := elbv2gw.TargetTypeIP
			deployAndResolveLB(elbv2gw.TargetGroupConfigurationSpec{
				DefaultConfiguration: elbv2gw.TargetGroupProps{
					TargetType: &ipTargetType,
				},
			})

			By("verifying the target group has no QUIC CID encryption", func() {
				err := verifier.VerifyTargetGroupQuicCidEncryption(ctx, tf, lbARN, tgARN, verifier.QuicCidEncryptionExpectation{
					Enabled: false,
				})
				Expect(err).NotTo(HaveOccurred())
			})

			By("verifying targets still have QUIC server IDs", func() {
				// Server-ID injection is independent of CID encryption. Asserting it keeps the
				// control test honest: it shows the negative assertion above is not passing
				// simply because QUIC itself failed to configure.
				targetNumber := int(*stack.Resources.CommonStack.Dps[0].Spec.Replicas)
				err := verifier.VerifyTargetsHaveQUICServerIDs(ctx, tf, tgARN, targetNumber)
				Expect(err).NotTo(HaveOccurred())
			})

			By("verifying TargetGroupBinding status reports no encryption", func() {
				tgb := getTargetGroupBinding()
				if tgb.Status.QuicCidEncryption != nil {
					Expect(tgb.Status.QuicCidEncryption.SecretArn).To(BeEmpty())
				}
			})
		})
	})
})
