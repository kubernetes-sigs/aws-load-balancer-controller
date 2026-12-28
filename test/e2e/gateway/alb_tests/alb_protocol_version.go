package alb_tests

import (
	"context"
	"crypto/tls"
	"fmt"
	nethttp "net/http"
	"strings"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	elbv2types "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/util/sets"
	elbv2gw "sigs.k8s.io/aws-load-balancer-controller/v3/apis/gateway/v1"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/e2e/gateway/test_resources"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/utils"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/verifier"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"
)

var _ = Describe("test k8s alb gateway target group protocol version per listener", func() {
	var (
		ctx     context.Context
		stack   ALBTestStack
		dnsName string
		lbARN   string
	)
	BeforeEach(func() {
		if !tf.Options.EnableGatewayTests {
			Skip("Skipping gateway tests")
		}
		ctx = context.Background()
		stack = ALBTestStack{}
	})

	AfterEach(func() {
		Expect(stack.Cleanup(ctx, tf)).To(Succeed())
	})

	Context("with an HTTPRoute on HTTP and HTTPS listeners to an h2c backend", func() {
		It("should use an HTTP1 target group on the HTTP listener and an HTTP2 target group on the HTTPS listener", func() {
			if len(tf.Options.CertificateARNs) == 0 {
				Skip("Skipping tests, certificates not specified")
			}

			interf := elbv2gw.LoadBalancerSchemeInternetFacing
			cert := strings.Split(tf.Options.CertificateARNs, ",")[0]
			lbcSpec := elbv2gw.LoadBalancerConfigurationSpec{
				Scheme: &interf,
				ListenerConfigurations: &[]elbv2gw.ListenerConfiguration{
					{
						ProtocolPort:       "HTTPS:443",
						DefaultCertificate: &cert,
					},
				},
			}
			ipTargetType := elbv2gw.TargetTypeIP
			tgSpec := elbv2gw.TargetGroupConfigurationSpec{
				DefaultConfiguration: elbv2gw.TargetGroupProps{
					TargetType: &ipTargetType,
				},
			}
			gwListeners := []gwv1.Listener{
				{
					Name:     "http80",
					Port:     80,
					Protocol: gwv1.HTTPProtocolType,
				},
				{
					Name:     "https443",
					Port:     443,
					Protocol: gwv1.HTTPSProtocolType,
				},
			}
			// No sectionName, so the route attaches to both listeners.
			httpr := test_resources.BuildHTTPRoute([]string{}, []gwv1.HTTPRouteRule{
				{
					BackendRefs: []gwv1.HTTPBackendRef{
						{
							BackendRef: gwv1.BackendRef{
								BackendObjectReference: gwv1.BackendObjectReference{
									Name: test_resources.GRPCDefaultName,
									Port: &test_resources.DefaultGrpcPort,
								},
							},
						},
					},
				},
			}, nil)

			By("deploying stack", func() {
				err := stack.DeployH2C(ctx, tf, gwListeners, []*gwv1.HTTPRoute{httpr}, lbcSpec, tgSpec, false)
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

			By("verifying the protocol version of the target group behind each listener", func() {
				tgs, err := tf.TGManager.GetTargetGroupsForLoadBalancer(ctx, lbARN)
				Expect(err).NotTo(HaveOccurred())

				// The HTTP listener supports only HTTP1. The HTTPS listener must not reuse that
				// target group, it needs its own HTTP2 one.
				Expect(listenerTargetGroupProtocolVersions(ctx, lbARN, tgs, "80")).To(Equal([]string{"HTTP1"}), "target group protocol versions on port 80")
				Expect(listenerTargetGroupProtocolVersions(ctx, lbARN, tgs, "443")).To(Equal([]string{"HTTP2"}), "target group protocol versions on port 443")
				Expect(tgs).To(HaveLen(2))
			})

			By("waiting until DNS name is available", func() {
				err := utils.WaitUntilDNSNameAvailable(ctx, dnsName)
				Expect(err).NotTo(HaveOccurred())
			})

			By("sending a gRPC request to the HTTPS listener", func() {
				// The ALB answers a gRPC request with 464 when the target group protocol version
				// is HTTP1. Only the status code is checked, so the check does not depend on the
				// backend passing the HTTP2 health check.
				client := &nethttp.Client{
					Timeout: 15 * time.Second,
					Transport: &nethttp.Transport{
						TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
						ForceAttemptHTTP2: true,
					},
				}
				url := fmt.Sprintf("https://%s/echo.EchoService/Echo", dnsName)
				Eventually(func(g Gomega) {
					req, err := nethttp.NewRequestWithContext(ctx, nethttp.MethodPost, url, nil)
					g.Expect(err).NotTo(HaveOccurred())
					req.Header.Set("Content-Type", "application/grpc")
					req.Header.Set("TE", "trailers")
					resp, err := client.Do(req)
					g.Expect(err).NotTo(HaveOccurred())
					defer resp.Body.Close()
					g.Expect(resp.ProtoMajor).To(Equal(2))
					g.Expect(resp.StatusCode).NotTo(Equal(464))
				}, 2*time.Minute, 10*time.Second).Should(Succeed())
			})
		})
	})
})

// listenerTargetGroupProtocolVersions returns the sorted protocol versions of the target groups
// that the rules of the listener on the given port forward to.
func listenerTargetGroupProtocolVersions(ctx context.Context, lbARN string, tgs []elbv2types.TargetGroup, port string) []string {
	versionByARN := make(map[string]string, len(tgs))
	for _, tg := range tgs {
		versionByARN[awssdk.ToString(tg.TargetGroupArn)] = awssdk.ToString(tg.ProtocolVersion)
	}

	lsARN := verifier.GetLoadBalancerListenerARN(ctx, tf, lbARN, port)
	Expect(lsARN).ToNot(BeEmpty(), "listener on port %s", port)
	rules, err := tf.LBManager.GetLoadBalancerListenerRules(ctx, lsARN)
	Expect(err).NotTo(HaveOccurred())

	versions := sets.New[string]()
	for _, rule := range rules {
		for _, action := range rule.Actions {
			if action.Type != elbv2types.ActionTypeEnumForward {
				continue
			}
			if action.TargetGroupArn != nil {
				versions.Insert(versionByARN[awssdk.ToString(action.TargetGroupArn)])
			}
			if action.ForwardConfig != nil {
				for _, tg := range action.ForwardConfig.TargetGroups {
					versions.Insert(versionByARN[awssdk.ToString(tg.TargetGroupArn)])
				}
			}
		}
	}
	return sets.List(versions)
}
