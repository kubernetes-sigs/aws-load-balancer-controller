package nlb_tests

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	elbv2types "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/e2e/gateway/test_resources"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	elbv2gw "sigs.k8s.io/aws-load-balancer-controller/v3/apis/gateway/v1"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/http"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/utils"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/verifier"
)

var _ = Describe("test nlb gateway using ip targets reconciled by the aws load balancer controller", func() {
	var (
		ctx            context.Context
		cancel         context.CancelFunc
		stack          NLBTestStack
		auxiliaryStack *test_resources.AuxiliaryResourceStack
		dnsName        string
		lbARN          string
	)
	BeforeEach(func() {
		ctx, cancel = test_resources.NewSpecContext()
		if !tf.Options.EnableGatewayTests {
			Skip("Skipping gateway tests")
		}
		stack = NLBTestStack{}
		auxiliaryStack = nil
	})
	AfterEach(func() {
		cancel()
		cleanupCtx, cleanupCancel := test_resources.NewCleanupContext()
		defer cleanupCancel()
		stack.Cleanup(cleanupCtx, tf)
		if auxiliaryStack != nil {
			auxCtx, auxCancel := test_resources.NewCleanupContext()
			defer auxCancel()
			auxiliaryStack.Cleanup(auxCtx, tf)
		}
	})
	for _, readinessGateEnabled := range []bool{true} {
		Context(fmt.Sprintf("with NLB ip target configuration, using readiness gates %+v", readinessGateEnabled), func() {
			It("should provision internet-facing load balancer resources", func() {
				interf := elbv2gw.LoadBalancerSchemeInternetFacing
				lbcSpec := elbv2gw.LoadBalancerConfigurationSpec{
					Scheme: &interf,
				}

				var hasTLS bool
				if len(tf.Options.CertificateARNs) > 0 {
					cert := strings.Split(tf.Options.CertificateARNs, ",")[0]

					lbcSpec.ListenerConfigurations = &[]elbv2gw.ListenerConfiguration{
						{
							DefaultCertificate: &cert,
							ProtocolPort:       "TLS:443",
						},
					}
					hasTLS = true
				}

				ipTargetType := elbv2gw.TargetTypeIP
				tgSpec := elbv2gw.TargetGroupConfigurationSpec{
					DefaultConfiguration: elbv2gw.TargetGroupProps{
						TargetType: &ipTargetType,
					},
				}

				auxiliaryStack = test_resources.NewAuxiliaryResourceStack(ctx, tf, tgSpec, readinessGateEnabled)

				By("deploying stack", func() {

					err := stack.Deploy(ctx, tf, auxiliaryStack, lbcSpec, tgSpec, hasTLS, gwv1.TLSModeTerminate, readinessGateEnabled)
					Expect(err).NotTo(HaveOccurred())

					err = auxiliaryStack.Deploy(ctx, tf)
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

				targetNumber := int(*stack.Resources.CommonStack.Dps[0].Spec.Replicas)

				// TODO -- This might be hacky. Currently, the TCP svc always is 0, while UDP is 1.
				expectedTargetGroups := []verifier.ExpectedTargetGroup{
					{ // This TG is used by Listeners: TLS:443 (if enabled) and TCP:80 (always enabled)
						Protocol:   "TCP",
						Port:       80,
						NumTargets: targetNumber,
						TargetType: "ip",
						TargetGroupHC: &verifier.TargetGroupHC{
							Protocol:           "TCP",
							Port:               "traffic-port",
							Interval:           15,
							Timeout:            5,
							HealthyThreshold:   3,
							UnhealthyThreshold: 3,
						},
					},
					{
						Protocol:   "UDP",
						Port:       8080,
						NumTargets: targetNumber,
						TargetType: "ip",
						TargetGroupHC: &verifier.TargetGroupHC{
							Protocol:           "TCP",
							Port:               "traffic-port",
							Interval:           15,
							Timeout:            5,
							HealthyThreshold:   3,
							UnhealthyThreshold: 3,
						},
					},
				}

				listenerPortMap := stack.Resources.GetListenersPortMap()
				// This listener _should_ not get materialized yet,
				// as the reference grant was not created.
				delete(listenerPortMap, strconv.Itoa(test_resources.CrossNamespacePort))

				By("verifying AWS loadbalancer resources", func() {
					err := verifier.VerifyAWSLoadBalancerResources(ctx, tf, lbARN, verifier.LoadBalancerExpectation{
						Type:         "network",
						Scheme:       "internet-facing",
						Listeners:    listenerPortMap,
						TargetGroups: expectedTargetGroups,
					})
					Expect(err).NotTo(HaveOccurred())
				})
				By("waiting for target group targets to be healthy", func() {
					err := verifier.WaitUntilTargetsAreHealthy(ctx, tf, lbARN, targetNumber)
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
				By("sending https request to the lb", func() {
					if hasTLS {
						url := fmt.Sprintf("https://%v/any-path", dnsName)
						Eventually(func() bool {
							return tf.HTTPVerifier.VerifyURL(url, http.ResponseCodeMatches(200)) == nil
						}, utils.PollTimeoutMedium, utils.PollIntervalMedium).Should(BeTrue())
					}
				})
				By("sending udp request to the lb", func() {
					endpoint := fmt.Sprintf("%v:8080", dnsName)
					err := verifyUDPUnlessSkipped(tf, endpoint)
					Expect(err).NotTo(HaveOccurred())
				})
				By("confirming the route status", func() {
					validateL4RouteStatusNotPermitted(tf, stack, hasTLS)
				})
				By("deploying ref grant", func() {
					err := auxiliaryStack.CreateReferenceGrants(ctx, tf, stack.Resources.CommonStack.Ns)
					Expect(err).NotTo(HaveOccurred())
					// Give some time to have the listener get materialized.
					time.Sleep(2 * time.Minute)
				})
				By("ensuring cross namespace is materialized", func() {
					// TODO -- This might be hacky. Currently, the TCP svc always is 0, while UDP is 1.
					expectedTargetGroups := []verifier.ExpectedTargetGroup{
						{ // This TG is used by Listeners: TLS:443 (if enabled) and TCP:80 (always enabled)
							Protocol:   "TCP",
							Port:       80,
							NumTargets: targetNumber,
							TargetType: "ip",
							TargetGroupHC: &verifier.TargetGroupHC{
								Protocol:           "TCP",
								Port:               "traffic-port",
								Interval:           15,
								Timeout:            5,
								HealthyThreshold:   3,
								UnhealthyThreshold: 3,
							},
						},
						{ // This TG is used by Listeners: TCP:5000 (cross-ns route)
							Protocol:   "TCP",
							Port:       80,
							NumTargets: targetNumber,
							TargetType: "ip",
							TargetGroupHC: &verifier.TargetGroupHC{
								Protocol:           "TCP",
								Port:               "traffic-port",
								Interval:           15,
								Timeout:            5,
								HealthyThreshold:   3,
								UnhealthyThreshold: 3,
							},
						},
						{
							Protocol:   "UDP",
							Port:       8080,
							NumTargets: targetNumber,
							TargetType: "ip",
							TargetGroupHC: &verifier.TargetGroupHC{
								Protocol:           "TCP",
								Port:               "traffic-port",
								Interval:           15,
								Timeout:            5,
								HealthyThreshold:   3,
								UnhealthyThreshold: 3,
							},
						},
					}

					err := verifier.VerifyAWSLoadBalancerResources(ctx, tf, lbARN, verifier.LoadBalancerExpectation{
						Type:         "network",
						Scheme:       "internet-facing",
						Listeners:    stack.Resources.GetListenersPortMap(),
						TargetGroups: expectedTargetGroups,
					})
					Expect(err).NotTo(HaveOccurred())
				})
				By("confirming the route status", func() {
					validateL4RouteStatusPermitted(tf, stack, hasTLS)
				})
				By("removing ref grant", func() {
					err := auxiliaryStack.DeleteReferenceGrants(ctx, tf)
					Expect(err).NotTo(HaveOccurred())
					// Give some time to have the reference grant to be deleted
					time.Sleep(2 * time.Minute)
				})
				By("ensuring cross namespace listener is removed", func() {
					// TODO -- This might be hacky. Currently, the TCP svc always is 0, while UDP is 1.
					expectedTargetGroups := []verifier.ExpectedTargetGroup{
						{ // This TG is used by Listeners: TLS:443 (if enabled) and TCP:80 (always enabled)
							Protocol:   "TCP",
							Port:       80,
							NumTargets: targetNumber,
							TargetType: "ip",
							TargetGroupHC: &verifier.TargetGroupHC{
								Protocol:           "TCP",
								Port:               "traffic-port",
								Interval:           15,
								Timeout:            5,
								HealthyThreshold:   3,
								UnhealthyThreshold: 3,
							},
						},
						{
							Protocol:   "UDP",
							Port:       8080,
							NumTargets: targetNumber,
							TargetType: "ip",
							TargetGroupHC: &verifier.TargetGroupHC{
								Protocol:           "TCP",
								Port:               "traffic-port",
								Interval:           15,
								Timeout:            5,
								HealthyThreshold:   3,
								UnhealthyThreshold: 3,
							},
						},
					}

					listenerPortMap := stack.Resources.GetListenersPortMap()
					// This listener _should_ not get materialized yet,
					// as the reference grant was not created.
					delete(listenerPortMap, strconv.Itoa(test_resources.CrossNamespacePort))

					err := verifier.VerifyAWSLoadBalancerResources(ctx, tf, lbARN, verifier.LoadBalancerExpectation{
						Type:         "network",
						Scheme:       "internet-facing",
						Listeners:    listenerPortMap,
						TargetGroups: expectedTargetGroups,
					})
					Expect(err).NotTo(HaveOccurred())
				})
				By("confirming the route status", func() {
					validateL4RouteStatusNotPermitted(tf, stack, hasTLS)
				})
			})
		})

		Context(fmt.Sprintf("with NLB ip target configuration, using no SG, using readiness gates %+v", readinessGateEnabled), func() {
			It("should provision internet-facing load balancer resources", func() {
				interf := elbv2gw.LoadBalancerSchemeInternetFacing
				lbcSpec := elbv2gw.LoadBalancerConfigurationSpec{
					Scheme: &interf,
				}

				var hasTLS bool
				if len(tf.Options.CertificateARNs) > 0 {
					cert := strings.Split(tf.Options.CertificateARNs, ",")[0]

					lbcSpec.ListenerConfigurations = &[]elbv2gw.ListenerConfiguration{
						{
							DefaultCertificate: &cert,
							ProtocolPort:       "TLS:443",
						},
					}
					hasTLS = true
				}

				ipTargetType := elbv2gw.TargetTypeIP
				tgSpec := elbv2gw.TargetGroupConfigurationSpec{
					DefaultConfiguration: elbv2gw.TargetGroupProps{
						TargetType: &ipTargetType,
					},
				}

				auxiliaryStack = test_resources.NewAuxiliaryResourceStack(ctx, tf, tgSpec, readinessGateEnabled)

				By("deploying stack", func() {

					err := stack.Deploy(ctx, tf, auxiliaryStack, lbcSpec, tgSpec, hasTLS, gwv1.TLSModeTerminate, readinessGateEnabled)
					Expect(err).NotTo(HaveOccurred())

					err = auxiliaryStack.Deploy(ctx, tf)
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

				targetNumber := int(*stack.Resources.CommonStack.Dps[0].Spec.Replicas)

				// TODO -- This might be hacky. Currently, the TCP svc always is 0, while UDP is 1.
				expectedTargetGroups := []verifier.ExpectedTargetGroup{
					{ // This TG is used by Listeners: TLS:443 (if enabled) and TCP:80 (always enabled)
						Protocol:   "TCP",
						Port:       80,
						NumTargets: targetNumber,
						TargetType: "ip",
						TargetGroupHC: &verifier.TargetGroupHC{
							Protocol:           "TCP",
							Port:               "traffic-port",
							Interval:           15,
							Timeout:            5,
							HealthyThreshold:   3,
							UnhealthyThreshold: 3,
						},
					},
					{
						Protocol:   "UDP",
						Port:       8080,
						NumTargets: targetNumber,
						TargetType: "ip",
						TargetGroupHC: &verifier.TargetGroupHC{
							Protocol:           "TCP",
							Port:               "traffic-port",
							Interval:           15,
							Timeout:            5,
							HealthyThreshold:   3,
							UnhealthyThreshold: 3,
						},
					},
				}

				listenerPortMap := stack.Resources.GetListenersPortMap()
				// This listener _should_ not get materialized yet,
				// as the reference grant was not created.
				delete(listenerPortMap, strconv.Itoa(test_resources.CrossNamespacePort))

				By("verifying AWS loadbalancer resources", func() {
					err := verifier.VerifyAWSLoadBalancerResources(ctx, tf, lbARN, verifier.LoadBalancerExpectation{
						Type:         "network",
						Scheme:       "internet-facing",
						Listeners:    listenerPortMap,
						TargetGroups: expectedTargetGroups,
					})
					Expect(err).NotTo(HaveOccurred())
				})
				By("waiting for target group targets to be healthy", func() {
					err := verifier.WaitUntilTargetsAreHealthy(ctx, tf, lbARN, targetNumber)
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
				By("sending https request to the lb", func() {
					if hasTLS {
						url := fmt.Sprintf("https://%v/any-path", dnsName)
						Eventually(func() bool {
							return tf.HTTPVerifier.VerifyURL(url, http.ResponseCodeMatches(200)) == nil
						}, utils.PollTimeoutMedium, utils.PollIntervalMedium).Should(BeTrue())
					}
				})
				By("sending udp request to the lb", func() {
					endpoint := fmt.Sprintf("%v:8080", dnsName)
					err := verifyUDPUnlessSkipped(tf, endpoint)
					Expect(err).NotTo(HaveOccurred())
				})
				By("confirming the route status", func() {
					validateL4RouteStatusNotPermitted(tf, stack, hasTLS)
				})
				By("deploying ref grant", func() {
					err := auxiliaryStack.CreateReferenceGrants(ctx, tf, stack.Resources.CommonStack.Ns)
					Expect(err).NotTo(HaveOccurred())
					// Give some time to have the listener get materialized.
					time.Sleep(2 * time.Minute)
				})
				By("ensuring cross namespace is materialized", func() {
					// TODO -- This might be hacky. Currently, the TCP svc always is 0, while UDP is 1.
					expectedTargetGroups := []verifier.ExpectedTargetGroup{
						{ // This TG is used by Listeners: TLS:443 (if enabled) and TCP:80 (always enabled)
							Protocol:   "TCP",
							Port:       80,
							NumTargets: targetNumber,
							TargetType: "ip",
							TargetGroupHC: &verifier.TargetGroupHC{
								Protocol:           "TCP",
								Port:               "traffic-port",
								Interval:           15,
								Timeout:            5,
								HealthyThreshold:   3,
								UnhealthyThreshold: 3,
							},
						},
						{ // This TG is used by Listeners: TCP:5000 (cross-ns route)
							Protocol:   "TCP",
							Port:       80,
							NumTargets: targetNumber,
							TargetType: "ip",
							TargetGroupHC: &verifier.TargetGroupHC{
								Protocol:           "TCP",
								Port:               "traffic-port",
								Interval:           15,
								Timeout:            5,
								HealthyThreshold:   3,
								UnhealthyThreshold: 3,
							},
						},
						{
							Protocol:   "UDP",
							Port:       8080,
							NumTargets: targetNumber,
							TargetType: "ip",
							TargetGroupHC: &verifier.TargetGroupHC{
								Protocol:           "TCP",
								Port:               "traffic-port",
								Interval:           15,
								Timeout:            5,
								HealthyThreshold:   3,
								UnhealthyThreshold: 3,
							},
						},
					}

					err := verifier.VerifyAWSLoadBalancerResources(ctx, tf, lbARN, verifier.LoadBalancerExpectation{
						Type:         "network",
						Scheme:       "internet-facing",
						Listeners:    stack.Resources.GetListenersPortMap(),
						TargetGroups: expectedTargetGroups,
					})
					Expect(err).NotTo(HaveOccurred())
				})
				By("confirming the route status", func() {
					validateL4RouteStatusPermitted(tf, stack, hasTLS)
				})
				By("removing ref grant", func() {
					err := auxiliaryStack.DeleteReferenceGrants(ctx, tf)
					Expect(err).NotTo(HaveOccurred())
					// Give some time to have the reference grant to be deleted
					time.Sleep(2 * time.Minute)
				})
				By("ensuring cross namespace listener is removed", func() {
					// TODO -- This might be hacky. Currently, the TCP svc always is 0, while UDP is 1.
					expectedTargetGroups := []verifier.ExpectedTargetGroup{
						{ // This TG is used by Listeners: TLS:443 (if enabled) and TCP:80 (always enabled)
							Protocol:   "TCP",
							Port:       80,
							NumTargets: targetNumber,
							TargetType: "ip",
							TargetGroupHC: &verifier.TargetGroupHC{
								Protocol:           "TCP",
								Port:               "traffic-port",
								Interval:           15,
								Timeout:            5,
								HealthyThreshold:   3,
								UnhealthyThreshold: 3,
							},
						},
						{
							Protocol:   "UDP",
							Port:       8080,
							NumTargets: targetNumber,
							TargetType: "ip",
							TargetGroupHC: &verifier.TargetGroupHC{
								Protocol:           "TCP",
								Port:               "traffic-port",
								Interval:           15,
								Timeout:            5,
								HealthyThreshold:   3,
								UnhealthyThreshold: 3,
							},
						},
					}

					listenerPortMap := stack.Resources.GetListenersPortMap()
					// This listener _should_ not get materialized yet,
					// as the reference grant was not created.
					delete(listenerPortMap, strconv.Itoa(test_resources.CrossNamespacePort))

					err := verifier.VerifyAWSLoadBalancerResources(ctx, tf, lbARN, verifier.LoadBalancerExpectation{
						Type:         "network",
						Scheme:       "internet-facing",
						Listeners:    listenerPortMap,
						TargetGroups: expectedTargetGroups,
					})
					Expect(err).NotTo(HaveOccurred())
				})
				By("confirming the route status", func() {
					validateL4RouteStatusNotPermitted(tf, stack, hasTLS)
				})
			})
		})

		Context(fmt.Sprintf("with TCP_UDP listener, using readiness gates %+v", readinessGateEnabled), func() {
			It("should provision internet-facing load balancer resources", func() {
				interf := elbv2gw.LoadBalancerSchemeInternetFacing
				lbcSpec := elbv2gw.LoadBalancerConfigurationSpec{
					Scheme: &interf,
				}

				ipTargetType := elbv2gw.TargetTypeIP
				tgSpec := elbv2gw.TargetGroupConfigurationSpec{
					DefaultConfiguration: elbv2gw.TargetGroupProps{
						TargetType: &ipTargetType,
					},
				}

				By("deploying stack", func() {
					err := stack.DeployTCP_UDP(ctx, tf, lbcSpec, tgSpec, false)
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

				targetNumber := int(*stack.Resources.CommonStack.Dps[0].Spec.Replicas)

				expectedTargetGroups := []verifier.ExpectedTargetGroup{
					{
						Protocol:   "TCP_UDP",
						Port:       8080,
						NumTargets: targetNumber,
						TargetType: "ip",
						TargetGroupHC: &verifier.TargetGroupHC{
							Protocol:           "TCP",
							Port:               "traffic-port",
							Interval:           15,
							Timeout:            5,
							HealthyThreshold:   3,
							UnhealthyThreshold: 3,
						},
					},
				}

				listenerPortMap := map[string]string{
					"80": "TCP_UDP",
				}

				By("verifying AWS loadbalancer resources", func() {
					err := verifier.VerifyAWSLoadBalancerResources(ctx, tf, lbARN, verifier.LoadBalancerExpectation{
						Type:         "network",
						Scheme:       "internet-facing",
						Listeners:    listenerPortMap,
						TargetGroups: expectedTargetGroups,
					})
					Expect(err).NotTo(HaveOccurred())
				})
				By("waiting for target group targets to be healthy", func() {
					err := verifier.WaitUntilTargetsAreHealthy(ctx, tf, lbARN, targetNumber)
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
				By("sending udp request to the lb", func() {
					endpoint := fmt.Sprintf("%v:80", dnsName)
					err := verifyUDPUnlessSkipped(tf, endpoint)
					Expect(err).NotTo(HaveOccurred())
				})
			})
		})

		Context(fmt.Sprintf("with NLB ip target configuration, using weighted listener %+v", readinessGateEnabled), func() {
			It("should provision internet-facing load balancer resources", func() {
				interf := elbv2gw.LoadBalancerSchemeInternetFacing
				lbcSpec := elbv2gw.LoadBalancerConfigurationSpec{
					Scheme: &interf,
				}

				var hasTLS bool
				if len(tf.Options.CertificateARNs) > 0 {
					cert := strings.Split(tf.Options.CertificateARNs, ",")[0]

					lbcSpec.ListenerConfigurations = &[]elbv2gw.ListenerConfiguration{
						{
							DefaultCertificate: &cert,
							ProtocolPort:       "TLS:443",
						},
					}
					hasTLS = true
				}

				ipTargetType := elbv2gw.TargetTypeIP
				tgSpec := elbv2gw.TargetGroupConfigurationSpec{
					DefaultConfiguration: elbv2gw.TargetGroupProps{
						TargetType: &ipTargetType,
					},
				}

				By("deploying stack", func() {
					err := stack.DeployTCPWeightedStack(ctx, tf, lbcSpec, tgSpec, readinessGateEnabled)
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

				targetNumber := int(*stack.Resources.CommonStack.Dps[0].Spec.Replicas)

				// TODO -- This might be hacky. Currently, the TCP svc always is 0, while UDP is 1.
				expectedTargetGroups := []verifier.ExpectedTargetGroup{
					{
						Protocol:   "TCP",
						Port:       80,
						NumTargets: targetNumber,
						TargetType: "ip",
						TargetGroupHC: &verifier.TargetGroupHC{
							Protocol:           "TCP",
							Port:               "traffic-port",
							Interval:           15,
							Timeout:            5,
							HealthyThreshold:   3,
							UnhealthyThreshold: 3,
						},
					},
					{
						Protocol:   "TCP",
						Port:       80,
						NumTargets: targetNumber,
						TargetType: "ip",
						TargetGroupHC: &verifier.TargetGroupHC{
							Protocol:           "TCP",
							Port:               "traffic-port",
							Interval:           15,
							Timeout:            5,
							HealthyThreshold:   3,
							UnhealthyThreshold: 3,
						},
					},
				}

				By("verifying AWS loadbalancer resources", func() {
					err := verifier.VerifyAWSLoadBalancerResources(ctx, tf, lbARN, verifier.LoadBalancerExpectation{
						Type:         "network",
						Scheme:       "internet-facing",
						Listeners:    stack.Resources.GetListenersPortMap(),
						TargetGroups: expectedTargetGroups,
					})
					Expect(err).NotTo(HaveOccurred())
				})
				By("waiting for target group targets to be healthy", func() {
					err := verifier.WaitUntilTargetsAreHealthy(ctx, tf, lbARN, targetNumber)
					Expect(err).NotTo(HaveOccurred())
				})
				By("waiting until DNS name is available", func() {
					err := utils.WaitUntilDNSNameAvailable(ctx, dnsName)
					Expect(err).NotTo(HaveOccurred())
				})
				By("sending http request to the lb", func() {
					weightedRequestValidation(tf, fmt.Sprintf("http://%v/any-path", dnsName))
				})

				By("sending https request to the lb", func() {
					if hasTLS {
						weightedRequestValidation(tf, fmt.Sprintf("https://%v/any-path", dnsName))
					}
				})
			})
		})

		Context("with NLB ip target configuration, using passthrough tls", func() {
			It("should provision internet-facing load balancer resources", func() {
				interf := elbv2gw.LoadBalancerSchemeInternetFacing
				lbcSpec := elbv2gw.LoadBalancerConfigurationSpec{
					Scheme: &interf,
				}

				var hasTLS bool
				if len(tf.Options.CertificateARNs) > 0 {
					hasTLS = true
				}

				ipTargetType := elbv2gw.TargetTypeIP
				tgSpec := elbv2gw.TargetGroupConfigurationSpec{
					DefaultConfiguration: elbv2gw.TargetGroupProps{
						TargetType: &ipTargetType,
					},
				}

				By("deploying stack", func() {
					err := stack.Deploy(ctx, tf, nil, lbcSpec, tgSpec, hasTLS, gwv1.TLSModePassthrough, true)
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

				targetNumber := int(*stack.Resources.CommonStack.Dps[0].Spec.Replicas)

				expectedTargetGroups := []verifier.ExpectedTargetGroup{
					{ // This TG is used by Listeners: TCP:443 (if enabled) and TCP:80 (always enabled)
						Protocol:   "TCP",
						Port:       80,
						NumTargets: targetNumber,
						TargetType: "ip",
						TargetGroupHC: &verifier.TargetGroupHC{
							Protocol:           "TCP",
							Port:               "traffic-port",
							Interval:           15,
							Timeout:            5,
							HealthyThreshold:   3,
							UnhealthyThreshold: 3,
						},
					},
					{
						Protocol:   "UDP",
						Port:       8080,
						NumTargets: targetNumber,
						TargetType: "ip",
						TargetGroupHC: &verifier.TargetGroupHC{
							Protocol:           "TCP",
							Port:               "traffic-port",
							Interval:           15,
							Timeout:            5,
							HealthyThreshold:   3,
							UnhealthyThreshold: 3,
						},
					},
				}

				expectedListeners := stack.Resources.GetListenersPortMap()
				if hasTLS {
					// Pass through mode means that the NLB should treat the traffic as TCP, not TLS.
					expectedListeners["443"] = "TCP"
				}

				By("verifying AWS loadbalancer resources", func() {
					err := verifier.VerifyAWSLoadBalancerResources(ctx, tf, lbARN, verifier.LoadBalancerExpectation{
						Type:         "network",
						Scheme:       "internet-facing",
						Listeners:    expectedListeners,
						TargetGroups: expectedTargetGroups,
					})
					Expect(err).NotTo(HaveOccurred())
				})
				By("waiting for target group targets to be healthy", func() {
					err := verifier.WaitUntilTargetsAreHealthy(ctx, tf, lbARN, targetNumber)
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
				if hasTLS {
					By("sending tcp traffic to the passthrough listener", func() {
						url := fmt.Sprintf("http://%v:443/any-path", dnsName)
						Eventually(func() bool {
							return tf.HTTPVerifier.VerifyURL(url, http.ResponseCodeMatches(200)) == nil
						}, utils.PollTimeoutMedium, utils.PollIntervalMedium).Should(BeTrue())
					})
				}
			})
		})
	}

	Context("with NLB ip target configuration with listener mismatch in TCPRoute", func() {
		BeforeEach(func() {})
		It("should attach TCPRoute to only the existing listener and generate correct status", func() {
			interf := elbv2gw.LoadBalancerSchemeInternetFacing
			lbcSpec := elbv2gw.LoadBalancerConfigurationSpec{
				Scheme: &interf,
			}
			ipTargetType := elbv2gw.TargetTypeIP
			tgSpec := elbv2gw.TargetGroupConfigurationSpec{
				DefaultConfiguration: elbv2gw.TargetGroupProps{
					TargetType: &ipTargetType,
				},
			}

			By("deploying stack", func() {
				err := stack.DeployListenerMismatch(ctx, tf, lbcSpec, tgSpec, false)
				Expect(err).NotTo(HaveOccurred())
			})

			By("validating TCPRoute and Gateway status", func() {
				validateTCPRouteListenerMismatch(tf, stack)
			})
		})
	})

	Context("with NLB ip target and gateway-level default TGC via LBC", func() {
		It("should apply default TGC from LBC and merge with service-level TGC", func() {
			ipTargetType := elbv2gw.TargetTypeIP
			hcProtocol := elbv2gw.TargetGroupHealthCheckProtocolHTTP
			gwHCPath := "/gw-default-health"
			svcHCPath := "/svc-override-health"

			interf := elbv2gw.LoadBalancerSchemeInternetFacing
			lbcSpec := elbv2gw.LoadBalancerConfigurationSpec{
				Scheme: &interf,
				DefaultTargetGroupConfiguration: &elbv2gw.DefaultTargetGroupConfigurationReference{
					Name: "gw-default-tgc",
				},
			}

			defaultTGC := test_resources.BuildDefaultTargetGroupConfig("gw-default-tgc", elbv2gw.TargetGroupProps{
				TargetType: &ipTargetType,
				HealthCheckConfig: &elbv2gw.HealthCheckConfiguration{
					HealthCheckPath:     &gwHCPath,
					HealthCheckProtocol: &hcProtocol,
				},
			})

			svcTgSpec := elbv2gw.TargetGroupConfigurationSpec{
				DefaultConfiguration: elbv2gw.TargetGroupProps{
					HealthCheckConfig: &elbv2gw.HealthCheckConfiguration{
						HealthCheckPath:     &svcHCPath,
						HealthCheckProtocol: &hcProtocol,
					},
				},
			}

			By("deploying stack", func() {
				err := stack.DeployWithDefaultTGC(ctx, tf, lbcSpec, defaultTGC, svcTgSpec, true)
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

			By("verifying AWS loadbalancer resources with two ip target groups", func() {
				expectedTargetGroups := []verifier.ExpectedTargetGroup{
					{
						Protocol:   "TCP",
						Port:       80,
						TargetType: "ip",
						NumTargets: int(*stack.Resources.CommonStack.Dps[0].Spec.Replicas),
					},
					{
						Protocol:   "TCP",
						Port:       80,
						TargetType: "ip",
						NumTargets: int(*stack.Resources.CommonStack.Dps[0].Spec.Replicas),
					},
				}
				err := verifier.VerifyAWSLoadBalancerResources(ctx, tf, lbARN, verifier.LoadBalancerExpectation{
					Type:         "network",
					Scheme:       "internet-facing",
					Listeners:    stack.Resources.GetListenersPortMap(),
					TargetGroups: expectedTargetGroups,
				})
				Expect(err).NotTo(HaveOccurred())
			})

			By("verifying svc1 inherits gateway TGC and svc2 uses service-level TGC health check path", func() {
				targetGroups, err := tf.TGManager.GetTargetGroupsForLoadBalancer(ctx, lbARN)
				Expect(err).NotTo(HaveOccurred())
				Expect(len(targetGroups)).To(Equal(2))

				hcPaths := []string{}
				for _, tg := range targetGroups {
					Expect(string(tg.TargetType)).To(Equal("ip"))
					hcPaths = append(hcPaths, awssdk.ToString(tg.HealthCheckPath))
				}
				Expect(hcPaths).To(ContainElements("/gw-default-health", "/svc-override-health"))
			})

			By("waiting for target group targets to be healthy", func() {
				err := verifier.WaitUntilAllTargetsAreHealthy(ctx, tf, lbARN, int(*stack.Resources.CommonStack.Dps[0].Spec.Replicas)*2)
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

			By("updating default TGC health check path and verifying propagation", func() {
				tgcKey := types.NamespacedName{
					Name:      "gw-default-tgc",
					Namespace: stack.Resources.CommonStack.Ns.Name,
				}
				tgc := &elbv2gw.TargetGroupConfiguration{}
				err := tf.K8sClient.Get(ctx, tgcKey, tgc)
				Expect(err).NotTo(HaveOccurred())

				updatedHCPath := "/updated-default-health"
				tgc.Spec.DefaultConfiguration.HealthCheckConfig.HealthCheckPath = &updatedHCPath
				err = tf.K8sClient.Update(ctx, tgc)
				Expect(err).NotTo(HaveOccurred())
			})

			By("verifying AWS target group health check path updated after TGC change", func() {
				Eventually(func() bool {
					targetGroups, err := tf.TGManager.GetTargetGroupsForLoadBalancer(ctx, lbARN)
					if err != nil || len(targetGroups) == 0 {
						return false
					}
					for _, tg := range targetGroups {
						if awssdk.ToString(tg.HealthCheckPath) == "/updated-default-health" {
							return true
						}
					}
					return false
				}, utils.PollTimeoutLong, utils.PollIntervalMedium).Should(BeTrue())
			})
		})
	})

	Context("with NLB mutual authentication", func() {
		var certARN string
		var trustStoreARN string
		var advertiseTrustStoreCaNamesOn elbv2gw.AdvertiseTrustStoreCaNamesEnum
		var schemeInternetFacing elbv2gw.LoadBalancerScheme

		expectedTargetGroups := func() []verifier.ExpectedTargetGroup {
			targetNumber := int(*stack.Resources.CommonStack.Dps[0].Spec.Replicas)
			return []verifier.ExpectedTargetGroup{
				{
					Protocol:   "TCP",
					Port:       80,
					NumTargets: targetNumber,
					TargetType: "ip",
				},
				{
					Protocol:   "UDP",
					Port:       8080,
					NumTargets: targetNumber,
					TargetType: "ip",
				},
			}
		}

		BeforeEach(func() {
			if len(tf.Options.CertificateARNs) == 0 || tf.Options.TrustStoreARN == "" {
				Skip("Skipping test, certificate ARNs and trust store ARN must be specified")
			}

			certARN = strings.Split(tf.Options.CertificateARNs, ",")[0]
			trustStoreARN = tf.Options.TrustStoreARN

			advertiseTrustStoreCaNamesOn = elbv2gw.AdvertiseTrustStoreCaNamesEnumOn
			schemeInternetFacing = elbv2gw.LoadBalancerSchemeInternetFacing
		})

		It("should provision TLS listener with mutual authentication in verify mode", func() {
			By("deploying stack", func() {
				lbcSpec := elbv2gw.LoadBalancerConfigurationSpec{
					Scheme: &schemeInternetFacing,
				}

				lbcSpec.ListenerConfigurations = &[]elbv2gw.ListenerConfiguration{
					{
						DefaultCertificate: &certARN,
						ProtocolPort:       "TLS:443",
						MutualAuthentication: &elbv2gw.MutualAuthenticationAttributes{
							Mode:                          elbv2gw.MutualAuthenticationVerifyMode,
							TrustStore:                    &trustStoreARN,
							AdvertiseTrustStoreCaNames:    &advertiseTrustStoreCaNamesOn,
							IgnoreClientCertificateExpiry: awssdk.Bool(true),
						},
					},
				}
				ipTargetType := elbv2gw.TargetTypeIP
				tgSpec := elbv2gw.TargetGroupConfigurationSpec{
					DefaultConfiguration: elbv2gw.TargetGroupProps{
						TargetType: &ipTargetType,
					},
				}

				err := stack.Deploy(ctx, tf, nil, lbcSpec, tgSpec, true, gwv1.TLSModeTerminate, false)
				Expect(err).NotTo(HaveOccurred())
			})

			By("checking gateway status for lb dns name", func() {
				dnsName = stack.GetLoadBalancerIngressHostName()
				Expect(dnsName).ToNot(BeEmpty())
			})

			By("querying AWS load balancer from the dns name", func() {
				var err error
				lbARN, err = tf.LBManager.FindLoadBalancerByDNSName(ctx, dnsName)
				Expect(err).NotTo(HaveOccurred())
				Expect(lbARN).ToNot(BeEmpty())
			})

			By("verifying AWS load balancer resources", func() {
				err := verifier.VerifyAWSLoadBalancerResources(ctx, tf, lbARN, verifier.LoadBalancerExpectation{
					Type:         "network",
					Scheme:       "internet-facing",
					Listeners:    stack.Resources.GetListenersPortMap(),
					TargetGroups: expectedTargetGroups(),
				})
				Expect(err).NotTo(HaveOccurred())

				err = verifier.VerifyLoadBalancerListener(ctx, tf, lbARN, 443, &verifier.ListenerExpectation{
					ProtocolPort:          "TLS:443",
					DefaultCertificateARN: certARN,
					MutualAuthentication: &verifier.MutualAuthenticationExpectation{
						Mode:                             "verify",
						TrustStoreARN:                    trustStoreARN,
						AdvertiseTrustStoreCaNames:       "on",
						IgnoreClientCertificateExpiry:    true,
						ClientCertificateIdentityFilters: []elbv2types.ClientCertificateIdentityFilter{}, // API returns empty list by default
					},
				})
				Expect(err).NotTo(HaveOccurred())
			})

			By("waiting for target group targets to be healthy", func() {
				err := verifier.WaitUntilTargetsAreHealthy(ctx, tf, lbARN, int(*stack.Resources.CommonStack.Dps[0].Spec.Replicas))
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
		})

		It("should provision TLS listener with mutual auth verify mode and client certificate identity filters", func() {
			By("deploying stack", func() {
				lbcSpec := elbv2gw.LoadBalancerConfigurationSpec{
					Scheme: &schemeInternetFacing,
				}
				lbcSpec.ListenerConfigurations = &[]elbv2gw.ListenerConfiguration{
					{
						DefaultCertificate: &certARN,
						ProtocolPort:       "TLS:443",
						MutualAuthentication: &elbv2gw.MutualAuthenticationAttributes{
							Mode:       elbv2gw.MutualAuthenticationVerifyMode,
							TrustStore: &trustStoreARN,
							ClientCertificateIdentityFilters: []elbv2gw.ClientCertificateIdentityFilter{
								{
									Action:    elbv2gw.ClientCertificateIdentityFilterActionAccept,
									Field:     elbv2gw.ClientCertificateIdentityFilterFieldSubjectOu,
									MatchType: elbv2gw.MatchTypePrefix,
									Value:     "value-1",
								},
								{
									Action:    elbv2gw.ClientCertificateIdentityFilterActionAccept,
									Field:     elbv2gw.ClientCertificateIdentityFilterFieldSanDns,
									MatchType: elbv2gw.MatchTypeExact,
									Value:     "value-2",
								},
							},
						},
					},
				}
				ipTargetType := elbv2gw.TargetTypeIP
				tgSpec := elbv2gw.TargetGroupConfigurationSpec{
					DefaultConfiguration: elbv2gw.TargetGroupProps{
						TargetType: &ipTargetType,
					},
				}

				err := stack.Deploy(ctx, tf, nil, lbcSpec, tgSpec, true, gwv1.TLSModeTerminate, false)
				Expect(err).NotTo(HaveOccurred())
			})

			By("checking gateway status for lb dns name", func() {
				dnsName = stack.GetLoadBalancerIngressHostName()
				Expect(dnsName).ToNot(BeEmpty())
			})

			By("querying AWS load balancer from the dns name", func() {
				var err error
				lbARN, err = tf.LBManager.FindLoadBalancerByDNSName(ctx, dnsName)
				Expect(err).NotTo(HaveOccurred())
				Expect(lbARN).ToNot(BeEmpty())
			})

			By("verifying AWS load balancer resources", func() {
				err := verifier.VerifyAWSLoadBalancerResources(ctx, tf, lbARN, verifier.LoadBalancerExpectation{
					Type:         "network",
					Scheme:       "internet-facing",
					Listeners:    stack.Resources.GetListenersPortMap(),
					TargetGroups: expectedTargetGroups(),
				})
				Expect(err).NotTo(HaveOccurred())

				err = verifier.VerifyLoadBalancerListener(ctx, tf, lbARN, 443, &verifier.ListenerExpectation{
					ProtocolPort:          "TLS:443",
					DefaultCertificateARN: certARN,
					MutualAuthentication: &verifier.MutualAuthenticationExpectation{
						Mode:                          "verify",
						TrustStoreARN:                 trustStoreARN,
						AdvertiseTrustStoreCaNames:    "off",
						IgnoreClientCertificateExpiry: false,
						ClientCertificateIdentityFilters: []elbv2types.ClientCertificateIdentityFilter{
							{
								Action:    elbv2types.ClientCertificateIdentityFilterActionAccept,
								Field:     elbv2types.ClientCertificateIdentityFilterFieldSubjectOu,
								MatchType: elbv2types.ClientCertificateIdentityFilterMatchTypePrefix,
								Value:     awssdk.String("value-1"),
							},
							{
								Action:    elbv2types.ClientCertificateIdentityFilterActionAccept,
								Field:     elbv2types.ClientCertificateIdentityFilterFieldSanDns,
								MatchType: elbv2types.ClientCertificateIdentityFilterMatchTypeExact,
								Value:     awssdk.String("value-2"),
							},
						},
					},
				})
				Expect(err).NotTo(HaveOccurred())
			})

			By("waiting for target group targets to be healthy", func() {
				err := verifier.WaitUntilTargetsAreHealthy(ctx, tf, lbARN, int(*stack.Resources.CommonStack.Dps[0].Spec.Replicas))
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
		})
	})
})
