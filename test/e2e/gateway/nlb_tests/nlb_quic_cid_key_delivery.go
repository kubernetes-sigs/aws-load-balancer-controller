package nlb_tests

import (
	"context"
	"fmt"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	elbv2types "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	elbv2api "sigs.k8s.io/aws-load-balancer-controller/v3/apis/elbv2/v1beta1"
	elbv2gw "sigs.k8s.io/aws-load-balancer-controller/v3/apis/gateway/v1"
	quicinject "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/inject/quic"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/quiccid"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/e2e/gateway/test_resources"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/utils"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/verifier"
	"sigs.k8s.io/controller-runtime/pkg/client"
	secretsstorev1 "sigs.k8s.io/secrets-store-csi-driver/apis/v1"
	"sigs.k8s.io/yaml"
)

const (
	// quicCidGatewayPort is the Service port encryption is enabled on.
	quicCidGatewayPort = 8080

	// quicCidGatewayReplicas is the replica count the mount specs scale up to. The stack deploys
	// at zero; see DeployQUICCidEncryption for why.
	quicCidGatewayReplicas = 2
)

// quicCidGatewaySPCGVK identifies the CSI driver CRD, so the specs can skip when it is absent.
var quicCidGatewaySPCGVK = secretsstorev1.SchemeGroupVersion.WithKind("SecretProviderClass")

// quicCidGatewayServiceName is the Service BuildUDPServiceSpec creates. Taken from the constant
// because it feeds the SecretProviderClass name and the injected CSI volume name.
var quicCidGatewayServiceName = test_resources.UDPDefaultName

