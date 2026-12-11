package service

import (
	"context"
	"fmt"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	elbv2types "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	elbv2api "sigs.k8s.io/aws-load-balancer-controller/v3/apis/elbv2/v1beta1"
	quicinject "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/inject/quic"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/quiccid"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/utils"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/verifier"
	"sigs.k8s.io/controller-runtime/pkg/client"
	secretsstorev1 "sigs.k8s.io/secrets-store-csi-driver/apis/v1"
	"sigs.k8s.io/yaml"
)

const (
	// keyReaderServiceAccountName must match the ServiceAccount name in the key-reader IAM role's
	// trust policy. See QuicCidKeyDeliveryNamespaceBaseName for the namespace half of that pair.
	keyReaderServiceAccountName = "quic-key-reader"

	// quicCidServicePort is the Service port the specs enable QUIC on. It is part of the
	// SecretProviderClass name and of the injected CSI volume name, so it is shared rather than
	// repeated as a literal.
	quicCidServicePort = 80

	// quicContainerName is the container named in both QUIC pod annotations, so it receives the
	// server ID and the key mount.
	quicContainerName = "app"

	// sidecarContainerName is named in neither annotation. The scoped-injection spec asserts it
	// receives nothing.
	sidecarContainerName = "plain-sidecar"
)

