package service

import (
	"context"
	"fmt"
	"strings"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	elbv2types "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/verifier"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/http"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/utils"
)

var _ = Describe("test k8s service using instance target reconciled by the aws load balancer controller", func() {
	var (
		ctx     context.Context
		stack   NLBInstanceTestStack
		dnsName string
		lbARN   string
	)
	BeforeEach(func() {
		ctx = context.Background()
		stack = NLBInstanceTestStack{}
	})
	AfterEach(func() {
		err := stack.Cleanup(ctx, tf)
		Expect(err).NotTo(HaveOccurred())
	})

	Context("with NLB instance target configuration", func() {
		annotation := make(map[string]string)
		BeforeEach(func() {
			if tf.Options.IPFamily == framework.IPv6 {
				annotation["service.beta.kubernetes.io/aws-load-balancer-ip-address-type"] = "dualstack"
			}
		})
		It("should provision internet-facing load balancer resources", func() {
			annotation["service.beta.kubernetes.io/aws-load-balancer-scheme"] = "internet-facing"
			By("deploying stack", func() {
				err := stack.Deploy(ctx, tf, annotation, nil, nil)
				Expect(err).NotTo(HaveOccurred())
			})

			By("checking service status for lb dns name", func() {
				dnsName = stack.GetLoadBalancerIngressHostName()
				Expect(dnsName).ToNot(BeEmpty())
			})

			By("querying AWS loadbalancer from the dns name", func() {
				var err error
				lbARN, err = tf.LBManager.FindLoadBalancerByDNSName(ctx, dnsName)
				Expect(err).NotTo(HaveOccurred())
				Expect(lbARN).ToNot(BeEmpty())
			})

			By("verifying AWS loadbalancer resources", func() {
				nodeList, err := stack.GetWorkerNodes(ctx, tf)
				Expect(err).ToNot(HaveOccurred())

				expectedTargetGroups := []verifier.ExpectedTargetGroup{
					{
						Protocol:   "TCP",
						Port:       stack.resourceStack.svc.Spec.Ports[0].NodePort,
						NumTargets: len(nodeList),
						TargetType: "instance",
						TargetGroupHC: &verifier.TargetGroupHC{
							Protocol:           "TCP",
							Port:               "traffic-port",
							Interval:           10,
							Timeout:            10,
							HealthyThreshold:   3,
							UnhealthyThreshold: 3,
						},
					},
				}

				err = verifier.VerifyAWSLoadBalancerResources(ctx, tf, lbARN, verifier.LoadBalancerExpectation{
					Type:         "network",
					Scheme:       "internet-facing",
					Listeners:    stack.resourceStack.getListenersPortMap(),
					TargetGroups: expectedTargetGroups,
				})
				Expect(err).NotTo(HaveOccurred())
			})
			By("waiting for target group targets to be healthy", func() {
				nodeList, err := stack.GetWorkerNodes(ctx, tf)
				Expect(err).ToNot(HaveOccurred())
				err = verifier.WaitUntilTargetsAreHealthy(ctx, tf, lbARN, len(nodeList))
				Expect(err).NotTo(HaveOccurred())
			})
			By("waiting until DNS name is available", func() {
				err := utils.WaitUntilDNSNameAvailable(ctx, dnsName)
				Expect(err).NotTo(HaveOccurred())
			})
			By("sending http request to the lb", func() {
				url := fmt.Sprintf("http://%v/any-path", dnsName)
				err := tf.HTTPVerifier.VerifyURL(url, http.ResponseCodeMatches(200))
				Expect(err).NotTo(HaveOccurred())
			})

			By("enabling cross zone load balancing", func() {
				err := stack.UpdateServiceAnnotations(ctx, tf, map[string]string{
					"service.beta.kubernetes.io/aws-load-balancer-cross-zone-load-balancing-enabled": "true",
				})
				Expect(err).NotTo(HaveOccurred())

				Eventually(func() bool {
					return verifier.VerifyLoadBalancerAttributes(ctx, tf, lbARN, map[string]string{
						"load_balancing.cross_zone.enabled": "true",
					}) == nil
				}, utils.PollTimeoutShort, utils.PollIntervalMedium).Should(BeTrue())
			})

			By("specifying load balancer tags", func() {
				err := stack.UpdateServiceAnnotations(ctx, tf, map[string]string{
					"service.beta.kubernetes.io/aws-load-balancer-additional-resource-tags": "instance-mode=true, key1=value1",
				})
				Expect(err).NotTo(HaveOccurred())
				Eventually(func() bool {
					return verifier.VerifyLoadBalancerResourceTags(ctx, tf, lbARN, map[string]string{
						"instance-mode":            "true",
						"key1":                     "value1",
						"elbv2.k8s.aws/cluster":    tf.Options.ClusterName,
						"service.k8s.aws/stack":    stack.resourceStack.GetStackName(),
						"service.k8s.aws/resource": "*",
					}, nil)
				}, utils.PollTimeoutShort, utils.PollIntervalMedium).Should(BeTrue())
			})
			By("modifying load balancer tags", func() {
				err := stack.UpdateServiceAnnotations(ctx, tf, map[string]string{
					"service.beta.kubernetes.io/aws-load-balancer-additional-resource-tags": "instance-mode=true",
				})
				Expect(err).NotTo(HaveOccurred())
				Eventually(func() bool {
					return verifier.VerifyLoadBalancerResourceTags(ctx, tf, lbARN, map[string]string{
						"instance-mode":            "true",
						"elbv2.k8s.aws/cluster":    tf.Options.ClusterName,
						"service.k8s.aws/stack":    stack.resourceStack.GetStackName(),
						"service.k8s.aws/resource": "*",
					}, map[string]string{
						"key1": "value1",
					})
				}, utils.PollTimeoutShort, utils.PollIntervalMedium).Should(BeTrue())

			})
			By("modifying external traffic policy", func() {
				err := stack.UpdateServiceTrafficPolicy(ctx, tf, corev1.ServiceExternalTrafficPolicyTypeLocal)
				Expect(err).NotTo(HaveOccurred())
				Eventually(func() bool {
					return verifier.GetTargetGroupHealthCheckProtocol(ctx, tf, lbARN) == "HTTP"
				}, utils.PollTimeoutShort, utils.PollIntervalMedium).Should(BeTrue())

				nodeList, err := stack.GetWorkerNodes(ctx, tf)
				Expect(err).ToNot(HaveOccurred())

				expectedTargetGroups := []verifier.ExpectedTargetGroup{
					{
						Protocol:   "TCP",
						Port:       stack.resourceStack.svc.Spec.Ports[0].NodePort,
						NumTargets: len(nodeList),
						TargetType: "instance",
						TargetGroupHC: &verifier.TargetGroupHC{
							Protocol:           "HTTP",
							Port:               stack.resourceStack.getHealthCheckNodePort(),
							Path:               "/healthz",
							Interval:           10,
							Timeout:            6,
							HealthyThreshold:   2,
							UnhealthyThreshold: 2,
						},
					},
				}

				err = verifier.VerifyAWSLoadBalancerResources(ctx, tf, lbARN, verifier.LoadBalancerExpectation{
					Type:         "network",
					Scheme:       "internet-facing",
					Listeners:    stack.resourceStack.getListenersPortMap(),
					TargetGroups: expectedTargetGroups,
				})
				Expect(err).NotTo(HaveOccurred())
			})
			By("modifying listener attributes", func() {
				err := stack.UpdateServiceAnnotations(ctx, tf, map[string]string{
					"service.beta.kubernetes.io/aws-load-balancer-listener-attributes.TCP-80": "tcp.idle_timeout.seconds=400",
				})
				Expect(err).NotTo(HaveOccurred())

				lsARN := verifier.GetLoadBalancerListenerARN(ctx, tf, lbARN, "80")

				Eventually(func() bool {
					return verifier.VerifyListenerAttributes(ctx, tf, lsARN, map[string]string{
						"tcp.idle_timeout.seconds": "400",
					}) == nil
				}, utils.PollTimeoutShort, utils.PollIntervalMedium).Should(BeTrue())
			})
		})
		It("should provision internal load-balancer resources", func() {
			By("deploying stack", func() {
				annotation["service.beta.kubernetes.io/aws-load-balancer-scheme"] = "internal"
				err := stack.Deploy(ctx, tf, annotation, nil, nil)
				Expect(err).NotTo(HaveOccurred())
			})
			By("checking service status for lb dns name", func() {
				dnsName = stack.GetLoadBalancerIngressHostName()
				Expect(dnsName).ToNot(BeEmpty())
			})

			By("querying AWS loadbalancer from the dns name", func() {
				var err error
				lbARN, err = tf.LBManager.FindLoadBalancerByDNSName(ctx, dnsName)
				Expect(err).NotTo(HaveOccurred())
				Expect(lbARN).ToNot(BeEmpty())
			})
			By("verifying AWS loadbalancer resources", func() {
				nodeList, err := stack.GetWorkerNodes(ctx, tf)
				Expect(err).ToNot(HaveOccurred())

				expectedTargetGroups := []verifier.ExpectedTargetGroup{
					{
						Protocol:   "TCP",
						Port:       stack.resourceStack.svc.Spec.Ports[0].NodePort,
						NumTargets: len(nodeList),
						TargetType: "instance",
						TargetGroupHC: &verifier.TargetGroupHC{
							Protocol:           "TCP",
							Port:               "traffic-port",
							Interval:           10,
							Timeout:            10,
							HealthyThreshold:   3,
							UnhealthyThreshold: 3,
						},
					},
				}

				err = verifier.VerifyAWSLoadBalancerResources(ctx, tf, lbARN, verifier.LoadBalancerExpectation{
					Type:         "network",
					Scheme:       "internal",
					Listeners:    stack.resourceStack.getListenersPortMap(),
					TargetGroups: expectedTargetGroups,
				})
				Expect(err).NotTo(HaveOccurred())
			})
			By("specifying target group attributes annotation", func() {
				err := stack.UpdateServiceAnnotations(ctx, tf, map[string]string{
					"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes": "preserve_client_ip.enabled=false, proxy_protocol_v2.enabled=true, deregistration_delay.timeout_seconds=120",
				})
				Expect(err).NotTo(HaveOccurred())

				Eventually(func() bool {
					return verifier.VerifyTargetGroupAttributes(ctx, tf, lbARN, map[string]string{
						"preserve_client_ip.enabled":           "false",
						"proxy_protocol_v2.enabled":            "true",
						"deregistration_delay.timeout_seconds": "120",
					})
				}, utils.PollTimeoutShort, utils.PollIntervalMedium).Should(BeTrue())
			})
			By("waiting for load balancer to be available", func() {
				err := tf.LBManager.WaitUntilLoadBalancerAvailable(ctx, lbARN)
				Expect(err).NotTo(HaveOccurred())
			})
		})
		It("should create TLS listeners", func() {
			if len(tf.Options.CertificateARNs) == 0 {
				Skip("Skipping tests, certificates not specified")
			}
			By("deploying stack", func() {
				annotation["service.beta.kubernetes.io/aws-load-balancer-ssl-cert"] = tf.Options.CertificateARNs
				annotation["service.beta.kubernetes.io/aws-load-balancer-scheme"] = "internet-facing"
				err := stack.Deploy(ctx, tf, annotation, nil, nil)
				Expect(err).NotTo(HaveOccurred())
			})
			By("checking service status for lb dns name", func() {
				dnsName = stack.GetLoadBalancerIngressHostName()
				Expect(dnsName).ToNot(BeEmpty())
			})

			By("querying AWS loadbalancer from the dns name", func() {
				var err error
				lbARN, err = tf.LBManager.FindLoadBalancerByDNSName(ctx, dnsName)
				Expect(err).NotTo(HaveOccurred())
				Expect(lbARN).ToNot(BeEmpty())
			})
			By("verifying AWS loadbalancer resources", func() {

				expectedTargetGroups := []verifier.ExpectedTargetGroup{
					{
						Protocol:   "TCP",
						Port:       stack.resourceStack.svc.Spec.Ports[0].NodePort,
						NumTargets: 0,
						TargetType: "instance",
						TargetGroupHC: &verifier.TargetGroupHC{
							Protocol:           "TCP",
							Port:               "traffic-port",
							Interval:           10,
							Timeout:            10,
							HealthyThreshold:   3,
							UnhealthyThreshold: 3,
						},
					},
				}

				err := verifier.VerifyAWSLoadBalancerResources(ctx, tf, lbARN, verifier.LoadBalancerExpectation{
					Type:   "network",
					Scheme: "internet-facing",
					Listeners: map[string]string{
						"80": "TLS",
					},
					TargetGroups: expectedTargetGroups,
				})
				Expect(err).NotTo(HaveOccurred())
			})
			By("verifying listener certificates", func() {
				expectedARNs := strings.Split(tf.Options.CertificateARNs, ",")
				Eventually(func() bool {
					return verifier.VerifyLoadBalancerListenerCertificates(ctx, tf, lbARN, expectedARNs) == nil
				}, utils.PollTimeoutShort, utils.PollIntervalMedium).Should(BeTrue())
			})
			By("removing first certificate from annotation and updating the service", func() {
				certs := strings.Split(tf.Options.CertificateARNs, ",")[1:]
				if len(certs) == 0 {
					return
				}
				err := stack.UpdateServiceAnnotations(ctx, tf, map[string]string{
					"service.beta.kubernetes.io/aws-load-balancer-ssl-cert": strings.Join(certs, ","),
				})
				Expect(err).NotTo(HaveOccurred())
				Eventually(func() bool {
					return verifier.VerifyLoadBalancerListenerCertificates(ctx, tf, lbARN, certs) == nil
				}, utils.PollTimeoutShort, utils.PollIntervalMedium).Should(BeTrue())
			})
			By("waiting for load balancer to be available", func() {
				err := tf.LBManager.WaitUntilLoadBalancerAvailable(ctx, lbARN)
				Expect(err).NotTo(HaveOccurred())
			})
		})
		It("should enable proxy protocol v2", func() {
			By("deploying stack", func() {
				annotation["service.beta.kubernetes.io/aws-load-balancer-proxy-protocol"] = "*"
				err := stack.Deploy(ctx, tf, annotation, nil, nil)
				Expect(err).ToNot(HaveOccurred())
				dnsName = stack.GetLoadBalancerIngressHostName()
				Expect(dnsName).ToNot(BeEmpty())
				lbARN, err = tf.LBManager.FindLoadBalancerByDNSName(ctx, dnsName)
				Expect(err).NotTo(HaveOccurred())
				Expect(lbARN).ToNot(BeEmpty())
			})
			By("verifying target group attributes", func() {
				verified := verifier.VerifyTargetGroupAttributes(ctx, tf, lbARN, map[string]string{
					"proxy_protocol_v2.enabled": "true",
				})
				Expect(verified).To(BeTrue())
			})
			By("verifying precedence with target group attributes configuration", func() {
				err := stack.UpdateServiceAnnotations(ctx, tf, map[string]string{
					"service.beta.kubernetes.io/aws-load-balancer-target-group-attributes": "proxy_protocol_v2.enabled=false, deregistration_delay.timeout_seconds=120",
				})
				Expect(err).NotTo(HaveOccurred())
				Eventually(func() bool {
					return verifier.VerifyTargetGroupAttributes(ctx, tf, lbARN, map[string]string{
						"proxy_protocol_v2.enabled":            "true",
						"deregistration_delay.timeout_seconds": "120",
					})
				}, utils.PollTimeoutShort, utils.PollIntervalMedium).Should(BeTrue())
			})
			By("waiting for load balancer to be available", func() {
				err := tf.LBManager.WaitUntilLoadBalancerAvailable(ctx, lbARN)
				Expect(err).NotTo(HaveOccurred())
			})
		})
	})

	Context("with NLB instance target configuration with target node labels", func() {
		annotation := make(map[string]string)
		BeforeEach(func() {
			if tf.Options.IPFamily == framework.IPv6 {
				annotation["service.beta.kubernetes.io/aws-load-balancer-ip-address-type"] = "dualstack"
			}
		})
		It("should add only the labelled nodes to the target group", func() {
			By("deploying stack", func() {
				annotation["service.beta.kubernetes.io/aws-load-balancer-target-node-labels"] = "service.node.label/key1=value1"
				err := stack.Deploy(ctx, tf, annotation, nil, nil)
				Expect(err).ToNot(HaveOccurred())
				dnsName = stack.GetLoadBalancerIngressHostName()
				Expect(dnsName).ToNot(BeEmpty())
				lbARN, err = tf.LBManager.FindLoadBalancerByDNSName(ctx, dnsName)
				Expect(err).NotTo(HaveOccurred())
				Expect(lbARN).ToNot(BeEmpty())
			})
			By("applying label to 1 worker node", func() {
				nodes, err := stack.GetWorkerNodes(ctx, tf)
				Expect(err).ToNot(HaveOccurred())
				Expect(len(nodes)).To(BeNumerically(">", 0))
				err = stack.ApplyNodeLabels(ctx, tf, &nodes[0], map[string]string{"service.node.label/key1": "value1"})
				Expect(err).ToNot(HaveOccurred())

				targetGroups, err := tf.TGManager.GetTargetGroupsForLoadBalancer(ctx, lbARN)
				Expect(err).ToNot(HaveOccurred())
				Expect(len(targetGroups)).To(Equal(1))
				tgARN := awssdk.ToString(targetGroups[0].TargetGroupArn)

				err = verifier.VerifyTargetGroupNumRegistered(ctx, tf, tgARN, 1)
				Expect(err).ToNot(HaveOccurred())
			})
			By("removing target-node-labels annotation from the service", func() {
				err := stack.DeleteServiceAnnotations(ctx, tf, []string{"service.beta.kubernetes.io/aws-load-balancer-target-node-labels"})
				Expect(err).ToNot(HaveOccurred())

				targetGroups, err := tf.TGManager.GetTargetGroupsForLoadBalancer(ctx, lbARN)
				Expect(err).ToNot(HaveOccurred())
				Expect(len(targetGroups)).To(Equal(1))
				tgARN := awssdk.ToString(targetGroups[0].TargetGroupArn)

				nodes, err := stack.GetWorkerNodes(ctx, tf)
				Expect(err).ToNot(HaveOccurred())

				err = verifier.VerifyTargetGroupNumRegistered(ctx, tf, tgARN, len(nodes))
				Expect(err).ToNot(HaveOccurred())
			})
			By("waiting for load balancer to be available", func() {
				err := tf.LBManager.WaitUntilLoadBalancerAvailable(ctx, lbARN)
				Expect(err).NotTo(HaveOccurred())
			})
		})
	})

	Context("NLB instance target configuration with weighted target groups", func() {
		labels := map[string]string{
			"app.kubernetes.io/name":     "multi-port",
			"app.kubernetes.io/instance": defaultName,
		}
		annotation := make(map[string]string)
		var (
			lbTypeSvcs    []*corev1.Service
			nonLbTypeSvcs []*corev1.Service
			dnsName1      string
			dnsName2      string
			lbARN1        string
			lbARN2        string
		)
		baseSvcWeight := 1
		svc1Weight := 2
		svc2Weight := 3

		// Service 1 to forward to
		svc1Name := fmt.Sprintf("target-svc1-%v", utils.RandomDNS1123Label(5))
		targetSvc1 := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name: svc1Name,
			},
			Spec: corev1.ServiceSpec{
				Selector: labels,
				Type:     corev1.ServiceTypeNodePort,
				Ports: []corev1.ServicePort{
					{
						Port:     81,
						Protocol: corev1.ProtocolTCP,
					},
				},
			},
		}

		// Service 2 to forward to
		svc2Name := fmt.Sprintf("target-svc2-%v", utils.RandomDNS1123Label(5))
		targetSvc2 := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name: svc2Name,
			},
			Spec: corev1.ServiceSpec{
				Selector: labels,
				Type:     corev1.ServiceTypeNodePort,
				Ports: []corev1.ServicePort{
					{
						Port:     82,
						Protocol: corev1.ProtocolTCP,
					},
				},
			},
		}

		forwardActionValue := fmt.Sprintf(
			`{
							"type": "forward",
							"forwardConfig": {
								"baseServiceWeight": %d,
								"targetGroups": [
									{
										"serviceName": "%v",
										"servicePort": 81,
										"weight": %d
									},
									{
										"serviceName": "%v",
										"servicePort": 82,
										"weight": %d
									}
								],
								"targetGroupStickinessConfig": {
									"enabled": true
								}
							}
						}`, baseSvcWeight, svc1Name, svc1Weight, svc2Name, svc2Weight)
		annotation = map[string]string{
			"service.beta.kubernetes.io/aws-load-balancer-type":            "external",
			"service.beta.kubernetes.io/aws-load-balancer-nlb-target-type": "instance",
			"service.beta.kubernetes.io/aws-load-balancer-scheme":          "internet-facing",
			"service.beta.kubernetes.io/actions.TCP-80":                    forwardActionValue,
		}

		anotherSvcName := fmt.Sprintf("another-svc-%v", utils.RandomDNS1123Label(5))
		anotherSvc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name: anotherSvcName,
			},
			Spec: corev1.ServiceSpec{
				Type:     corev1.ServiceTypeLoadBalancer,
				Selector: labels,
				Ports: []corev1.ServicePort{
					{
						Port:       80,
						TargetPort: intstr.FromInt(80),
						Protocol:   corev1.ProtocolTCP,
					},
				},
			},
		}
		nonLbTypeSvcs = append(nonLbTypeSvcs, targetSvc1, targetSvc2)
		lbTypeSvcs = append(lbTypeSvcs, anotherSvc)
		BeforeEach(func() {
			if strings.HasPrefix(tf.Options.AWSRegion, "cn-") || strings.Contains(tf.Options.AWSRegion, "-iso-") || tf.Options.AWSRegion == "eusc-de-east-1" {
				Skip("Skipping test, weighted target groups not supported in this region")
			}

			if tf.Options.IPFamily == framework.IPv6 {
				annotation["service.beta.kubernetes.io/aws-load-balancer-ip-address-type"] = "dualstack"
			}

			anotherSvc.Annotations = annotation

		})
		It("Should create and verify service", func() {
			By("deploying stack", func() {
				err := stack.Deploy(ctx, tf, annotation, nil, nonLbTypeSvcs)
				Expect(err).ToNot(HaveOccurred())
				dnsName = stack.GetLoadBalancerIngressHostName()
				Expect(dnsName).ToNot(BeEmpty())
				lbARN, err = tf.LBManager.FindLoadBalancerByDNSName(ctx, dnsName)
				Expect(err).NotTo(HaveOccurred())
				Expect(lbARN).ToNot(BeEmpty())
			})
			By("verifying service with AWS", func() {
				nodeList, err := stack.GetWorkerNodes(ctx, tf)
				Expect(err).ToNot(HaveOccurred())

				targetSvc1Port, err := stack.GetServiceNodePort(ctx, tf, targetSvc1)
				Expect(err).ToNot(HaveOccurred())
				targetSvc2Port, err := stack.GetServiceNodePort(ctx, tf, targetSvc2)
				Expect(err).ToNot(HaveOccurred())

				expectedTargetGroups := []verifier.ExpectedTargetGroup{
					{
						// Base service target group
						Protocol:   "TCP",
						Port:       stack.resourceStack.svc.Spec.Ports[0].NodePort,
						NumTargets: len(nodeList),
						TargetType: "instance",
						TargetGroupHC: &verifier.TargetGroupHC{
							Protocol:           "TCP",
							Port:               "traffic-port",
							Interval:           10,
							Timeout:            10,
							HealthyThreshold:   3,
							UnhealthyThreshold: 3,
						},
					},
					{
						// Target service 1
						Protocol:   "TCP",
						Port:       targetSvc1Port,
						NumTargets: len(nodeList),
						TargetType: "instance",
						TargetGroupHC: &verifier.TargetGroupHC{
							Protocol:           "TCP",
							Port:               "traffic-port",
							Interval:           10,
							Timeout:            10,
							HealthyThreshold:   3,
							UnhealthyThreshold: 3,
						},
					},
					{
						// Target service 2
						Protocol:   "TCP",
						Port:       targetSvc2Port,
						NumTargets: len(nodeList),
						TargetType: "instance",
						TargetGroupHC: &verifier.TargetGroupHC{
							Protocol:           "TCP",
							Port:               "traffic-port",
							Interval:           10,
							Timeout:            10,
							HealthyThreshold:   3,
							UnhealthyThreshold: 3,
						},
					},
				}

				err = verifier.VerifyAWSLoadBalancerResources(ctx, tf, lbARN, verifier.LoadBalancerExpectation{
					Type:   "network",
					Scheme: "internet-facing",
					Listeners: map[string]string{
						"80": "TCP",
					},
					TargetGroups: expectedTargetGroups,
				})
				Expect(err).ToNot(HaveOccurred())
			})
		})

		It("Should support multiple NLB services sharing the same backend services", func() {
			By("deploying external NLB stack", func() {
				err := stack.Deploy(ctx, tf, annotation, lbTypeSvcs, nonLbTypeSvcs)
				Expect(err).ToNot(HaveOccurred())
				dnsName1 = stack.GetLoadBalancerIngressHostName()
				Expect(dnsName1).ToNot(BeEmpty())
				observedAnotherService, err := stack.resourceStack.waitUntilServiceReady(ctx, tf, anotherSvc)
				Expect(err).NotTo(HaveOccurred())
				dnsName2 = stack.resourceStack.GetLoadBalancerIngressHostnameForService(observedAnotherService)
				Expect(dnsName2).ToNot(BeEmpty())
				lbARN1, err = tf.LBManager.FindLoadBalancerByDNSName(ctx, dnsName1)
				Expect(err).NotTo(HaveOccurred())
				Expect(lbARN1).ToNot(BeEmpty())
				lbARN2, err = tf.LBManager.FindLoadBalancerByDNSName(ctx, dnsName2)
				Expect(err).NotTo(HaveOccurred())
				Expect(lbARN2).ToNot(BeEmpty())
				// Get target groups for first load balancer
				targetGroups1, err := tf.TGManager.GetTargetGroupsForLoadBalancer(ctx, lbARN1)
				Expect(err).ToNot(HaveOccurred())
				Expect(len(targetGroups1)).To(Equal(3)) // Base service + 2 backend services

				// Get target groups for second load balancer
				targetGroups2, err := tf.TGManager.GetTargetGroupsForLoadBalancer(ctx, lbARN2)
				Expect(err).ToNot(HaveOccurred())
				Expect(len(targetGroups2)).To(Equal(3)) // Base service + 2 backend services

				// Extract the ARNs for comparison
				tgARNs1 := make([]string, len(targetGroups1))
				for i, tg := range targetGroups1 {
					tgARNs1[i] = awssdk.ToString(tg.TargetGroupArn)
				}

				tgARNs2 := make([]string, len(targetGroups2))
				for i, tg := range targetGroups2 {
					tgARNs2[i] = awssdk.ToString(tg.TargetGroupArn)
				}

				// Verify the two load balancers have different target groups
				// (each has its own set of target groups, even though they reference the same backends)
				for _, arn1 := range tgARNs1 {
					for _, arn2 := range tgARNs2 {
						Expect(arn1).ToNot(Equal(arn2))
					}
				}
			})
		})
	})

	Context("with NLB mutual authentication", func() {
		var annotations map[string]string

		BeforeEach(func() {
			if strings.Contains(tf.Options.AWSRegion, "-iso-") || tf.Options.AWSRegion == "eusc-de-east-1" {
				Skip("Skipping test, NLB mutual authentication not supported in this region")
			}
			if tf.Options.CertificateARNs == "" || tf.Options.TrustStoreArnOrName == "" {
				Skip("Skipping test, certArns and trustStoreARN not set")
			}

			annotations = map[string]string{
				"service.beta.kubernetes.io/aws-load-balancer-ssl-cert": tf.Options.CertificateARNs,
			}
			if tf.Options.IPFamily == framework.IPv6 {
				annotations["service.beta.kubernetes.io/aws-load-balancer-ip-address-type"] = "dualstack"
			}
		})

		It("should provision TLS listener with mutual authentication verify mode", func() {
			By("deploying stack", func() {
				annotations["service.beta.kubernetes.io/aws-load-balancer-mutual-authentication"] = fmt.Sprintf("[{\"port\": 80, \"mode\": \"verify\", \"trustStore\": \"%s\"}]", tf.Options.TrustStoreArnOrName)
				err := stack.Deploy(ctx, tf, annotations, nil, nil)
				Expect(err).NotTo(HaveOccurred())
			})

			By("checking service status for lb dns name", func() {
				dnsName = stack.GetLoadBalancerIngressHostName()
				Expect(dnsName).ToNot(BeEmpty())
			})

			By("querying AWS load balancer from the dns name", func() {
				var err error
				lbARN, err = tf.LBManager.FindLoadBalancerByDNSName(ctx, dnsName)
				Expect(err).NotTo(HaveOccurred())
				Expect(lbARN).ToNot(BeEmpty())
			})

			By("verifying service with AWS", func() {
				err := verifier.VerifyAWSLoadBalancerResources(ctx, tf, lbARN, verifier.LoadBalancerExpectation{
					Type:      "network",
					Scheme:    "internet-facing",
					Listeners: map[string]string{"80": "TLS"},
					TargetGroups: []verifier.ExpectedTargetGroup{
						{
							Protocol:   "TCP",
							Port:       stack.resourceStack.svc.Spec.Ports[0].NodePort,
							NumTargets: 0,
							TargetType: "instance",
							TargetGroupHC: &verifier.TargetGroupHC{
								Protocol:           "TCP",
								Port:               "traffic-port",
								Interval:           10,
								Timeout:            10,
								HealthyThreshold:   3,
								UnhealthyThreshold: 3,
							},
						},
					},
				})
				Expect(err).NotTo(HaveOccurred())

				expectedMutualAuthConfig := &verifier.MutualAuthenticationExpectation{
					Mode:                             "verify",
					TrustStoreArnOrName:              tf.Options.TrustStoreArnOrName,
					IgnoreClientCertificateExpiry:    false,
					AdvertiseTrustStoreCaNames:       "off",
					ClientCertificateIdentityFilters: []elbv2types.ClientCertificateIdentityFilter{}, // API returns empty list by default
				}
				err = verifier.VerifyLoadBalancerListener(ctx, tf, lbARN, 80, &verifier.ListenerExpectation{
					ProtocolPort:          "TLS:80",
					DefaultCertificateARN: strings.Split(tf.Options.CertificateARNs, ",")[0],
					MutualAuthentication:  expectedMutualAuthConfig,
				})
				Expect(err).NotTo(HaveOccurred())
			})
		})

		It("should provision TLS listener with mutual authentication verify mode and client certificate identity filters", func() {
			By("deploying stack", func() {
				annotations["service.beta.kubernetes.io/aws-load-balancer-mutual-authentication"] = fmt.Sprintf("[{\"port\": 80, \"mode\": \"verify\", \"trustStore\": \"%s\", \"advertiseTrustStoreCaNames\": \"on\",\"ignoreClientCertificateExpiry\" : true, \"clientCertificateIdentityFilters\": [{\"field\": \"subject-cn\", \"action\": \"accept\", \"matchType\": \"exact\", \"value\": \"www.example.com\"}]}]", tf.Options.TrustStoreArnOrName)
				err := stack.Deploy(ctx, tf, annotations, nil, nil)
				Expect(err).NotTo(HaveOccurred())
			})

			By("checking service status for lb dns name", func() {
				dnsName = stack.GetLoadBalancerIngressHostName()
				Expect(dnsName).ToNot(BeEmpty())
			})

			By("querying AWS load balancer from the dns name", func() {
				var err error
				lbARN, err = tf.LBManager.FindLoadBalancerByDNSName(ctx, dnsName)
				Expect(err).NotTo(HaveOccurred())
				Expect(lbARN).ToNot(BeEmpty())
			})

			By("verifying service with AWS", func() {
				err := verifier.VerifyAWSLoadBalancerResources(ctx, tf, lbARN, verifier.LoadBalancerExpectation{
					Type:      "network",
					Scheme:    "internet-facing",
					Listeners: map[string]string{"80": "TLS"},
					TargetGroups: []verifier.ExpectedTargetGroup{
						{
							Protocol:   "TCP",
							Port:       stack.resourceStack.svc.Spec.Ports[0].NodePort,
							NumTargets: 0,
							TargetType: "instance",
							TargetGroupHC: &verifier.TargetGroupHC{
								Protocol:           "TCP",
								Port:               "traffic-port",
								Interval:           10,
								Timeout:            10,
								HealthyThreshold:   3,
								UnhealthyThreshold: 3,
							},
						},
					},
				})
				Expect(err).NotTo(HaveOccurred())

				expectedMutualAuthConfig := &verifier.MutualAuthenticationExpectation{
					Mode:                          "verify",
					TrustStoreArnOrName:           tf.Options.TrustStoreArnOrName,
					IgnoreClientCertificateExpiry: true,
					AdvertiseTrustStoreCaNames:    "on",
					ClientCertificateIdentityFilters: []elbv2types.ClientCertificateIdentityFilter{
						{
							Action:    elbv2types.ClientCertificateIdentityFilterActionAccept,
							Field:     elbv2types.ClientCertificateIdentityFilterFieldSubjectCn,
							MatchType: elbv2types.ClientCertificateIdentityFilterMatchTypeExact,
							Value:     awssdk.String("www.example.com"),
						},
					},
				}
				err = verifier.VerifyLoadBalancerListener(ctx, tf, lbARN, 80, &verifier.ListenerExpectation{
					ProtocolPort:          "TLS:80",
					DefaultCertificateARN: strings.Split(tf.Options.CertificateARNs, ",")[0],
					MutualAuthentication:  expectedMutualAuthConfig,
				})
				Expect(err).NotTo(HaveOccurred())
			})
		})
	})
})