// Gateway-path counterparts of the Service-path key delivery specs. The fixture configures
// encryption on BOTH the TargetGroupConfiguration and the Service: the Gateway side gets an SPC
// created, the Service annotations are what make the webhook mount it.
var _ = Describe("test nlb gateway with QUIC CID encryption key delivery", func() {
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
		if tf.Options.IPFamily == framework.IPv6 {
			Skip("QUIC does not support IPv6")
		}
		if !tf.Options.EnableQuicCidTests {
			Skip("Skipping QUIC CID encryption tests; pass --enable-quic-cid-tests on a cluster in a region where QUIC CID encryption is available")
		}
		if !tf.Options.EnableQuicCidDeliveryTests {
			Skip("Skipping QUIC CID key delivery tests; pass --enable-quic-cid-delivery-tests on a cluster with the Secrets Store CSI driver and ASCP installed")
		}
		if tf.Options.QuicCidKeyReaderRoleARN == "" {
			Skip("Skipping QUIC CID key delivery tests; --quic-cid-key-reader-role-arn is required so test pods can read the managed secret")
		}
		// Checked explicitly so the skip reason is clear, rather than surfacing as a mount timeout.
		if _, err := tf.K8sClient.RESTMapper().RESTMapping(
			quicCidGatewaySPCGVK.GroupKind(), quicCidGatewaySPCGVK.Version); err != nil {
			Skip("Skipping QUIC CID key delivery tests; the SecretProviderClass CRD is not installed on this cluster")
		}
		ctx = context.Background()
		stack = NLBTestStack{}
	})

	AfterEach(func() {
		if stack.Resources == nil {
			return
		}
		stack.Cleanup(ctx, tf)
	})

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

	// buildTGConfSpec returns a TargetGroupConfigurationSpec with encryption enabled and the given
	// key delivery mode. A nil mode leaves the block off entirely, which the controller defaults
	// to LBCManaged.
	buildTGConfSpec := func(mode *elbv2gw.QuicCidEncryptionKeyDeliveryMode) elbv2gw.TargetGroupConfigurationSpec {
		ipTargetType := elbv2gw.TargetTypeIP
		props := elbv2gw.TargetGroupProps{
			TargetType: &ipTargetType,
			QuicCidEncryption: &elbv2gw.QuicCidEncryptionConfiguration{
				Enabled: true,
			},
		}
		if mode != nil {
			props.QuicCidEncryptionKeyDelivery = &elbv2gw.QuicCidEncryptionKeyDelivery{
				Mode: *mode,
			}
		}
		return elbv2gw.TargetGroupConfigurationSpec{DefaultConfiguration: props}
	}

	// deployAndResolveLB deploys the gateway stack at zero replicas and resolves the load balancer
	// and its target group.
	deployAndResolveLB := func(tgConfSpec elbv2gw.TargetGroupConfigurationSpec) {
		By("deploying gateway stack", func() {
			err := stack.DeployQUICCidEncryption(ctx, tf, buildLBConfSpec(), tgConfSpec, map[string]string{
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

		By("resolving the target group ARN", func() {
			targetGroups, err := tf.TGManager.GetTargetGroupsForLoadBalancer(ctx, lbARN)
			Expect(err).NotTo(HaveOccurred())
			Expect(len(targetGroups)).To(Equal(1))
			tgARN = awssdk.ToString(targetGroups[0].TargetGroupArn)
			Expect(tgARN).ToNot(BeEmpty())
		})

		By("verifying the target group has QUIC CID encryption enabled", func() {
			err := verifier.VerifyTargetGroupQuicCidEncryption(ctx, tf, lbARN, tgARN, verifier.QuicCidEncryptionExpectation{
				Enabled:      true,
				SecretStatus: elbv2types.QuicCidEncryptionSecretStatusEnumActive,
			})
			Expect(err).NotTo(HaveOccurred())
		})
	}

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

	expectedSPCName := func() string {
		return quiccid.SecretProviderClassName(quicCidGatewayServiceName, fmt.Sprintf("%d", quicCidGatewayPort))
	}

	getSecretProviderClass := func(spcName string) (*secretsstorev1.SecretProviderClass, error) {
		spc := &secretsstorev1.SecretProviderClass{}
		err := tf.K8sClient.Get(ctx, client.ObjectKey{
			Namespace: stack.GetNamespace(),
			Name:      spcName,
		}, spc)
		return spc, err
	}

	// awaitSecretProviderClass blocks until the SPC exists. Specs that admit pods must call this
	// first, since the injected CSI volume names it.
	awaitSecretProviderClass := func() *secretsstorev1.SecretProviderClass {
		spcName := expectedSPCName()
		var spc *secretsstorev1.SecretProviderClass
		Eventually(func() bool {
			var err error
			spc, err = getSecretProviderClass(spcName)
			return err == nil
		}, utils.PollTimeoutLong, utils.PollIntervalMedium).Should(BeTrue(),
			"expected SecretProviderClass %v/%v to exist", stack.GetNamespace(), spcName)
		return spc
	}

	listPods := func() []corev1.Pod {
		podList := &corev1.PodList{}
		err := tf.K8sClient.List(ctx, podList, client.InNamespace(stack.GetNamespace()))
		Expect(err).NotTo(HaveOccurred())
		return podList.Items
	}

	Context("with LBCManaged key delivery", func() {
		It("should create a correctly shaped SecretProviderClass owned by the TargetGroupBinding", func() {
			deployAndResolveLB(buildTGConfSpec(nil))

			spcName := expectedSPCName()
			spc := awaitSecretProviderClass()

			By("verifying the provider and parameters", func() {
				Expect(string(spc.Spec.Provider)).To(Equal("aws"))
				Expect(spc.Spec.Parameters).To(HaveKey("objects"))
				Expect(spc.Spec.Parameters["region"]).To(Equal(tf.Options.AWSRegion))
				// Driven by the cluster-wide --quic-cid-encryption-use-pod-identity flag, which
				// defaults to false (IRSA) — the identity the fixture sets up.
				Expect(spc.Spec.Parameters["usePodIdentity"]).To(Equal("false"))
			})

			By("verifying the objects block targets the managed secret with the three key files", func() {
				awsSecretARN, err := verifier.GetTargetGroupQuicCidEncryptionSecretARN(ctx, tf, lbARN, tgARN)
				Expect(err).NotTo(HaveOccurred())
				Expect(awsSecretARN).ToNot(BeEmpty())

				// Round-tripped into typed structs rather than substring matched, so a malformed
				// block fails loudly.
				var objects []struct {
					ObjectName string `json:"objectName"`
					ObjectType string `json:"objectType"`
					JMESPath   []struct {
						Path        string `json:"path"`
						ObjectAlias string `json:"objectAlias"`
					} `json:"jmesPath"`
				}
				Expect(yaml.Unmarshal([]byte(spc.Spec.Parameters["objects"]), &objects)).To(Succeed())
				Expect(objects).To(HaveLen(1))
				Expect(objects[0].ObjectName).To(Equal(awsSecretARN),
					"the SecretProviderClass should fetch the same secret the target group reports")
				Expect(objects[0].ObjectType).To(Equal("secretsmanager"))

				aliases := map[string]string{}
				for _, entry := range objects[0].JMESPath {
					aliases[entry.ObjectAlias] = entry.Path
				}
				Expect(aliases).To(Equal(map[string]string{
					quiccid.QUICKeyObjectAlias:   "keyMaterial",
					quiccid.QUICSlotObjectAlias:  "to_string(slotIndex)",
					quiccid.QUICKeyIDObjectAlias: "versionId",
				}))
			})

			By("verifying the SecretProviderClass is controller-owned by the TargetGroupBinding", func() {
				// Ownership is what makes the garbage collection spec below work.
				tgb := getTargetGroupBinding()
				Expect(spc.OwnerReferences).To(HaveLen(1))
				owner := spc.OwnerReferences[0]
				Expect(owner.Kind).To(Equal("TargetGroupBinding"))
				Expect(owner.Name).To(Equal(tgb.Name))
				Expect(owner.UID).To(Equal(tgb.UID))
				Expect(owner.Controller).ToNot(BeNil())
				Expect(*owner.Controller).To(BeTrue())
			})

			By("verifying the name is the same one the Service path produces", func() {
				// The name derives from Service and port, not from the Gateway or route.
				Expect(spc.Name).To(Equal(spcName))
			})
		})

		It("should mount the key into the QUIC container of every pod", func() {
			deployAndResolveLB(buildTGConfSpec(nil))
			awaitSecretProviderClass()

			By("scaling the deployment up now that the Gateway and SecretProviderClass both exist", func() {
				Expect(stack.ScaleDeployment(ctx, tf, quicCidGatewayReplicas)).To(Succeed())
			})

			spcName := expectedSPCName()
			expectedVolumeName := quicinject.CidKeyVolumeNameForTarget(quicCidGatewayServiceName, fmt.Sprintf("%d", quicCidGatewayPort))

			By("verifying each pod has the CSI volume and key-dir environment variable", func() {
				pods := listPods()
				Expect(pods).To(HaveLen(quicCidGatewayReplicas))

				for _, pod := range pods {
					var csiVolume *corev1.Volume
					for i := range pod.Spec.Volumes {
						if pod.Spec.Volumes[i].Name == expectedVolumeName {
							csiVolume = &pod.Spec.Volumes[i]
							break
						}
					}
					Expect(csiVolume).ToNot(BeNil(),
						"pod %v should carry CSI volume %v", pod.Name, expectedVolumeName)
					Expect(csiVolume.CSI).ToNot(BeNil())
					Expect(csiVolume.CSI.Driver).To(Equal("secrets-store.csi.k8s.io"))
					Expect(csiVolume.CSI.VolumeAttributes["secretProviderClass"]).To(Equal(spcName))

					quicContainer := gwContainerByName(pod.Spec.Containers, "app")
					Expect(quicContainer).ToNot(BeNil())
					Expect(gwEnvValue(quicContainer, "AWS_LBC_QUIC_CID_KEY_DIR")).To(Equal("/etc/aws-lbc/quic-cid"))
					Expect(gwMountPathForVolume(quicContainer, expectedVolumeName)).To(Equal("/etc/aws-lbc/quic-cid"))
				}
			})

			By("verifying the CSI driver reports the key actually mounted", func() {
				// Stronger than pod readiness: the driver's own report that it fetched and
				// mounted this SPC's secret.
				for _, pod := range listPods() {
					podName := pod.Name
					Eventually(func() bool {
						statusList := &secretsstorev1.SecretProviderClassPodStatusList{}
						if err := tf.K8sClient.List(ctx, statusList, client.InNamespace(stack.GetNamespace())); err != nil {
							return false
						}
						for _, status := range statusList.Items {
							if status.Status.PodName == podName &&
								status.Status.SecretProviderClassName == spcName {
								return status.Status.Mounted
							}
						}
						return false
					}, utils.PollTimeoutLong, utils.PollIntervalMedium).Should(BeTrue(),
						"CSI driver should report SecretProviderClass %v mounted for pod %v", spcName, podName)
				}
			})

			By("verifying targets carry QUIC server IDs", func() {
				err := verifier.VerifyTargetsHaveQUICServerIDs(ctx, tf, tgARN, quicCidGatewayReplicas)
				Expect(err).NotTo(HaveOccurred())
			})
		})

		It("should garbage collect the SecretProviderClass when the route is deleted", func() {
			deployAndResolveLB(buildTGConfSpec(nil))

			spcName := expectedSPCName()
			namespace := stack.GetNamespace()

			By("confirming the SecretProviderClass exists before deletion", func() {
				awaitSecretProviderClass()
			})

			By("deleting the UDPRoute", func() {
				// The route, not the Service, is what makes the target group exist here.
				Expect(tf.K8sClient.Delete(ctx, stack.Resources.Udprs[0])).To(Succeed())
			})

			By("verifying the TargetGroupBinding is removed", func() {
				Eventually(func() int {
					tgbList := &elbv2api.TargetGroupBindingList{}
					if err := tf.K8sClient.List(ctx, tgbList, client.InNamespace(namespace)); err != nil {
						return -1
					}
					return len(tgbList.Items)
				}, utils.PollTimeoutLong, utils.PollIntervalMedium).Should(Equal(0))
			})

			By("verifying the SecretProviderClass follows by owner reference", func() {
				// Asserted after the TargetGroupBinding is gone rather than alongside it: the SPC
				// is owner-garbage-collected, so it can only disappear once its owner has, and
				// Kubernetes garbage collection is asynchronous.
				Eventually(func() bool {
					_, err := getSecretProviderClass(spcName)
					return apierrs.IsNotFound(err)
				}, utils.PollTimeoutLong, utils.PollIntervalMedium).Should(BeTrue(),
					"SecretProviderClass %v/%v should be garbage collected with its owner", namespace, spcName)
			})
		})
	})

	Context("with CustomerManaged key delivery", func() {
		It("should not create a SecretProviderClass", func() {
			customerManaged := elbv2gw.QuicCidEncryptionKeyDeliveryModeCustomerManaged
			deployAndResolveLB(buildTGConfSpec(&customerManaged))

			By("verifying the TargetGroupBinding records CustomerManaged delivery", func() {
				Eventually(func() bool {
					tgb := getTargetGroupBinding()
					return tgb.Spec.QuicCidEncryptionKeyDelivery != nil &&
						tgb.Spec.QuicCidEncryptionKeyDelivery.Mode ==
							elbv2api.QuicCidEncryptionKeyDeliveryModeCustomerManaged
				}, utils.PollTimeoutShort, utils.PollIntervalMedium).Should(BeTrue())
			})

			By("verifying no SecretProviderClass is created", func() {
				// Consistently, not just once: the SPC controller reconciles on TargetGroupBinding
				// changes, so a single immediate check could pass before it ever ran.
				spcName := expectedSPCName()
				Consistently(func() bool {
					_, err := getSecretProviderClass(spcName)
					return apierrs.IsNotFound(err)
				}, utils.PollTimeoutShort, utils.PollIntervalMedium).Should(BeTrue(),
					"CustomerManaged delivery must not generate SecretProviderClass %v", spcName)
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
})

// gwContainerByName returns the named container, or nil.
func gwContainerByName(containers []corev1.Container, name string) *corev1.Container {
	for i := range containers {
		if containers[i].Name == name {
			return &containers[i]
		}
	}
	return nil
}

// gwEnvValue returns the value of the named environment variable, or the empty string when absent.
func gwEnvValue(container *corev1.Container, envName string) string {
	for _, env := range container.Env {
		if env.Name == envName {
			return env.Value
		}
	}
	return ""
}

// gwMountPathForVolume returns the path the named volume is mounted at in the container, or the
// empty string when the container does not mount it.
func gwMountPathForVolume(container *corev1.Container, volumeName string) string {
	for _, mount := range container.VolumeMounts {
		if mount.Name == volumeName {
			return mount.MountPath
		}
	}
	return ""
}