var _ = Describe("NLB QUIC CID encryption key delivery", func() {
	var (
		ctx            context.Context
		deployment     *appsv1.Deployment
		serviceAccount *corev1.ServiceAccount
		numReplicas    int32
		name           string
		dnsName        string
		lbARN          string
		tgARN          string
		labels         map[string]string
		stack          QuicCidKeyDeliveryTestStack
	)

	BeforeEach(func() {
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
		// Checked explicitly rather than left to surface as a mount timeout: without the CRD the
		// controller fail-opens and never creates a SecretProviderClass, so every spec here would
		// fail several minutes later on a symptom instead of the cause.
		if _, err := tf.K8sClient.RESTMapper().RESTMapping(
			secretProviderClassGVK.GroupKind(), secretProviderClassGVK.Version); err != nil {
			Skip("Skipping QUIC CID key delivery tests; the SecretProviderClass CRD is not installed on this cluster")
		}

		ctx = context.Background()
		numReplicas = 2
		stack = QuicCidKeyDeliveryTestStack{}
		name = "quic-cid-delivery"
		labels = map[string]string{
			"app.kubernetes.io/name":     "quic-cid-delivery-test",
			"app.kubernetes.io/instance": name,
		}

		serviceAccount = &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Name: keyReaderServiceAccountName,
				Annotations: map[string]string{
					"eks.amazonaws.com/role-arn": tf.Options.QuicCidKeyReaderRoleARN,
				},
			},
		}

		// Deployed at ZERO replicas on purpose, then scaled up by the specs that need pods.
		//
		// The pod webhook resolves a pod's encryption targets by listing encryption-enabled
		// Services that select it, and the CSI volume it injects names a SecretProviderClass that
		// only exists once the target group has been provisioned and reported a secret ARN. Both
		// are therefore preconditions for admitting a pod, and ResourceStack.Deploy creates the
		// Deployment BEFORE the Service.
		//
		// Zero replicas lets the Service provision with no pods to race, so pods are admitted
		// only after both preconditions hold. It also matches the real customer sequence:
		// Service and load balancer first, workload second.
		zeroReplicas := int32(0)
		dpImage := utils.GetDeploymentImage(tf.Options.TestImageRegistry, utils.HelloImage)
		deployment = &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name: name,
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: &zeroReplicas,
				Selector: &metav1.LabelSelector{
					MatchLabels: labels,
				},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Labels: labels,
						Annotations: map[string]string{
							"service.beta.kubernetes.io/aws-load-balancer-quic-enabled-containers":                quicContainerName,
							"service.beta.kubernetes.io/aws-load-balancer-quic-cid-encryption-enabled-containers": quicContainerName,
						},
					},
					Spec: corev1.PodSpec{
						ServiceAccountName: keyReaderServiceAccountName,
						Containers: []corev1.Container{
							{
								Name:            quicContainerName,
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
		if stack.resourceStack == nil {
			return
		}
		err := stack.Cleanup(ctx, tf)
		Expect(err).NotTo(HaveOccurred())
	})

	buildService := func(extraAnnotations map[string]string) *corev1.Service {
		annotations := map[string]string{
			"service.beta.kubernetes.io/aws-load-balancer-type":                "nlb-ip",
			"service.beta.kubernetes.io/aws-load-balancer-scheme":              "internet-facing",
			"service.beta.kubernetes.io/aws-load-balancer-quic-enabled-ports":  fmt.Sprintf("%d", quicCidServicePort),
			"service.beta.kubernetes.io/aws-load-balancer-quic-cid-encryption": "true",
			"service.beta.kubernetes.io/aws-load-balancer-disable-nlb-sg":      "true",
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
						Port:       quicCidServicePort,
						TargetPort: intstr.FromInt(appContainerPort),
						Protocol:   corev1.ProtocolUDP,
					},
				},
			},
		}
	}

	// deployAndResolveLB deploys the stack and resolves the load balancer and its target group.
	// Reaching the end of this proves the mount already worked: the pods carry an injected CSI
	// volume, so a pod whose key could not be fetched stays in ContainerCreating and the
	// deployment never becomes ready.
	deployAndResolveLB := func(svc *corev1.Service) {
		By("deploying stack", func() {
			err := stack.Deploy(ctx, tf, svc, deployment, serviceAccount, map[string]string{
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
		return quiccid.SecretProviderClassName(name, fmt.Sprintf("%d", quicCidServicePort))
	}

	getSecretProviderClass := func(spcName string) (*secretsstorev1.SecretProviderClass, error) {
		spc := &secretsstorev1.SecretProviderClass{}
		err := tf.K8sClient.Get(ctx, client.ObjectKey{
			Namespace: stack.GetNamespace(),
			Name:      spcName,
		}, spc)
		return spc, err
	}

	// awaitSecretProviderClass blocks until the controller has created the SecretProviderClass and
	// returns it. Every spec that admits a pod must call this first: the injected CSI volume names
	// this object, so a pod admitted before it exists fails to mount.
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

	// scaleUpPods brings the deployment to its real replica count. Call only after
	// awaitSecretProviderClass, so every pod is admitted with both preconditions satisfied.
	scaleUpPods := func() {
		By("scaling the deployment up now that the Service and SecretProviderClass both exist", func() {
			// Bound the readiness wait. If the CSI provider cannot read the key the pods never
			// become available, and an unbounded wait would consume the remaining suite timeout
			// instead of failing this spec. ctx is left alone so cleanup keeps its own deadline.
			scaleCtx, cancel := context.WithTimeout(ctx, utils.PollTimeoutLong)
			defer cancel()
			Expect(stack.ScaleDeployment(scaleCtx, tf, numReplicas)).To(Succeed())
		})
	}

	listPods := func() []corev1.Pod {
		podList := &corev1.PodList{}
		err := tf.K8sClient.List(ctx, podList, client.InNamespace(stack.GetNamespace()), client.MatchingLabels(labels))
		Expect(err).NotTo(HaveOccurred())
		return podList.Items
	}

	Context("with LBCManaged key delivery", func() {
		It("Should create a correctly shaped SecretProviderClass owned by the TargetGroupBinding", func() {
			deployAndResolveLB(buildService(nil))

			var spc *secretsstorev1.SecretProviderClass

			By("verifying the SecretProviderClass exists at the deterministic name", func() {
				// The name is documented as customer-computable, so asserting the exact value
				// (rather than discovering it by listing) is part of the contract under test.
				spc = awaitSecretProviderClass()
			})

			By("verifying the provider and parameters", func() {
				Expect(string(spc.Spec.Provider)).To(Equal("aws"))
				Expect(spc.Spec.Parameters).To(HaveKey("objects"))
				Expect(spc.Spec.Parameters["region"]).To(Equal(tf.Options.AWSRegion))
				// usePodIdentity is driven by the cluster-wide --quic-cid-encryption-use-pod-identity
				// controller flag, which defaults to false (IRSA). The specs provide an IRSA role,
				// so false is the value that matches the identity they set up.
				Expect(spc.Spec.Parameters["usePodIdentity"]).To(Equal("false"))
			})

			By("verifying the objects block targets the managed secret with the three key files", func() {
				awsSecretARN, err := verifier.GetTargetGroupQuicCidEncryptionSecretARN(ctx, tf, lbARN, tgARN)
				Expect(err).NotTo(HaveOccurred())
				Expect(awsSecretARN).ToNot(BeEmpty())

				// Round-trip the objects YAML into typed structs rather than substring matching,
				// so a malformed or reordered block fails loudly instead of passing on a
				// coincidental match.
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
				// Ownership is what makes teardown work: the garbage collection spec below relies
				// on this reference, so assert it directly rather than inferring it from deletion.
				tgb := getTargetGroupBinding()
				Expect(spc.OwnerReferences).To(HaveLen(1))
				owner := spc.OwnerReferences[0]
				Expect(owner.Kind).To(Equal("TargetGroupBinding"))
				Expect(owner.Name).To(Equal(tgb.Name))
				Expect(owner.UID).To(Equal(tgb.UID))
				Expect(owner.Controller).ToNot(BeNil())
				Expect(*owner.Controller).To(BeTrue())
			})
		})

		It("Should mount the key into the QUIC container of every pod", func() {
			deployAndResolveLB(buildService(nil))
			awaitSecretProviderClass()
			scaleUpPods()

			spcName := expectedSPCName()
			expectedVolumeName := quicinject.CidKeyVolumeNameForTarget(name, fmt.Sprintf("%d", quicCidServicePort))

			By("verifying each pod has the CSI volume and key-dir environment variable", func() {
				pods := listPods()
				Expect(pods).To(HaveLen(int(numReplicas)))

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
					Expect(csiVolume.CSI.ReadOnly).ToNot(BeNil())
					Expect(*csiVolume.CSI.ReadOnly).To(BeTrue())
					Expect(csiVolume.CSI.VolumeAttributes["secretProviderClass"]).To(Equal(spcName))

					quicContainer := containerByName(pod.Spec.Containers, quicContainerName)
					Expect(quicContainer).ToNot(BeNil())
					Expect(envValue(quicContainer, "AWS_LBC_QUIC_CID_KEY_DIR")).To(Equal("/etc/aws-lbc/quic-cid"))
					Expect(mountPathForVolume(quicContainer, expectedVolumeName)).To(Equal("/etc/aws-lbc/quic-cid"))
				}
			})

			By("verifying the CSI driver reports the key actually mounted", func() {
				// Pod readiness alone proves the kubelet published the volume. This asserts the
				// stronger claim, using the driver's own per-pod report: that it fetched the
				// secret for this SecretProviderClass and mounted it. A permission or provider
				// failure leaves mounted=false or no status object at all.
				pods := listPods()
				for _, pod := range pods {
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
		})

		It("Should inject only into containers named in the annotation", func() {
			deployAndResolveLB(buildService(nil))
			awaitSecretProviderClass()

			expectedVolumeName := quicinject.CidKeyVolumeNameForTarget(name, fmt.Sprintf("%d", quicCidServicePort))
			scopedPod := &corev1.Pod{}

			By("creating a two-container pod, only one of which is named in the annotations", func() {
				// Asserted on a bare Pod read back after admission, not on a Deployment's pods,
				// and deliberately without waiting for it to run. Both injectors mutate at CREATE
				// admission, so the spec is final the moment the API server accepts the pod;
				// readiness is irrelevant to what is being asserted. Going through a Deployment
				// instead would make this spec depend on the second container staying up, and the
				// e2e hello image is only ever run as its own entrypoint on its own port
				// elsewhere in this suite, so a second copy may well not stay up. That would fail
				// the spec for a reason unrelated to webhook scoping.
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      name + "-scoped",
						Namespace: stack.GetNamespace(),
						Labels:    labels,
						Annotations: map[string]string{
							"service.beta.kubernetes.io/aws-load-balancer-quic-enabled-containers":                quicContainerName,
							"service.beta.kubernetes.io/aws-load-balancer-quic-cid-encryption-enabled-containers": quicContainerName,
						},
					},
					Spec: corev1.PodSpec{
						ServiceAccountName: keyReaderServiceAccountName,
						Containers: []corev1.Container{
							{
								Name:  quicContainerName,
								Image: utils.GetDeploymentImage(tf.Options.TestImageRegistry, utils.HelloImage),
								Ports: []corev1.ContainerPort{
									{
										ContainerPort: appContainerPort,
									},
								},
							},
							{
								Name:  sidecarContainerName,
								Image: utils.GetDeploymentImage(tf.Options.TestImageRegistry, utils.HelloImage),
								// Declares the same port as the QUIC container on purpose. Without
								// a declared port, matchingTargets would exclude this container
								// anyway, so the scoping assertions below would still pass even if
								// annotation scoping regressed. Declaring the port makes
								// annotation membership the only thing distinguishing the two
								// containers, which is what this admission-only spec is testing.
								Ports: []corev1.ContainerPort{
									{
										ContainerPort: appContainerPort,
									},
								},
							},
						},
					},
				}
				Expect(tf.K8sClient.Create(ctx, pod)).To(Succeed())

				Expect(tf.K8sClient.Get(ctx, client.ObjectKeyFromObject(pod), scopedPod)).To(Succeed())
			})

			defer func() {
				// Deleted explicitly: this pod is not owned by the Deployment, so nothing else
				// reaps it before the namespace teardown.
				_ = tf.K8sClient.Delete(ctx, scopedPod)
			}()

			By("verifying the QUIC container received the mount, key-dir and server ID", func() {
				// Asserted first. Without it, the negative assertions below could pass simply
				// because injection failed wholesale.
				quicContainer := containerByName(scopedPod.Spec.Containers, quicContainerName)
				Expect(quicContainer).ToNot(BeNil())
				Expect(mountPathForVolume(quicContainer, expectedVolumeName)).To(Equal("/etc/aws-lbc/quic-cid"))
				Expect(envValue(quicContainer, "AWS_LBC_QUIC_CID_KEY_DIR")).To(Equal("/etc/aws-lbc/quic-cid"))
				Expect(envValue(quicContainer, "AWS_LBC_QUIC_SERVER_ID")).ToNot(BeEmpty())
			})

			By("verifying the unnamed sidecar received no mount, key-dir or server ID", func() {
				sidecar := containerByName(scopedPod.Spec.Containers, sidecarContainerName)
				Expect(sidecar).ToNot(BeNil())
				Expect(mountPathForVolume(sidecar, expectedVolumeName)).To(BeEmpty(),
					"the unnamed sidecar must not mount the key volume")
				Expect(envValue(sidecar, "AWS_LBC_QUIC_CID_KEY_DIR")).To(BeEmpty())
				// Both injectors are independently scoped, so the sidecar should also miss the
				// server ID the QUIC container gets.
				Expect(envValue(sidecar, "AWS_LBC_QUIC_SERVER_ID")).To(BeEmpty())
			})

			By("verifying the key volume is on the pod but mounted by only one container", func() {
				// The CSI volume is pod-scoped, so its presence is expected; scoping is enforced
				// through volumeMounts. This distinguishes "correctly scoped" from "never
				// injected at all".
				var found bool
				for _, volume := range scopedPod.Spec.Volumes {
					if volume.Name == expectedVolumeName {
						found = true
					}
				}
				Expect(found).To(BeTrue(), "pod should carry CSI volume %v", expectedVolumeName)

				mountCount := 0
				for i := range scopedPod.Spec.Containers {
					if mountPathForVolume(&scopedPod.Spec.Containers[i], expectedVolumeName) != "" {
						mountCount++
					}
				}
				Expect(mountCount).To(Equal(1))
			})
		})

		It("Should garbage collect the SecretProviderClass when the Service is deleted", func() {
			deployAndResolveLB(buildService(nil))

			spcName := expectedSPCName()
			namespace := stack.GetNamespace()

			By("confirming the SecretProviderClass exists before deletion", func() {
				awaitSecretProviderClass()
			})

			By("deleting the Service", func() {
				err := stack.DeleteService(ctx, tf)
				Expect(err).NotTo(HaveOccurred())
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
				// Deliberately asserted after the TargetGroupBinding is gone rather than
				// alongside it: the SPC is owner-GC'd, so it can only disappear once its owner
				// has, and Kubernetes garbage collection is asynchronous.
				Eventually(func() bool {
					_, err := getSecretProviderClass(spcName)
					return apierrs.IsNotFound(err)
				}, utils.PollTimeoutLong, utils.PollIntervalMedium).Should(BeTrue(),
					"SecretProviderClass %v/%v should be garbage collected with its owner", namespace, spcName)
			})
		})
	})

	Context("with CustomerManaged key delivery", func() {
		It("Should not create a SecretProviderClass", func() {
			// The annotation is parsed with ParseJSONAnnotation into a {mode} struct, so its
			// value must be a JSON object. A bare "CustomerManaged" is rejected at model build
			// with "invalid character 'C' looking for beginning of value", which surfaces only as
			// a FailedBuildModel event while the Service never gets a load balancer.
			deployAndResolveLB(buildService(map[string]string{
				"service.beta.kubernetes.io/aws-load-balancer-quic-cid-encryption-key-delivery": `{"mode":"CustomerManaged"}`,
			}))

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
				// With CustomerManaged delivery the ARN on status is the whole contract, so it
				// must be populated even though the controller delivers nothing.
				Eventually(func() bool {
					tgb := getTargetGroupBinding()
					return tgb.Status.QuicCidEncryption != nil && tgb.Status.QuicCidEncryption.SecretArn != ""
				}, utils.PollTimeoutLong, utils.PollIntervalMedium).Should(BeTrue())
			})
		})
	})
})

// containerByName returns the named container, or nil.
func containerByName(containers []corev1.Container, name string) *corev1.Container {
	for i := range containers {
		if containers[i].Name == name {
			return &containers[i]
		}
	}
	return nil
}

// envValue returns the value of the named environment variable, or the empty string when absent.
func envValue(container *corev1.Container, envName string) string {
	for _, env := range container.Env {
		if env.Name == envName {
			return env.Value
		}
	}
	return ""
}

// mountPathForVolume returns the path the named volume is mounted at in the container, or the
// empty string when the container does not mount it.
func mountPathForVolume(container *corev1.Container, volumeName string) string {
	for _, mount := range container.VolumeMounts {
		if mount.Name == volumeName {
			return mount.MountPath
		}
	}
	return ""
}
