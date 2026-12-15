package service

import (
	"context"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	elbv2types "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	elbv2api "sigs.k8s.io/aws-load-balancer-controller/v3/apis/elbv2/v1beta1"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/utils"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/verifier"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// secretProviderClassGVK identifies the Secrets Store CSI driver CRD that LBC-managed key
// delivery depends on. These specs cover the control plane only and deliberately do not require
// the driver, so the one spec whose outcome depends on its absence checks for it at runtime
// rather than assuming.
var secretProviderClassGVK = schema.GroupVersionKind{
	Group:   "secrets-store.csi.x-k8s.io",
	Version: "v1",
	Kind:    "SecretProviderClass",
}

var _ = Describe("NLB QUIC CID encryption", func() {
	var (
		ctx         context.Context
		deployment  *appsv1.Deployment
		numReplicas int32
		name        string
		dnsName     string
		lbARN       string
		tgARN       string
		labels      map[string]string
		stack       NLBIPTestStack
	)

	BeforeEach(func() {
		if !tf.Options.EnableQuicCidTests {
			Skip("Skipping QUIC CID encryption tests; pass --enable-quic-cid-tests on a cluster in a region where QUIC CID encryption is available")
		}
		if tf.Options.IPFamily == framework.IPv6 {
			Skip("QUIC does not support IPv6")
		}
		ctx = context.Background()
		numReplicas = 2
		stack = NLBIPTestStack{}
		name = "quic-cid-e2e"
		labels = map[string]string{
			"app.kubernetes.io/name":     "quic-cid-test",
			"app.kubernetes.io/instance": name,
		}
		dpImage := utils.GetDeploymentImage(tf.Options.TestImageRegistry, utils.HelloImage)

		// The pod carries the QUIC server-ID annotation but deliberately NOT
		// aws-load-balancer-quic-cid-encryption-enabled-containers. That second annotation is
		// what makes the key-mount webhook inject a CSI volume referencing a SecretProviderClass,
		// and without the Secrets Store CSI driver installed such a pod would never leave
		// ContainerCreating, so ResourceStack.Deploy would block in waitUntilDeploymentReady.
		// Omitting it keeps these specs to the control plane and free of cluster prerequisites.
		deployment = &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name: name,
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: &numReplicas,
				Selector: &metav1.LabelSelector{
					MatchLabels: labels,
				},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Labels: labels,
						Annotations: map[string]string{
							"service.beta.kubernetes.io/aws-load-balancer-quic-enabled-containers": "app",
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:            "app",
								ImagePullPolicy: corev1.PullAlways,
								Image:           dpImage,
								Ports: []corev1.ContainerPort{
									{
										ContainerPort: appContainerPort,
									},
								},
							},
						},
					},
				},
			},
		}
	})

	AfterEach(func() {
		// Nothing to tear down if the spec skipped before deploying. Checked rather than relying
		// on the IPv6 guard alone: the CSI-driver-absent spec skips at runtime whenever the CRD is
		// installed, and ResourceStack.Cleanup dereferences a nil receiver in that case, panicking
		// inside AfterEach. Ginkgo still reports the spec as SKIPPED and the suite as passing, so
		// the panic is invisible without -vv.
		if stack.resourceStack == nil {
			return
		}
		err := stack.Cleanup(ctx, tf)
		Expect(err).NotTo(HaveOccurred())
	})

	// buildService returns the QUIC Service used by every spec below, with any extra annotations
	// merged over the common set.
	buildService := func(extraAnnotations map[string]string) *corev1.Service {
		annotations := map[string]string{
			"service.beta.kubernetes.io/aws-load-balancer-type":               "nlb-ip",
			"service.beta.kubernetes.io/aws-load-balancer-scheme":             "internet-facing",
			"service.beta.kubernetes.io/aws-load-balancer-quic-enabled-ports": "80",
			"service.beta.kubernetes.io/aws-load-balancer-disable-nlb-sg":     "true",
		}
		for k, v := range extraAnnotations {
			annotations[k] = v
		}
		return &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Annotations: annotations,
			},
			Spec: corev1.ServiceSpec{
				Type:     corev1.ServiceTypeLoadBalancer,
				Selector: labels,
				Ports: []corev1.ServicePort{
					{
						Port:       80,
						TargetPort: intstr.FromInt(80),
						Protocol:   corev1.ProtocolUDP,
					},
				},
			},
		}
	}

	// deployAndResolveLB deploys the stack and resolves the load balancer and its single target
	// group, which every spec needs before it can assert anything.
	deployAndResolveLB := func(svc *corev1.Service) {
		By("deploying stack", func() {
			err := stack.Deploy(ctx, tf, svc, deployment, nil, nil, map[string]string{
				"elbv2.k8s.aws/quic-server-id-inject": "enabled",
			})
			Expect(err).NotTo(HaveOccurred())
		})

		By("checking service status for lb dns name", func() {
			Eventually(func() string {
				dnsName = stack.GetLoadBalancerIngressHostName()
				return dnsName
			}, utils.PollTimeoutLong, utils.PollIntervalMedium).ShouldNot(BeEmpty())
		})

		By("querying AWS loadbalancer from the dns name", func() {
			var err error
			lbARN, err = tf.LBManager.FindLoadBalancerByDNSName(ctx, dnsName)
			Expect(err).NotTo(HaveOccurred())
			Expect(lbARN).ToNot(BeEmpty())
		})

		By("verifying load balancer has a QUIC listener and target group", func() {
			err := verifier.VerifyAWSLoadBalancerResources(ctx, tf, lbARN, verifier.LoadBalancerExpectation{
				Type:   "network",
				Scheme: "internet-facing",
				Listeners: map[string]string{
					"80": "QUIC",
				},
				TargetGroups: []verifier.ExpectedTargetGroup{
					{
						Protocol:   "QUIC",
						Port:       80,
						NumTargets: int(numReplicas),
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

	// getTargetGroupBinding returns the single TargetGroupBinding the controller created for the
	// stack's Service.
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
		It("Should enable encryption on the target group and surface the managed secret", func() {
			deployAndResolveLB(buildService(map[string]string{
				"service.beta.kubernetes.io/aws-load-balancer-quic-cid-encryption": "true",
			}))

			By("verifying the target group has QUIC CID encryption with an active managed secret", func() {
				err := verifier.VerifyTargetGroupQuicCidEncryption(ctx, tf, lbARN, tgARN, verifier.QuicCidEncryptionExpectation{
					Enabled:      true,
					SecretStatus: elbv2types.QuicCidEncryptionSecretStatusEnumActive,
				})
				Expect(err).NotTo(HaveOccurred())
			})

			By("verifying targets have QUIC server IDs", func() {
				err := verifier.VerifyTargetsHaveQUICServerIDs(ctx, tf, tgARN, int(numReplicas))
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

			By("verifying the key-delivery mode defaults to LBCManaged without being written to spec", func() {
				// The controller defaults an omitted key-delivery block to LBCManaged in code
				// rather than on the CRD, so that the block is not stamped onto every
				// TargetGroupBinding. An absent block here is therefore the expected state, not
				// a missing default.
				tgb := getTargetGroupBinding()
				if tgb.Spec.QuicCidEncryptionKeyDelivery != nil {
					Expect(tgb.Spec.QuicCidEncryptionKeyDelivery.Mode).To(
						Equal(elbv2api.QuicCidEncryptionKeyDeliveryModeLBCManaged))
				}
			})
		})
	})

	Context("with QUIC CID encryption enabled and CustomerManaged key delivery", func() {
		It("Should enable encryption and record CustomerManaged delivery on the TargetGroupBinding", func() {
			// Parsed with ParseJSONAnnotation into a {mode} struct, so the value must be a JSON
			// object. A bare "CustomerManaged" fails model build with
			// "invalid character 'C' looking for beginning of value".
			deployAndResolveLB(buildService(map[string]string{
				"service.beta.kubernetes.io/aws-load-balancer-quic-cid-encryption":              "true",
				"service.beta.kubernetes.io/aws-load-balancer-quic-cid-encryption-key-delivery": `{"mode":"CustomerManaged"}`,
			}))

			By("verifying the target group still has QUIC CID encryption enabled", func() {
				// Key delivery is a controller-side concern only: it changes who hands the key to
				// the pods, never whether the load balancer encrypts connection IDs.
				err := verifier.VerifyTargetGroupQuicCidEncryption(ctx, tf, lbARN, tgARN, verifier.QuicCidEncryptionExpectation{
					Enabled:      true,
					SecretStatus: elbv2types.QuicCidEncryptionSecretStatusEnumActive,
				})
				Expect(err).NotTo(HaveOccurred())
			})

			By("verifying the TargetGroupBinding records CustomerManaged delivery", func() {
				Eventually(func() bool {
					tgb := getTargetGroupBinding()
					if tgb.Spec.QuicCidEncryptionKeyDelivery == nil {
						return false
					}
					return tgb.Spec.QuicCidEncryptionKeyDelivery.Mode ==
						elbv2api.QuicCidEncryptionKeyDeliveryModeCustomerManaged
				}, utils.PollTimeoutShort, utils.PollIntervalMedium).Should(BeTrue(),
					"TargetGroupBinding spec should record CustomerManaged key delivery")
			})

			By("verifying the secret ARN is still surfaced on status for the customer to consume", func() {
				// CustomerManaged delivery means the customer wires up the key themselves, so the
				// ARN on status is the entire contract and must be populated.
				Eventually(func() bool {
					tgb := getTargetGroupBinding()
					return tgb.Status.QuicCidEncryption != nil && tgb.Status.QuicCidEncryption.SecretArn != ""
				}, utils.PollTimeoutLong, utils.PollIntervalMedium).Should(BeTrue())
			})
		})
	})

	Context("without QUIC CID encryption", func() {
		It("Should create a QUIC target group with no encryption (control test)", func() {
			deployAndResolveLB(buildService(nil))

			By("verifying the target group has no QUIC CID encryption", func() {
				err := verifier.VerifyTargetGroupQuicCidEncryption(ctx, tf, lbARN, tgARN, verifier.QuicCidEncryptionExpectation{
					Enabled: false,
				})
				Expect(err).NotTo(HaveOccurred())
			})

			By("verifying targets still have QUIC server IDs", func() {
				// Server-ID injection is independent of CID encryption: a QUIC target group gets
				// server IDs whether or not its connection IDs are encrypted. Asserting it here
				// keeps the control test honest, by showing the encryption assertion above is not
				// passing simply because QUIC itself failed to configure.
				err := verifier.VerifyTargetsHaveQUICServerIDs(ctx, tf, tgARN, int(numReplicas))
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

	// Runs in the DEFAULT CI configuration, and only there. Do not delete this as dead code.
	//
	// scripts/ci_e2e_test.sh defaults ENABLE_QUIC_CID_DELIVERY_TESTS to false, so
	// setup_secrets_store_csi_driver returns early and the driver is never installed; the eksctl
	// cluster template brings up only vpc-cni, so a fresh CI cluster has no SecretProviderClass
	// CRD. That is exactly the state this spec needs, and it is the common case.
	//
	// In the opt-in delivery configuration (ENABLE_QUIC_CID_DELIVERY_TESTS=true) the driver IS
	// installed, so this spec skips and the key delivery specs run instead. The two
	// configurations are complementary: every QUIC CID spec runs in exactly one of them.
	Context("when the Secrets Store CSI driver is not installed", func() {
		It("Should fail open and warn rather than block the target group", func() {
			if _, err := tf.K8sClient.RESTMapper().RESTMapping(
				secretProviderClassGVK.GroupKind(), secretProviderClassGVK.Version); err == nil {
				Skip("SecretProviderClass CRD is installed, so the fail-open path does not apply; " +
					"this spec runs in the default CI configuration, where the driver is not installed")
			}

			deployAndResolveLB(buildService(map[string]string{
				"service.beta.kubernetes.io/aws-load-balancer-quic-cid-encryption": "true",
			}))

			By("verifying encryption is still enabled on the target group", func() {
				// This is the point of fail-open: a missing optional prerequisite must not stop
				// the load balancer from being configured.
				err := verifier.VerifyTargetGroupQuicCidEncryption(ctx, tf, lbARN, tgARN, verifier.QuicCidEncryptionExpectation{
					Enabled:      true,
					SecretStatus: elbv2types.QuicCidEncryptionSecretStatusEnumActive,
				})
				Expect(err).NotTo(HaveOccurred())
			})

			By("verifying the controller emitted SecretsStoreCSIDriverMissing on the TargetGroupBinding", func() {
				tgb := getTargetGroupBinding()
				Eventually(func() bool {
					eventList := &corev1.EventList{}
					if err := tf.K8sClient.List(ctx, eventList, client.InNamespace(stack.GetNamespace())); err != nil {
						return false
					}
					for _, event := range eventList.Items {
						if event.Reason != "SecretsStoreCSIDriverMissing" {
							continue
						}
						if event.InvolvedObject.Kind == "TargetGroupBinding" &&
							event.InvolvedObject.Name == tgb.Name {
							return event.Type == corev1.EventTypeWarning
						}
					}
					return false
				}, utils.PollTimeoutLong, utils.PollIntervalMedium).Should(BeTrue(),
					"expected a Warning event with reason SecretsStoreCSIDriverMissing on TargetGroupBinding %v", tgb.Name)
			})
		})
	})
})
