package ingress

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/shared_utils"

	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"

	elbv2types "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/gavv/httpexpect/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	elbv2api "sigs.k8s.io/aws-load-balancer-controller/v3/apis/elbv2/v1beta1"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/k8s"
	elbv2model "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/elbv2"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/fixture"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/manifest"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/utils"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/verifier"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("vanilla ingress tests", func() {
	var (
		ctx context.Context
		// sandbox namespace
		sandboxNS *corev1.Namespace
	)

	exact := networking.PathTypeExact

	BeforeEach(func() {
		ctx = context.Background()

		By("setup sandbox namespace", func() {
			tf.Logger.Info("allocating namespace")
			ns, err := tf.NSManager.AllocateNamespace(ctx, "aws-lb-e2e")
			Expect(err).NotTo(HaveOccurred())
			tf.Logger.Info("allocated namespace", "name", ns.Name)
			sandboxNS = ns
		})
	})

	AfterEach(func() {
		if sandboxNS != nil {
			By("teardown sandbox namespace", func() {
				{
					tf.Logger.Info("deleting namespace", "name", sandboxNS.Name)
					err := tf.K8sClient.Delete(ctx, sandboxNS)
					Expect(err).Should(SatisfyAny(BeNil(), Satisfy(apierrs.IsNotFound)))
					tf.Logger.Info("deleted namespace", "name", sandboxNS.Name)
				}
				{
					tf.Logger.Info("waiting namespace becomes deleted", "name", sandboxNS.Name)
					err := tf.NSManager.WaitUntilNamespaceDeleted(ctx, sandboxNS)
					Expect(err).NotTo(HaveOccurred())
					tf.Logger.Info("namespace becomes deleted", "name", sandboxNS.Name)
				}
			})
		}
	})

	Context("with basic settings", func() {
		It("[ingress-class] in IP mode, with IngressClass configured with 'ingress.k8s.aws/alb' controller, one ALB shall be created and functional", func() {
			appBuilder := manifest.NewFixedResponseServiceBuilder()
			ingBuilder := manifest.NewIngressBuilder()
			dp, svc := appBuilder.Build(sandboxNS.Name, "app", tf.Options.TestImageRegistry)
			ingBackend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: svc.Name,
					Port: networking.ServiceBackendPort{
						Number: 80,
					},
				},
			}
			ingClass := &networking.IngressClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: sandboxNS.Name,
				},
				Spec: networking.IngressClassSpec{
					Controller: "ingress.k8s.aws/alb",
				},
			}
			annotation := map[string]string{
				"alb.ingress.kubernetes.io/scheme":      "internet-facing",
				"alb.ingress.kubernetes.io/target-type": "ip",
			}
			if tf.Options.IPFamily == framework.IPv6 {
				annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
			}
			ing := ingBuilder.
				AddHTTPRoute("", networking.HTTPIngressPath{Path: "/path", PathType: &exact, Backend: ingBackend}).
				WithIngressClassName(ingClass.Name).
				WithAnnotations(annotation).Build(sandboxNS.Name, "ing")
			resStack := fixture.NewK8SResourceStack(tf, dp, svc, ingClass, ing)
			err := resStack.Setup(ctx)
			Expect(err).NotTo(HaveOccurred())

			defer resStack.TearDown(ctx)

			lbARN, lbDNS := ExpectOneLBProvisionedForIngress(ctx, tf, ing)
			// test traffic
			ExpectLBDNSBeAvailable(ctx, tf, lbARN, lbDNS)
			httpExp := httpexpect.New(tf.LoggerReporter, fmt.Sprintf("http://%v", lbDNS))
			httpExp.GET("/path").Expect().
				Status(http.StatusOK).
				Body().Equal("Hello World!")
		})
		It("[ingress-class] in Instance mode, with IngressClass configured with 'ingress.k8s.aws/alb' controller, one ALB shall be created and functional", func() {
			appBuilder := manifest.NewFixedResponseServiceBuilder()
			ingBuilder := manifest.NewIngressBuilder()
			dp, svc := appBuilder.Build(sandboxNS.Name, "app", tf.Options.TestImageRegistry)
			ingBackend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: svc.Name,
					Port: networking.ServiceBackendPort{
						Number: 80,
					},
				},
			}
			ingClass := &networking.IngressClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: sandboxNS.Name,
				},
				Spec: networking.IngressClassSpec{
					Controller: "ingress.k8s.aws/alb",
				},
			}
			annotation := map[string]string{
				"alb.ingress.kubernetes.io/scheme": "internet-facing",
			}
			if tf.Options.IPFamily == framework.IPv6 {
				annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
			}
			ing := ingBuilder.
				AddHTTPRoute("", networking.HTTPIngressPath{Path: "/path", PathType: &exact, Backend: ingBackend}).
				WithIngressClassName(ingClass.Name).
				WithAnnotations(annotation).Build(sandboxNS.Name, "ing")
			resStack := fixture.NewK8SResourceStack(tf, dp, svc, ingClass, ing)
			err := resStack.Setup(ctx)
			Expect(err).NotTo(HaveOccurred())

			defer resStack.TearDown(ctx)

			lbARN, lbDNS := ExpectOneLBProvisionedForIngress(ctx, tf, ing)
			// test traffic
			ExpectLBDNSBeAvailable(ctx, tf, lbARN, lbDNS)
			httpExp := httpexpect.New(tf.LoggerReporter, fmt.Sprintf("http://%v", lbDNS))
			httpExp.GET("/path").Expect().
				Status(http.StatusOK).
				Body().Equal("Hello World!")
		})

		It("ingress in IP mode, with 'kubernetes.io/ingress.class' annotation set to 'alb', one ALB shall be created and functional", func() {
			appBuilder := manifest.NewFixedResponseServiceBuilder()
			ingBuilder := manifest.NewIngressBuilder()
			dp, svc := appBuilder.Build(sandboxNS.Name, "app", tf.Options.TestImageRegistry)
			ingBackend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: svc.Name,
					Port: networking.ServiceBackendPort{
						Number: 80,
					},
				},
			}
			annotation := map[string]string{
				"kubernetes.io/ingress.class":           "alb",
				"alb.ingress.kubernetes.io/scheme":      "internet-facing",
				"alb.ingress.kubernetes.io/target-type": "ip",
			}
			if tf.Options.IPFamily == framework.IPv6 {
				annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
			}
			ing := ingBuilder.
				AddHTTPRoute("", networking.HTTPIngressPath{Path: "/path", PathType: &exact, Backend: ingBackend}).
				WithAnnotations(annotation).Build(sandboxNS.Name, "ing")
			resStack := fixture.NewK8SResourceStack(tf, dp, svc, ing)
			err := resStack.Setup(ctx)
			Expect(err).NotTo(HaveOccurred())

			defer resStack.TearDown(ctx)

			lbARN, lbDNS := ExpectOneLBProvisionedForIngress(ctx, tf, ing)
			// test traffic
			ExpectLBDNSBeAvailable(ctx, tf, lbARN, lbDNS)
			httpExp := httpexpect.New(tf.LoggerReporter, fmt.Sprintf("http://%v", lbDNS))
			httpExp.GET("/path").Expect().
				Status(http.StatusOK).
				Body().Equal("Hello World!")
		})
		It("ingress in Instance mode, with 'kubernetes.io/ingress.class' annotation set to 'alb', one ALB shall be created and functional", func() {
			appBuilder := manifest.NewFixedResponseServiceBuilder()
			ingBuilder := manifest.NewIngressBuilder()
			dp, svc := appBuilder.Build(sandboxNS.Name, "app", tf.Options.TestImageRegistry)
			ingBackend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: svc.Name,
					Port: networking.ServiceBackendPort{
						Number: 80,
					},
				},
			}
			annotation := map[string]string{
				"kubernetes.io/ingress.class":      "alb",
				"alb.ingress.kubernetes.io/scheme": "internet-facing",
			}
			if tf.Options.IPFamily == framework.IPv6 {
				annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
			}
			ing := ingBuilder.
				AddHTTPRoute("", networking.HTTPIngressPath{Path: "/path", PathType: &exact, Backend: ingBackend}).
				WithAnnotations(annotation).Build(sandboxNS.Name, "ing")
			resStack := fixture.NewK8SResourceStack(tf, dp, svc, ing)
			err := resStack.Setup(ctx)
			Expect(err).NotTo(HaveOccurred())

			defer resStack.TearDown(ctx)

			lbARN, lbDNS := ExpectOneLBProvisionedForIngress(ctx, tf, ing)
			// test traffic
			ExpectLBDNSBeAvailable(ctx, tf, lbARN, lbDNS)
			httpExp := httpexpect.New(tf.LoggerReporter, fmt.Sprintf("http://%v", lbDNS))
			httpExp.GET("/path").Expect().
				Status(http.StatusOK).
				Body().Equal("Hello World!")
		})
	})

	Context("with IngressClass variant settings", func() {
		It("[ingress-class] with IngressClass configured with 'nginx' controller, no ALB shall be created", func() {
			appBuilder := manifest.NewFixedResponseServiceBuilder()
			ingBuilder := manifest.NewIngressBuilder()
			dp, svc := appBuilder.Build(sandboxNS.Name, "app", tf.Options.TestImageRegistry)
			ingBackend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: svc.Name,
					Port: networking.ServiceBackendPort{
						Number: 80,
					},
				},
			}
			ingClass := &networking.IngressClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: sandboxNS.Name,
				},
				Spec: networking.IngressClassSpec{
					Controller: "kubernetes.io/nginx",
				},
			}
			annotation := map[string]string{
				"alb.ingress.kubernetes.io/scheme": "internet-facing",
			}
			if tf.Options.IPFamily == framework.IPv6 {
				annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
			}
			ing := ingBuilder.
				AddHTTPRoute("", networking.HTTPIngressPath{Path: "/path", PathType: &exact, Backend: ingBackend}).
				WithIngressClassName(ingClass.Name).
				WithAnnotations(annotation).Build(sandboxNS.Name, "ing")
			resStack := fixture.NewK8SResourceStack(tf, dp, svc, ingClass, ing)
			err := resStack.Setup(ctx)
			Expect(err).NotTo(HaveOccurred())

			defer resStack.TearDown(ctx)

			ExpectNoLBProvisionedForIngress(ctx, tf, ing)
		})

		It("with 'kubernetes.io/ingress.class' annotation set to 'nginx', no ALB shall be created", func() {
			appBuilder := manifest.NewFixedResponseServiceBuilder()
			ingBuilder := manifest.NewIngressBuilder()
			dp, svc := appBuilder.Build(sandboxNS.Name, "app", tf.Options.TestImageRegistry)
			ingBackend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: svc.Name,
					Port: networking.ServiceBackendPort{
						Number: 80,
					},
				},
			}
			annotation := map[string]string{
				"kubernetes.io/ingress.class":      "nginx",
				"alb.ingress.kubernetes.io/scheme": "internet-facing",
			}
			if tf.Options.IPFamily == framework.IPv6 {
				annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
			}
			ing := ingBuilder.
				AddHTTPRoute("", networking.HTTPIngressPath{Path: "/path", PathType: &exact, Backend: ingBackend}).
				WithAnnotations(annotation).Build(sandboxNS.Name, "ing")
			resStack := fixture.NewK8SResourceStack(tf, dp, svc, ing)
			err := resStack.Setup(ctx)
			Expect(err).NotTo(HaveOccurred())

			defer resStack.TearDown(ctx)

			ExpectNoLBProvisionedForIngress(ctx, tf, ing)
		})

		It("without IngressClass or 'kubernetes.io/ingress.class' annotation, no ALB shall be created", func() {
			appBuilder := manifest.NewFixedResponseServiceBuilder()
			ingBuilder := manifest.NewIngressBuilder()
			dp, svc := appBuilder.Build(sandboxNS.Name, "app", tf.Options.TestImageRegistry)
			ingBackend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: svc.Name,
					Port: networking.ServiceBackendPort{
						Number: 80,
					},
				},
			}
			annotation := map[string]string{
				"alb.ingress.kubernetes.io/scheme": "internet-facing",
			}
			if tf.Options.IPFamily == framework.IPv6 {
				annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
			}
			ing := ingBuilder.
				AddHTTPRoute("", networking.HTTPIngressPath{Path: "/path", PathType: &exact, Backend: ingBackend}).
				WithAnnotations(annotation).Build(sandboxNS.Name, "ing")
			resStack := fixture.NewK8SResourceStack(tf, dp, svc, ing)
			err := resStack.Setup(ctx)
			Expect(err).NotTo(HaveOccurred())

			defer resStack.TearDown(ctx)

			ExpectNoLBProvisionedForIngress(ctx, tf, ing)
		})
	})

	Context("with `alb.ingress.kubernetes.io/load-balancer-name` variant settings", func() {
		It("with 'alb.ingress.kubernetes.io/load-balancer-name' annotation explicitly specified, one ALB shall be created and functional", func() {
			appBuilder := manifest.NewFixedResponseServiceBuilder()
			ingBuilder := manifest.NewIngressBuilder()
			dp, svc := appBuilder.Build(sandboxNS.Name, "app", tf.Options.TestImageRegistry)
			ingBackend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: svc.Name,
					Port: networking.ServiceBackendPort{
						Number: 80,
					},
				},
			}
			safeClusterName := strings.ReplaceAll(tf.Options.ClusterName, ".", "-")
			lbName := fmt.Sprintf("%.16s-%.15s", safeClusterName, sandboxNS.Name)
			annotation := map[string]string{
				"kubernetes.io/ingress.class":                  "alb",
				"alb.ingress.kubernetes.io/scheme":             "internet-facing",
				"alb.ingress.kubernetes.io/load-balancer-name": lbName,
			}
			if tf.Options.IPFamily == framework.IPv6 {
				annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
				annotation["alb.ingress.kubernetes.io/target-type"] = "ip"
			}
			ing := ingBuilder.
				AddHTTPRoute("", networking.HTTPIngressPath{Path: "/path", PathType: &exact, Backend: ingBackend}).
				WithAnnotations(annotation).Build(sandboxNS.Name, "ing")
			resStack := fixture.NewK8SResourceStack(tf, dp, svc, ing)
			err := resStack.Setup(ctx)
			Expect(err).NotTo(HaveOccurred())

			defer resStack.TearDown(ctx)

			lbARN, lbDNS := ExpectOneLBProvisionedForIngress(ctx, tf, ing)

			sdkLB, err := tf.LBManager.GetLoadBalancerFromARN(ctx, lbARN)
			Expect(err).NotTo(HaveOccurred())
			Expect(awssdk.ToString(sdkLB.LoadBalancerName)).Should(Equal(lbName))

			// test traffic
			ExpectLBDNSBeAvailable(ctx, tf, lbARN, lbDNS)
			httpExp := httpexpect.New(tf.LoggerReporter, fmt.Sprintf("http://%v", lbDNS))
			httpExp.GET("/path").Expect().
				Status(http.StatusOK).
				Body().Equal("Hello World!")
		})
	})

	Context("with ALB IP targets and named target port", func() {
		It("with 'alb.ingress.kubernetes.io/target-type' annotation explicitly specified, one ALB shall be created and functional", func() {
			appBuilder := manifest.NewFixedResponseServiceBuilder().WithTargetPortName("e2e-targetport")
			ingBuilder := manifest.NewIngressBuilder()
			dp, svc := appBuilder.Build(sandboxNS.Name, "app", tf.Options.TestImageRegistry)
			ingBackend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: svc.Name,
					Port: networking.ServiceBackendPort{
						Number: 80,
					},
				},
			}
			annotation := map[string]string{
				"kubernetes.io/ingress.class":           "alb",
				"alb.ingress.kubernetes.io/scheme":      "internet-facing",
				"alb.ingress.kubernetes.io/target-type": "ip",
			}
			if tf.Options.IPFamily == framework.IPv6 {
				annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
			}
			ing := ingBuilder.
				AddHTTPRoute("", networking.HTTPIngressPath{Path: "/path", PathType: &exact, Backend: ingBackend}).
				WithAnnotations(annotation).Build(sandboxNS.Name, "ing")
			resStack := fixture.NewK8SResourceStack(tf, dp, svc, ing)
			err := resStack.Setup(ctx)
			Expect(err).NotTo(HaveOccurred())

			defer resStack.TearDown(ctx)

			lbARN, lbDNS := ExpectOneLBProvisionedForIngress(ctx, tf, ing)

			// test traffic
			ExpectLBDNSBeAvailable(ctx, tf, lbARN, lbDNS)
			httpExp := httpexpect.New(tf.LoggerReporter, fmt.Sprintf("http://%v", lbDNS))
			httpExp.GET("/path").Expect().
				Status(http.StatusOK).
				Body().Equal("Hello World!")
		})
	})

	Context("with ALB IP targets, named target port and endPointSlices enabled", func() {
		It("with 'alb.ingress.kubernetes.io/target-type' annotation explicitly specified, and endPointSlices enabled, one ALB shall be created and functional", func() {
			appBuilder := manifest.NewFixedResponseServiceBuilder().WithTargetPortName("e2e-targetport")
			ingBuilder := manifest.NewIngressBuilder()
			dp, svc := appBuilder.Build(sandboxNS.Name, "app", tf.Options.TestImageRegistry)
			ingBackend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: svc.Name,
					Port: networking.ServiceBackendPort{
						Number: 80,
					},
				},
			}
			annotation := map[string]string{
				"kubernetes.io/ingress.class":           "alb",
				"alb.ingress.kubernetes.io/scheme":      "internet-facing",
				"alb.ingress.kubernetes.io/target-type": "ip",
			}
			if tf.Options.IPFamily == framework.IPv6 {
				annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
			}
			ing := ingBuilder.
				AddHTTPRoute("", networking.HTTPIngressPath{Path: "/path", PathType: &exact, Backend: ingBackend}).
				WithAnnotations(annotation).Build(sandboxNS.Name, "ing")
			resStack := fixture.NewK8SResourceStack(tf, dp, svc, ing)
			err := resStack.Setup(ctx)
			Expect(err).NotTo(HaveOccurred())

			defer resStack.TearDown(ctx)

			lbARN, lbDNS := ExpectOneLBProvisionedForIngress(ctx, tf, ing)

			// test traffic
			ExpectLBDNSBeAvailable(ctx, tf, lbARN, lbDNS)
			httpExp := httpexpect.New(tf.LoggerReporter, fmt.Sprintf("http://%v", lbDNS))
			httpExp.GET("/path").Expect().
				Status(http.StatusOK).
				Body().Equal("Hello World!")
		})
	})

	Context("with `alb.ingress.kubernetes.io/actions.${action-name}` variant settings", func() {
		It("with annotation based actions, one ALB shall be created and functional", func() {
			appBuilder := manifest.NewFixedResponseServiceBuilder()
			ingBuilder := manifest.NewIngressBuilder()
			dp1, svc1 := appBuilder.WithHTTPBody("app-1").Build(sandboxNS.Name, "app-1", tf.Options.TestImageRegistry)
			dp2, svc2 := appBuilder.WithHTTPBody("app-2").Build(sandboxNS.Name, "app-2", tf.Options.TestImageRegistry)
			ingResponse503Backend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: "response-503",
					Port: networking.ServiceBackendPort{
						Name: "use-annotation",
					},
				},
			}
			ingRedirectToAWSBackend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: "redirect-to-aws",
					Port: networking.ServiceBackendPort{
						Name: "use-annotation",
					},
				},
			}
			ingForwardSingleTGBackend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: "forward-single-tg",
					Port: networking.ServiceBackendPort{
						Name: "use-annotation",
					},
				},
			}
			ingForwardMultipleTGBackend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: "forward-multiple-tg",
					Port: networking.ServiceBackendPort{
						Name: "use-annotation",
					},
				},
			}
			annotation := map[string]string{
				"kubernetes.io/ingress.class":                           "alb",
				"alb.ingress.kubernetes.io/scheme":                      "internet-facing",
				"alb.ingress.kubernetes.io/actions.response-503":        "{\"type\":\"fixed-response\",\"fixedResponseConfig\":{\"contentType\":\"text/plain\",\"statusCode\":\"503\",\"messageBody\":\"503 error text\"}}",
				"alb.ingress.kubernetes.io/actions.redirect-to-aws":     "{\"type\":\"redirect\",\"redirectConfig\":{\"host\":\"aws.amazon.com\",\"path\":\"/eks/\",\"port\":\"443\",\"protocol\":\"HTTPS\",\"query\":\"k=v\",\"statusCode\":\"HTTP_302\"}}",
				"alb.ingress.kubernetes.io/actions.forward-single-tg":   "{\"type\":\"forward\",\"forwardConfig\":{\"targetGroups\":[{\"serviceName\":\"app-1\",\"servicePort\":\"80\"}]}}",
				"alb.ingress.kubernetes.io/actions.forward-multiple-tg": "{\"type\":\"forward\",\"forwardConfig\":{\"targetGroups\":[{\"serviceName\":\"app-1\",\"servicePort\":\"80\",\"weight\":20},{\"serviceName\":\"app-2\",\"servicePort\":80,\"weight\":80}],\"targetGroupStickinessConfig\":{\"enabled\":true,\"durationSeconds\":200}}}",
			}
			if tf.Options.IPFamily == framework.IPv6 {
				annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
				annotation["alb.ingress.kubernetes.io/target-type"] = "ip"
			}
			ing := ingBuilder.
				AddHTTPRoute("", networking.HTTPIngressPath{Path: "/response-503", PathType: &exact, Backend: ingResponse503Backend}).
				AddHTTPRoute("", networking.HTTPIngressPath{Path: "/redirect-to-aws", PathType: &exact, Backend: ingRedirectToAWSBackend}).
				AddHTTPRoute("", networking.HTTPIngressPath{Path: "/forward-single-tg", PathType: &exact, Backend: ingForwardSingleTGBackend}).
				AddHTTPRoute("", networking.HTTPIngressPath{Path: "/forward-multiple-tg", PathType: &exact, Backend: ingForwardMultipleTGBackend}).
				WithAnnotations(annotation).Build(sandboxNS.Name, "ing")
			resStack := fixture.NewK8SResourceStack(tf, dp1, svc1, dp2, svc2, ing)
			err := resStack.Setup(ctx)
			Expect(err).NotTo(HaveOccurred())

			defer resStack.TearDown(ctx)

			lbARN, lbDNS := ExpectOneLBProvisionedForIngress(ctx, tf, ing)
			// test traffic
			ExpectLBDNSBeAvailable(ctx, tf, lbARN, lbDNS)
			httpExp := httpexpect.New(tf.LoggerReporter, fmt.Sprintf("http://%v", lbDNS))
			httpExp.GET("/response-503").Expect().
				Status(http.StatusServiceUnavailable).
				Body().Equal("503 error text")
			httpExp.GET("/redirect-to-aws").WithRedirectPolicy(httpexpect.DontFollowRedirects).Expect().
				Status(http.StatusFound).
				Header("Location").Equal("https://aws.amazon.com:443/eks/?k=v")
			httpExp.GET("/forward-single-tg").Expect().
				Status(http.StatusOK).
				Body().Equal("app-1")
			httpExp.GET("/forward-multiple-tg").Expect().
				Status(http.StatusOK).
				Body().Match("app-1|app-2")
		})
	})

	Context("with `alb.ingress.kubernetes.io/conditions.${conditions-name}` variant settings", func() {
		It("with annotation based conditions, one ALB shall be created and functional", func() {
			ingBuilder := manifest.NewIngressBuilder()
			ingRulePath1Backend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: "rule-path1",
					Port: networking.ServiceBackendPort{
						Name: "use-annotation",
					},
				},
			}
			ingRulePath2Backend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: "rule-path2",
					Port: networking.ServiceBackendPort{
						Name: "use-annotation",
					},
				},
			}
			ingRulePath3Backend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: "rule-path3",
					Port: networking.ServiceBackendPort{
						Name: "use-annotation",
					},
				},
			}
			ingRulePath4Backend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: "rule-path4",
					Port: networking.ServiceBackendPort{
						Name: "use-annotation",
					},
				},
			}
			ingRulePath5Backend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: "rule-path5",
					Port: networking.ServiceBackendPort{
						Name: "use-annotation",
					},
				},
			}
			ingRulePath6Backend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: "rule-path6",
					Port: networking.ServiceBackendPort{
						Name: "use-annotation",
					},
				},
			}
			ingRulePath7Backend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: "rule-path7",
					Port: networking.ServiceBackendPort{
						Name: "use-annotation",
					},
				},
			}

			annotation := map[string]string{
				"kubernetes.io/ingress.class":                     "alb",
				"alb.ingress.kubernetes.io/scheme":                "internet-facing",
				"alb.ingress.kubernetes.io/actions.rule-path1":    "{\"type\":\"fixed-response\",\"fixedResponseConfig\":{\"contentType\":\"text/plain\",\"statusCode\":\"200\",\"messageBody\":\"Host is www.example.com OR anno.example.com\"}}",
				"alb.ingress.kubernetes.io/conditions.rule-path1": "[{\"field\":\"host-header\",\"hostHeaderConfig\":{\"values\":[\"anno.example.com\"]}}]",
				"alb.ingress.kubernetes.io/actions.rule-path2":    "{\"type\":\"fixed-response\",\"fixedResponseConfig\":{\"contentType\":\"text/plain\",\"statusCode\":\"200\",\"messageBody\":\"Path is /path2 OR /anno/path2\"}}",
				"alb.ingress.kubernetes.io/conditions.rule-path2": "[{\"field\":\"path-pattern\",\"pathPatternConfig\":{\"values\":[\"/anno/path2\"]}}]",
				"alb.ingress.kubernetes.io/actions.rule-path3":    "{\"type\":\"fixed-response\",\"fixedResponseConfig\":{\"contentType\":\"text/plain\",\"statusCode\":\"200\",\"messageBody\":\"Http header HeaderName is HeaderValue1 OR HeaderValue2\"}}",
				"alb.ingress.kubernetes.io/conditions.rule-path3": "[{\"field\":\"http-header\",\"httpHeaderConfig\":{\"httpHeaderName\": \"HeaderName\", \"values\":[\"HeaderValue1\", \"HeaderValue2\"]}}]",
				"alb.ingress.kubernetes.io/actions.rule-path4":    "{\"type\":\"fixed-response\",\"fixedResponseConfig\":{\"contentType\":\"text/plain\",\"statusCode\":\"200\",\"messageBody\":\"Http request method is GET OR HEAD\"}}",
				"alb.ingress.kubernetes.io/conditions.rule-path4": "[{\"field\":\"http-request-method\",\"httpRequestMethodConfig\":{\"Values\":[\"GET\", \"HEAD\"]}}]",
				"alb.ingress.kubernetes.io/actions.rule-path5":    "{\"type\":\"fixed-response\",\"fixedResponseConfig\":{\"contentType\":\"text/plain\",\"statusCode\":\"200\",\"messageBody\":\"Query string is paramA:valueA1 OR paramA:valueA2\"}}",
				"alb.ingress.kubernetes.io/conditions.rule-path5": "[{\"field\":\"query-string\",\"queryStringConfig\":{\"values\":[{\"key\":\"paramA\",\"value\":\"valueA1\"},{\"key\":\"paramA\",\"value\":\"valueA2\"}]}}]",
				"alb.ingress.kubernetes.io/actions.rule-path6":    "{\"type\":\"fixed-response\",\"fixedResponseConfig\":{\"contentType\":\"text/plain\",\"statusCode\":\"200\",\"messageBody\":\"Source IP is 192.168.0.0/16 OR 172.16.0.0/16\"}}",
				"alb.ingress.kubernetes.io/conditions.rule-path6": "[{\"field\":\"source-ip\",\"sourceIpConfig\":{\"values\":[\"192.168.0.0/16\", \"172.16.0.0/16\"]}}]",
				"alb.ingress.kubernetes.io/actions.rule-path7":    "{\"type\":\"fixed-response\",\"fixedResponseConfig\":{\"contentType\":\"text/plain\",\"statusCode\":\"200\",\"messageBody\":\"multiple conditions applies\"}}",
				"alb.ingress.kubernetes.io/conditions.rule-path7": "[{\"field\":\"http-header\",\"httpHeaderConfig\":{\"httpHeaderName\": \"HeaderName\", \"values\":[\"HeaderValue\"]}},{\"field\":\"query-string\",\"queryStringConfig\":{\"values\":[{\"key\":\"paramA\",\"value\":\"valueA\"}]}},{\"field\":\"query-string\",\"queryStringConfig\":{\"values\":[{\"key\":\"paramB\",\"value\":\"valueB\"}]}}]",
			}
			if tf.Options.IPFamily == "framework.IPv6" {
				annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
				annotation["alb.ingress.kubernetes.io/target-type"] = "ip"
			}
			ing := ingBuilder.
				AddHTTPRoute("www.example.com", networking.HTTPIngressPath{Path: "/path1", PathType: &exact, Backend: ingRulePath1Backend}).
				AddHTTPRoute("www.example.com", networking.HTTPIngressPath{Path: "/path2", PathType: &exact, Backend: ingRulePath2Backend}).
				AddHTTPRoute("www.example.com", networking.HTTPIngressPath{Path: "/path3", PathType: &exact, Backend: ingRulePath3Backend}).
				AddHTTPRoute("www.example.com", networking.HTTPIngressPath{Path: "/path4", PathType: &exact, Backend: ingRulePath4Backend}).
				AddHTTPRoute("www.example.com", networking.HTTPIngressPath{Path: "/path5", PathType: &exact, Backend: ingRulePath5Backend}).
				AddHTTPRoute("www.example.com", networking.HTTPIngressPath{Path: "/path6", PathType: &exact, Backend: ingRulePath6Backend}).
				AddHTTPRoute("www.example.com", networking.HTTPIngressPath{Path: "/path7", PathType: &exact, Backend: ingRulePath7Backend}).
				WithAnnotations(annotation).Build(sandboxNS.Name, "ing")
			resStack := fixture.NewK8SResourceStack(tf, ing)
			err := resStack.Setup(ctx)
			Expect(err).NotTo(HaveOccurred())

			defer resStack.TearDown(ctx)

			lbARN, lbDNS := ExpectOneLBProvisionedForIngress(ctx, tf, ing)
			// test traffic
			ExpectLBDNSBeAvailable(ctx, tf, lbARN, lbDNS)
			httpExp := httpexpect.New(tf.LoggerReporter, fmt.Sprintf("http://%v", lbDNS))
			httpExp.GET("/path1").WithHost("www.example.com").Expect().
				Status(http.StatusOK).
				Body().Equal("Host is www.example.com OR anno.example.com")
			httpExp.GET("/path1").WithHost("anno.example.com").Expect().
				Status(http.StatusOK).
				Body().Equal("Host is www.example.com OR anno.example.com")
			httpExp.GET("/path1").WithHost("other.example.com").Expect().
				Status(http.StatusNotFound)

			httpExp.GET("/path2").WithHost("www.example.com").Expect().
				Status(http.StatusOK).
				Body().Equal("Path is /path2 OR /anno/path2")
			httpExp.GET("/anno/path2").WithHost("www.example.com").Expect().
				Status(http.StatusOK).
				Body().Equal("Path is /path2 OR /anno/path2")
			httpExp.GET("/other/path2").WithHost("www.example.com").Expect().
				Status(http.StatusNotFound)

			httpExp.GET("/path3").WithHost("www.example.com").WithHeader("HeaderName", "HeaderValue1").Expect().
				Status(http.StatusOK).
				Body().Equal("Http header HeaderName is HeaderValue1 OR HeaderValue2")
			httpExp.GET("/path3").WithHost("www.example.com").WithHeader("HeaderName", "HeaderValue2").Expect().
				Status(http.StatusOK).
				Body().Equal("Http header HeaderName is HeaderValue1 OR HeaderValue2")
			httpExp.GET("/path3").WithHost("www.example.com").WithHeader("HeaderName", "HeaderValue3").Expect().
				Status(http.StatusNotFound)
			httpExp.GET("/path3").WithHost("www.example.com").Expect().
				Status(http.StatusNotFound)

			httpExp.GET("/path4").WithHost("www.example.com").Expect().
				Status(http.StatusOK).
				Body().Equal("Http request method is GET OR HEAD")
			httpExp.HEAD("/path4").WithHost("www.example.com").Expect().
				Status(http.StatusOK)
			httpExp.POST("/path4").WithHost("www.example.com").Expect().
				Status(http.StatusNotFound)

			httpExp.GET("/path5").WithHost("www.example.com").WithQuery("paramA", "valueA1").Expect().
				Status(http.StatusOK).
				Body().Equal("Query string is paramA:valueA1 OR paramA:valueA2")
			httpExp.GET("/path5").WithHost("www.example.com").WithQuery("paramA", "valueA2").Expect().
				Status(http.StatusOK).
				Body().Equal("Query string is paramA:valueA1 OR paramA:valueA2")
			httpExp.GET("/path5").WithHost("www.example.com").WithQuery("paramA", "valueA3").Expect().
				Status(http.StatusNotFound)

			httpExp.GET("/path6").WithHost("www.example.com").Expect().
				Status(http.StatusNotFound)

			httpExp.GET("/path7").WithHost("www.example.com").
				WithHeader("HeaderName", "HeaderValue").
				WithQuery("paramA", "valueA").WithQuery("paramB", "valueB").Expect().
				Status(http.StatusOK).
				Body().Equal("multiple conditions applies")
			httpExp.GET("/path7").WithHost("www.example.com").
				WithHeader("HeaderName", "OtherHeaderValue").
				WithQuery("paramA", "valueA").WithQuery("paramB", "valueB").Expect().
				Status(http.StatusNotFound)
			httpExp.GET("/path7").WithHost("www.example.com").
				WithHeader("HeaderName", "HeaderValue").
				WithQuery("paramA", "valueB").WithQuery("paramB", "valueB").Expect().
				Status(http.StatusNotFound)
		})
	})

	Context("with `alb.ingress.kubernetes.io/ip-address-type` variant settings", func() {
		It("with 'alb.ingress.kubernetes.io/ip-address-type' annotation explicitly specified, one ALB shall be created and functional", func() {
			appBuilder := manifest.NewFixedResponseServiceBuilder()
			ingBuilder := manifest.NewIngressBuilder()
			dp, svc := appBuilder.Build(sandboxNS.Name, "app", tf.Options.TestImageRegistry)
			ingBackend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: svc.Name,
					Port: networking.ServiceBackendPort{
						Number: 80,
					},
				},
			}
			annotation := map[string]string{
				"kubernetes.io/ingress.class":               "alb",
				"alb.ingress.kubernetes.io/scheme":          "internet-facing",
				"alb.ingress.kubernetes.io/target-type":     "ip",
				"alb.ingress.kubernetes.io/ip-address-type": "ipv4",
			}

			if tf.Options.IPFamily == framework.IPv6 {
				// TODO: annotate to "dualstack-without-public-ipv4" for all regions once it's GA
				if tf.Options.AWSRegion == "us-west-2" {
					annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack-without-public-ipv4"
				} else {
					annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
				}
			}

			ing := ingBuilder.
				AddHTTPRoute("", networking.HTTPIngressPath{Path: "/path", PathType: &exact, Backend: ingBackend}).
				WithAnnotations(annotation).Build(sandboxNS.Name, "ing")
			resStack := fixture.NewK8SResourceStack(tf, dp, svc, ing)
			err := resStack.Setup(ctx)
			Expect(err).NotTo(HaveOccurred())

			defer resStack.TearDown(ctx)

			lbARN, lbDNS := ExpectOneLBProvisionedForIngress(ctx, tf, ing)

			// test traffic
			ExpectLBDNSBeAvailable(ctx, tf, lbARN, lbDNS)

			// TODO: update the traffic test for dualstack-without-public-ipv4 ALB
			//      as it may need additional setup compared to dualstack ALB
			if annotation["alb.ingress.kubernetes.io/ip-address-type"] != "dualstack-without-public-ipv4" {
				httpExp := httpexpect.New(tf.LoggerReporter, fmt.Sprintf("http://%v", lbDNS))
				httpExp.GET("/path").Expect().
					Status(http.StatusOK).
					Body().Equal("Hello World!")
			}
		})
	})

	Context("with `alb.ingress.kubernetes.io/listener-attributes.{Protocol}-{Port}` variant settings", func() {
		It("with 'alb.ingress.kubernetes.io/listener-attributes.{Protocol}-{Port}' annotation explicitly specified, one ALB shall be created and functional", func() {
			appBuilder := manifest.NewFixedResponseServiceBuilder()
			ingBuilder := manifest.NewIngressBuilder()
			dp, svc := appBuilder.Build(sandboxNS.Name, "app", tf.Options.TestImageRegistry)
			ingBackend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: svc.Name,
					Port: networking.ServiceBackendPort{
						Number: 80,
					},
				},
			}
			annotation := map[string]string{
				"kubernetes.io/ingress.class":                           "alb",
				"alb.ingress.kubernetes.io/scheme":                      "internet-facing",
				"alb.ingress.kubernetes.io/listen-ports":                `[{"HTTP": 80}]`,
				"alb.ingress.kubernetes.io/listener-attributes.HTTP-80": "routing.http.response.server.enabled=false",
			}
			if tf.Options.IPFamily == framework.IPv6 {
				annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
				annotation["alb.ingress.kubernetes.io/target-type"] = "ip"
			}
			ing := ingBuilder.
				AddHTTPRoute("", networking.HTTPIngressPath{Path: "/path", PathType: &exact, Backend: ingBackend}).
				WithAnnotations(annotation).Build(sandboxNS.Name, "ing")
			resStack := fixture.NewK8SResourceStack(tf, dp, svc, ing)
			err := resStack.Setup(ctx)
			Expect(err).NotTo(HaveOccurred())

			defer resStack.TearDown(ctx)

			lbARN, lbDNS := ExpectOneLBProvisionedForIngress(ctx, tf, ing)
			sdkListeners, err := tf.LBManager.GetLoadBalancerListeners(ctx, lbARN)

			Eventually(func() bool {
				return verifyListenerAttributes(ctx, tf, *sdkListeners[0].ListenerArn, map[string]string{
					"routing.http.response.server.enabled": "false",
				}) == nil
			}, utils.PollTimeoutShort, utils.PollIntervalMedium).Should(BeTrue())

			// test traffic
			ExpectLBDNSBeAvailable(ctx, tf, lbARN, lbDNS)
			httpExp := httpexpect.New(tf.LoggerReporter, fmt.Sprintf("http://%v", lbDNS))
			httpExp.GET("/path").Expect().
				Status(http.StatusOK).
				Body().Equal("Hello World!")
		})
	})

	Context("When created with managed alb with tags provided via annotations", func() {
		It("ALB will have correct tags", func() {
			appBuilder := manifest.NewFixedResponseServiceBuilder()
			ingBuilder := manifest.NewIngressBuilder()
			dp, svc := appBuilder.Build(sandboxNS.Name, "app", tf.Options.TestImageRegistry)
			ingBackend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: svc.Name,
					Port: networking.ServiceBackendPort{
						Number: 80,
					},
				},
			}
			annotation := map[string]string{
				"kubernetes.io/ingress.class":      "alb",
				"alb.ingress.kubernetes.io/scheme": "internet-facing",
				"alb.ingress.kubernetes.io/tags":   "k1=v1,k2=v2",
			}
			if tf.Options.IPFamily == framework.IPv6 {
				annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
				annotation["alb.ingress.kubernetes.io/target-type"] = "ip"
			}
			ing := ingBuilder.
				AddHTTPRoute("", networking.HTTPIngressPath{Path: "/path", PathType: &exact, Backend: ingBackend}).
				WithAnnotations(annotation).Build(sandboxNS.Name, "ing")
			resStack := fixture.NewK8SResourceStack(tf, dp, svc, ing)
			err := resStack.Setup(ctx)
			Expect(err).NotTo(HaveOccurred())

			defer resStack.TearDown(ctx)

			lbARN, _ := ExpectOneLBProvisionedForIngress(ctx, tf, ing)

			// Verify tags
			expectedTags := map[string]string{
				"k1": "v1",
				"k2": "v2",
			}
			// Verify tags using DescribeTags
			var tagDescriptions []elbv2types.TagDescription
			Eventually(func() (bool, error) {
				req := &elasticloadbalancingv2.DescribeTagsInput{
					ResourceArns: []string{lbARN},
				}
				resp, err := tf.Cloud.ELBV2().DescribeTagsWithContext(ctx, req)
				if err != nil {
					return false, err
				}
				if len(resp.TagDescriptions) > 0 {
					tagDescriptions = resp.TagDescriptions
					return true, nil
				}
				return false, nil
			}, utils.PollTimeoutShort, utils.PollIntervalMedium).Should(BeTrue())

			// At this point we should have exactly one TagDescription since we only queried one LB
			Expect(tagDescriptions).To(HaveLen(1), "Expected exactly one TagDescription")
			foundTags := 0
			for _, tag := range tagDescriptions[0].Tags {
				if val, ok := expectedTags[awssdk.ToString(tag.Key)]; ok && val == awssdk.ToString(tag.Value) {
					foundTags++
				}
			}
			Expect(foundTags).To(Equal(len(expectedTags)), "Not all expected tags were found on the ALB")
		})
	})

	Context("with frontend NLB enabled", func() {
		It("should create a frontend NLB and route traffic correctly", func() {
			appBuilder := manifest.NewFixedResponseServiceBuilder()
			ingBuilder := manifest.NewIngressBuilder()
			dp, svc := appBuilder.Build(sandboxNS.Name, "app", tf.Options.TestImageRegistry)
			ingBackend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: svc.Name,
					Port: networking.ServiceBackendPort{
						Number: 80,
					},
				},
			}
			annotation := map[string]string{
				"kubernetes.io/ingress.class":                             "alb",
				"alb.ingress.kubernetes.io/scheme":                        "internet-facing",
				"alb.ingress.kubernetes.io/listen-ports":                  `[{"HTTP": 80}]`,
				"alb.ingress.kubernetes.io/enable-frontend-nlb":           "true",
				"alb.ingress.kubernetes.io/frontend-nlb-healthcheck-path": "/path",
				"alb.ingress.kubernetes.io/frontend-nlb-scheme":           "internet-facing",
			}

			if tf.Options.IPFamily == framework.IPv6 {
				annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
				annotation["alb.ingress.kubernetes.io/target-type"] = "ip"
			}

			ing := ingBuilder.
				AddHTTPRoute("", networking.HTTPIngressPath{Path: "/path", PathType: &exact, Backend: ingBackend}).
				WithAnnotations(annotation).Build(sandboxNS.Name, "ing")
			resStack := fixture.NewK8SResourceStack(tf, dp, svc, ing)
			err := resStack.Setup(ctx)
			Expect(err).NotTo(HaveOccurred())

			defer resStack.TearDown(ctx)

			time.Sleep(6 * time.Minute) // Waiting 6 minutes for target registration and DNS propagation, and health check

			albARN, albDNS, nlbARN, nlbDNS := ExpectTwoLBProvisionedForIngress(ctx, tf, ing)

			// test alb traffic
			ExpectLBDNSBeAvailable(ctx, tf, albARN, albDNS)
			httpExp := httpexpect.New(tf.LoggerReporter, fmt.Sprintf("http://%v", albDNS))
			httpExp.GET("/path").Expect().
				Status(http.StatusOK).
				Body().Equal("Hello World!")

			// test nlb traffic
			ExpectLBDNSBeAvailable(ctx, tf, nlbARN, nlbDNS)
			nlbHttpExp := httpexpect.New(tf.LoggerReporter, fmt.Sprintf("http://%v", nlbDNS))
			nlbHttpExp.GET("/path").Expect().
				Status(http.StatusOK).
				Body().Equal("Hello World!")
		})
	})

	Context("with ALB listener rule priority reordering", func() {
		It("[rule-priority] adding a second ingress that sorts before the first triggers SetRulePriorities", func() {
			prefix := networking.PathTypePrefix

			By("creating IngressClassParams with a shared group")
			icpName := sandboxNS.Name + "-shared"
			scheme := elbv2api.LoadBalancerSchemeInternetFacing
			ipAddrType := elbv2api.IPAddressTypeIPV4
			if tf.Options.IPFamily == framework.IPv6 {
				ipAddrType = elbv2api.IPAddressTypeDualStack
			}
			icp := &elbv2api.IngressClassParams{
				ObjectMeta: metav1.ObjectMeta{Name: icpName},
				Spec: elbv2api.IngressClassParamsSpec{
					Group:         &elbv2api.IngressGroup{Name: sandboxNS.Name + "-group"},
					Scheme:        &scheme,
					IPAddressType: &ipAddrType,
				},
			}
			err := tf.K8sClient.Create(ctx, icp)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = tf.K8sClient.Delete(ctx, icp) }()

			By("creating IngressClass referencing IngressClassParams")
			apiGroup := "elbv2.k8s.aws"
			ingClass := &networking.IngressClass{
				ObjectMeta: metav1.ObjectMeta{Name: icpName},
				Spec: networking.IngressClassSpec{
					Controller: "ingress.k8s.aws/alb",
					Parameters: &networking.IngressClassParametersReference{
						APIGroup: &apiGroup,
						Kind:     "IngressClassParams",
						Name:     icpName,
					},
				},
			}
			err = tf.K8sClient.Create(ctx, ingClass)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = tf.K8sClient.Delete(ctx, ingClass) }()

			By("creating backend deployment and service")
			appBuilder := manifest.NewFixedResponseServiceBuilder()
			dp, svc := appBuilder.Build(sandboxNS.Name, "app", tf.Options.TestImageRegistry)
			resStack := fixture.NewK8SResourceStack(tf, dp, svc)
			err = resStack.Setup(ctx)
			Expect(err).NotTo(HaveOccurred())
			defer resStack.TearDown(ctx)

			ingBackend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: svc.Name,
					Port: networking.ServiceBackendPort{Number: 80},
				},
			}

			By("creating ingress 'ing-z' with path /z to establish ALB with rule at priority 1")
			ingZ := manifest.NewIngressBuilder().
				AddHTTPRoute("", networking.HTTPIngressPath{Path: "/z", PathType: &prefix, Backend: ingBackend}).
				WithIngressClassName(ingClass.Name).
				Build(sandboxNS.Name, "ing-z")
			err = tf.K8sClient.Create(ctx, ingZ)
			Expect(err).NotTo(HaveOccurred())

			lbARN1, _ := ExpectOneLBProvisionedForIngress(ctx, tf, ingZ)

			By("creating ingress 'ing-a' which sorts before 'ing-z' — forces rule reordering (triggers SetRulePriorities)")
			ingA := manifest.NewIngressBuilder().
				AddHTTPRoute("", networking.HTTPIngressPath{Path: "/a", PathType: &prefix, Backend: ingBackend}).
				WithIngressClassName(ingClass.Name).
				Build(sandboxNS.Name, "ing-a")
			err = tf.K8sClient.Create(ctx, ingA)
			Expect(err).NotTo(HaveOccurred())

			lbARN2, _ := ExpectOneLBProvisionedForIngress(ctx, tf, ingA)
			Expect(lbARN2).To(Equal(lbARN1), "both ingresses should share the same ALB via IngressGroup")

			By("checking for FailedDeployModel errors indicating permission gaps")
			eventList := &corev1.EventList{}
			err = tf.K8sClient.List(ctx, eventList, &client.ListOptions{Namespace: sandboxNS.Name})
			Expect(err).NotTo(HaveOccurred())
			var failedEvents []string
			for _, event := range eventList.Items {
				if event.Reason == "FailedDeployModel" {
					failedEvents = append(failedEvents, fmt.Sprintf("%s: %s", event.InvolvedObject.Name, event.Message))
				}
			}
			Expect(failedEvents).To(BeEmpty(), "expected no FailedDeployModel errors, got:\n%s", strings.Join(failedEvents, "\n"))

			By("cleaning up ingresses before IngressClass deletion")
			err = tf.K8sClient.Delete(ctx, ingA)
			Expect(err).NotTo(HaveOccurred())
			err = tf.K8sClient.Delete(ctx, ingZ)
			Expect(err).NotTo(HaveOccurred())
			err = tf.INGManager.WaitUntilIngressDeleted(ctx, ingA)
			Expect(err).NotTo(HaveOccurred())
			err = tf.INGManager.WaitUntilIngressDeleted(ctx, ingZ)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("with JWT validation pre-routing action", func() {
		It("with JWT validation annotation, one ALB shall be created and functional", func() {
			if len(tf.Options.CertificateARNs) == 0 {
				Skip("Skipping tests, certificates not specified")
			}

			// Setup a simple ingress
			appBuilder := manifest.NewFixedResponseServiceBuilder()
			ingBuilder := manifest.NewIngressBuilder()
			dp, svc := appBuilder.Build(sandboxNS.Name, "app", tf.Options.TestImageRegistry)
			ingBackend := networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: svc.Name,
					Port: networking.ServiceBackendPort{
						Number: 80,
					},
				},
			}
			ingClass := &networking.IngressClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: sandboxNS.Name,
				},
				Spec: networking.IngressClassSpec{
					Controller: "ingress.k8s.aws/alb",
				},
			}

			// Use annotations to setup HTTPS listener with JWT validation
			cert := strings.Split(tf.Options.CertificateARNs, ",")[0]
			annotation := map[string]string{
				"alb.ingress.kubernetes.io/scheme":          "internet-facing",
				"alb.ingress.kubernetes.io/target-type":     "ip",
				"alb.ingress.kubernetes.io/listen-ports":    "[{\"HTTPS\": 443}]",
				"alb.ingress.kubernetes.io/certificate-arn": cert,
				"alb.ingress.kubernetes.io/ssl-policy":      "ELBSecurityPolicy-TLS13-1-2-Res-2021-06",
				"alb.ingress.kubernetes.io/jwt-validation":  "{\"jwksEndpoint\":\"https://example-endpoint.com/path\",\"issuer\":\"https://example-issuer.com\",\"additionalClaims\":[{\"name\":\"admin\",\"format\":\"single-string\",\"values\":[\"true\"]},{\"name\":\"ver\",\"format\":\"string-array\",\"values\":[\"6\",\"19\"]},{\"name\":\"scope\",\"format\":\"space-separated-values\",\"values\":[\"read:api\",\"write\",\"email\"]}]}",
			}
			if tf.Options.IPFamily == "IPv6" {
				annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
			}

			// Construct the ingress
			ing := ingBuilder.
				AddHTTPRoute("", networking.HTTPIngressPath{Path: "/path", PathType: &exact, Backend: ingBackend}).
				WithIngressClassName(ingClass.Name).
				WithAnnotations(annotation).Build(sandboxNS.Name, "ing")

			// Deploy stack
			resStack := fixture.NewK8SResourceStack(tf, dp, svc, ingClass, ing)
			err := resStack.Setup(ctx)
			Expect(err).NotTo(HaveOccurred())
			defer resStack.TearDown(ctx)

			lbARN, lbDNS := ExpectOneLBProvisionedForIngress(ctx, tf, ing)

			By("verifying listener", func() {
				err := verifier.VerifyLoadBalancerListener(ctx, tf, lbARN, 443, &verifier.ListenerExpectation{
					ProtocolPort:          "HTTPS:443",
					DefaultCertificateARN: cert,
					SSLPolicy:             "ELBSecurityPolicy-TLS13-1-2-Res-2021-06",
				})
				Expect(err).NotTo(HaveOccurred())
			})

			By("verifying listener rules with jwt validation action", func() {
				err := verifier.VerifyLoadBalancerListenerRules(ctx, tf, lbARN, int32(443), []verifier.ListenerRuleExpectation{
					{
						Conditions: []elbv2types.RuleCondition{
							{
								Field: awssdk.String(string(elbv2model.RuleConditionFieldPathPattern)),
								PathPatternConfig: &elbv2types.PathPatternConditionConfig{
									Values: []string{"/path"},
								},
							},
						},
						Actions: []elbv2types.Action{
							{
								Type: elbv2types.ActionTypeEnum(elbv2model.ActionTypeJwtValidation),
								JwtValidationConfig: &elbv2types.JwtValidationActionConfig{
									JwksEndpoint: awssdk.String("https://example-endpoint.com/path"),
									Issuer:       awssdk.String("https://example-issuer.com"),
									AdditionalClaims: []elbv2types.JwtValidationActionAdditionalClaim{
										{
											Format: elbv2types.JwtValidationActionAdditionalClaimFormatEnumSingleString,
											Name:   awssdk.String("admin"),
											Values: []string{"true"},
										},
										{
											Format: elbv2types.JwtValidationActionAdditionalClaimFormatEnumStringArray,
											Name:   awssdk.String("ver"),
											Values: []string{"6", "19"},
										},
										{
											Format: elbv2types.JwtValidationActionAdditionalClaimFormatEnumSpaceSeparatedValues,
											Name:   awssdk.String("scope"),
											Values: []string{"read:api", "write", "email"},
										},
									},
								},
							},
							{
								Type: elbv2types.ActionTypeEnum(elbv2model.ActionTypeForward),
								ForwardConfig: &elbv2types.ForwardActionConfig{
									TargetGroups: []elbv2types.TargetGroupTuple{
										{
											TargetGroupArn: awssdk.String("arn:randomArn"),
											Weight:         awssdk.Int32(1),
										},
									},
								},
							},
						},
						Priority: 1,
					},
				})
				Expect(err).NotTo(HaveOccurred())
			})

			By("waiting until DNS name is available", func() {
				ExpectLBDNSBeAvailable(ctx, tf, lbARN, lbDNS)
			})
		})
	})

	Context("with `alb.ingress.kubernetes.io/mutual-authentication` variant settings", func() {
		const mtlsAnnotation = "alb.ingress.kubernetes.io/mutual-authentication"
		var (
			cert    string
			ingBack networking.IngressBackend
		)

		BeforeEach(func() {
			if strings.Contains(tf.Options.AWSRegion, "-iso-") || tf.Options.AWSRegion == "eusc-de-east-1" {
				Skip("Skipping test, ALB mutual authentication not supported in this region")
			}
			if tf.Options.CertificateARNs == "" {
				Skip("Skipping test, certificates ARNs not specified")
			}
			cert = strings.Split(tf.Options.CertificateARNs, ",")[0]
		})

		// deployMTLSIngress deploys an app and an HTTPS ingress carrying the given mutual authentication annotation value.
		deployMTLSIngress := func(mtlsConfig string) (func(), *networking.Ingress) {
			appBuilder := manifest.NewFixedResponseServiceBuilder()
			dp, svc := appBuilder.Build(sandboxNS.Name, "app", tf.Options.TestImageRegistry)
			ingBack = networking.IngressBackend{
				Service: &networking.IngressServiceBackend{
					Name: svc.Name,
					Port: networking.ServiceBackendPort{Number: 80},
				},
			}
			annotation := map[string]string{
				"kubernetes.io/ingress.class":               "alb",
				"alb.ingress.kubernetes.io/scheme":          "internet-facing",
				"alb.ingress.kubernetes.io/target-type":     "ip",
				"alb.ingress.kubernetes.io/listen-ports":    `[{"HTTPS": 443}]`,
				"alb.ingress.kubernetes.io/certificate-arn": cert,
				mtlsAnnotation: mtlsConfig,
			}
			if tf.Options.IPFamily == framework.IPv6 {
				annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
			}
			ing := manifest.NewIngressBuilder().
				AddHTTPRoute("", networking.HTTPIngressPath{Path: "/path", PathType: &exact, Backend: ingBack}).
				WithAnnotations(annotation).Build(sandboxNS.Name, "ing")
			resStack := fixture.NewK8SResourceStack(tf, dp, svc, ing)
			Expect(resStack.Setup(ctx)).To(Succeed())
			return func() { resStack.TearDown(ctx) }, ing
		}

		// getListenerMTLSMode returns the mutual authentication mode of the HTTPS:443 listener, "off" when unset.
		getListenerMTLSMode := func(lbARN string) (string, error) {
			listeners, err := tf.LBManager.GetLoadBalancerListeners(ctx, lbARN)
			if err != nil {
				return "", err
			}
			for _, ls := range listeners {
				if awssdk.ToInt32(ls.Port) != 443 {
					continue
				}
				if ls.MutualAuthentication == nil || ls.MutualAuthentication.Mode == nil {
					return string(elbv2model.MutualAuthenticationOffMode), nil
				}
				return awssdk.ToString(ls.MutualAuthentication.Mode), nil
			}
			return "", errors.New("listener on port 443 not found")
		}

		It("with mode 'off', one ALB shall be created with mutual authentication disabled", func() {
			teardown, ing := deployMTLSIngress(`[{"port":443,"mode":"off"}]`)
			defer teardown()

			lbARN, lbDNS := ExpectOneLBProvisionedForIngress(ctx, tf, ing)

			By("verifying listener has mutual authentication off", func() {
				err := verifier.VerifyLoadBalancerListener(ctx, tf, lbARN, 443, &verifier.ListenerExpectation{
					ProtocolPort:          "HTTPS:443",
					DefaultCertificateARN: cert,
					MutualAuthentication: &verifier.MutualAuthenticationExpectation{
						Mode: "off",
					},
				})
				Expect(err).NotTo(HaveOccurred())
			})

			By("waiting until DNS name is available", func() {
				ExpectLBDNSBeAvailable(ctx, tf, lbARN, lbDNS)
			})
		})

		It("with mode 'passthrough', one ALB shall be created with mutual authentication passthrough", func() {
			teardown, ing := deployMTLSIngress(`[{"port":443,"mode":"passthrough"}]`)
			defer teardown()

			lbARN, lbDNS := ExpectOneLBProvisionedForIngress(ctx, tf, ing)

			By("verifying listener has mutual authentication passthrough", func() {
				err := verifier.VerifyLoadBalancerListener(ctx, tf, lbARN, 443, &verifier.ListenerExpectation{
					ProtocolPort:          "HTTPS:443",
					DefaultCertificateARN: cert,
					MutualAuthentication: &verifier.MutualAuthenticationExpectation{
						Mode: "passthrough",
					},
				})
				Expect(err).NotTo(HaveOccurred())
			})

			By("waiting until DNS name is available", func() {
				ExpectLBDNSBeAvailable(ctx, tf, lbARN, lbDNS)
			})
		})

		It("with mode 'verify' and a trust store, one ALB shall be created with mutual authentication verify", func() {
			if tf.Options.TrustStoreArnOrName == "" {
				Skip("Skipping test, trustStoreARN not set")
			}
			teardown, ing := deployMTLSIngress(fmt.Sprintf(
				`[{"port":443,"mode":"verify","trustStore":"%s","advertiseTrustStoreCaNames":"on","ignoreClientCertificateExpiry":true}]`,
				tf.Options.TrustStoreArnOrName))
			defer teardown()

			lbARN, lbDNS := ExpectOneLBProvisionedForIngress(ctx, tf, ing)

			By("verifying listener has mutual authentication verify", func() {
				err := verifier.VerifyLoadBalancerListener(ctx, tf, lbARN, 443, &verifier.ListenerExpectation{
					ProtocolPort:          "HTTPS:443",
					DefaultCertificateARN: cert,
					MutualAuthentication: &verifier.MutualAuthenticationExpectation{
						Mode:                          "verify",
						TrustStoreArnOrName:           tf.Options.TrustStoreArnOrName,
						AdvertiseTrustStoreCaNames:    "on",
						IgnoreClientCertificateExpiry: true,
					},
				})
				Expect(err).NotTo(HaveOccurred())
			})

			By("waiting until DNS name is available", func() {
				ExpectLBDNSBeAvailable(ctx, tf, lbARN, lbDNS)
			})
		})

		It("changing the annotation from 'verify' to 'off' shall turn mutual authentication off on the existing ALB", func() {
			if tf.Options.TrustStoreArnOrName == "" {
				Skip("Skipping test, trust store ARN not set")
			}
			teardown, ing := deployMTLSIngress(fmt.Sprintf(
				`[{"port":443,"mode":"verify","trustStore":"%s"}]`, tf.Options.TrustStoreArnOrName))
			defer teardown()

			lbARN, _ := ExpectOneLBProvisionedForIngress(ctx, tf, ing)

			By("verifying listener starts in verify mode", func() {
				Eventually(func() (string, error) {
					return getListenerMTLSMode(lbARN)
				}, utils.PollTimeoutShort, utils.PollIntervalMedium).Should(Equal("verify"))
			})

			By("updating the annotation to mode 'off'", func() {
				Eventually(func() error {
					if err := tf.K8sClient.Get(ctx, k8s.NamespacedName(ing), ing); err != nil {
						return err
					}
					ing.Annotations[mtlsAnnotation] = `[{"port":443,"mode":"off"}]`
					return tf.K8sClient.Update(ctx, ing)
				}, utils.PollTimeoutShort, utils.PollIntervalShort).Should(Succeed())
			})

			By("verifying listener mutual authentication is turned off", func() {
				Eventually(func() (string, error) {
					return getListenerMTLSMode(lbARN)
				}, utils.IngressReconcileTimeout, utils.PollIntervalMedium).Should(Equal("off"))
			})
		})
	})
})

// ExpectOneLBProvisionedForIngress expects one LoadBalancer provisioned for Ingress.
func ExpectOneLBProvisionedForIngress(ctx context.Context, tf *framework.Framework, ing *networking.Ingress) (lbARN string, lbDNS string) {
	Eventually(func(g Gomega) {
		err := tf.K8sClient.Get(ctx, k8s.NamespacedName(ing), ing)
		g.Expect(err).NotTo(HaveOccurred())
		lbDNS = FindIngressDNSName(ing)
		g.Expect(lbDNS).ShouldNot(BeEmpty())
	}, utils.CertReconcileTimeout, utils.PollIntervalShort).Should(Succeed())
	tf.Logger.Info("ingress DNS populated", "dnsName", lbDNS)

	var err error
	lbARN, err = tf.LBManager.FindLoadBalancerByDNSName(ctx, lbDNS)
	Expect(err).ShouldNot(HaveOccurred())
	tf.Logger.Info("ALB provisioned", "arn", lbARN)
	return lbARN, lbDNS
}

// ExpectTwoLBProvisionedForIngress expects one ALB and one frontend NLB provisioned for the Ingress.
func ExpectTwoLBProvisionedForIngress(ctx context.Context, tf *framework.Framework, ing *networking.Ingress) (albARN string, albDNS string, nlbARN string, nlbDNS string) {
	// Verify ALB is provisioned
	Eventually(func(g Gomega) {
		err := tf.K8sClient.Get(ctx, k8s.NamespacedName(ing), ing)
		g.Expect(err).NotTo(HaveOccurred())
		albDNS, nlbDNS = shared_utils.FindIngressTwoDNSName(ing)
		g.Expect(albDNS).ShouldNot(BeEmpty())
		g.Expect(nlbDNS).ShouldNot(BeEmpty())
	}, utils.IngressReconcileTimeout, utils.PollIntervalShort).Should(Succeed())
	tf.Logger.Info("ingress DNS populated", "dnsName", albDNS)
	tf.Logger.Info("ingress DNS populated", "dnsName", nlbDNS)

	var err error
	albARN, err = tf.LBManager.FindLoadBalancerByDNSName(ctx, albDNS)
	Expect(err).ShouldNot(HaveOccurred())
	tf.Logger.Info("ALB provisioned", "arn", albARN)

	nlbARN, err = tf.LBManager.FindLoadBalancerByDNSName(ctx, nlbDNS)
	Expect(err).ShouldNot(HaveOccurred())
	tf.Logger.Info("NLB provisioned", "arn", nlbARN)
	return albARN, albDNS, nlbARN, nlbDNS
}

// ExpectNoLBProvisionedForIngress expects no LoadBalancer provisioned for Ingress.
func ExpectNoLBProvisionedForIngress(ctx context.Context, tf *framework.Framework, ing *networking.Ingress) {
	Consistently(func(g Gomega) {
		err := tf.K8sClient.Get(ctx, k8s.NamespacedName(ing), ing)
		g.Expect(err).NotTo(HaveOccurred())
		lbDNS := FindIngressDNSName(ing)
		g.Expect(lbDNS).Should(BeEmpty())
	}, utils.IngressReconcileTimeout, utils.PollIntervalShort).Should(Succeed())
}

func ExpectLBDNSBeAvailable(ctx context.Context, tf *framework.Framework, lbARN string, lbDNS string) {
	ctx, cancel := context.WithTimeout(ctx, tf.Options.DNSTimeout)
	defer cancel()

	tf.Logger.Info("wait loadBalancer becomes available", "arn", lbARN)
	err := tf.LBManager.WaitUntilLoadBalancerAvailable(ctx, lbARN)
	Expect(err).NotTo(HaveOccurred())
	tf.Logger.Info("loadBalancer becomes available", "arn", lbARN)

	tf.Logger.Info("wait dns becomes available", "dns", lbDNS)
	err = utils.WaitUntilDNSNameAvailable(ctx, lbDNS)
	Expect(err).NotTo(HaveOccurred())
	tf.Logger.Info("dns becomes available", "dns", lbDNS)
}

func verifyListenerAttributes(ctx context.Context, f *framework.Framework, lsARN string, expectedAttrs map[string]string) error {
	lsAttrs, err := f.LBManager.GetListenerAttributes(ctx, lsARN)
	Expect(err).NotTo(HaveOccurred())
	for _, attr := range lsAttrs {
		if val, ok := expectedAttrs[awssdk.ToString(attr.Key)]; ok && val != awssdk.ToString(attr.Value) {
			return errors.Errorf("Attribute %v, expected %v, actual %v", awssdk.ToString(attr.Key), val, awssdk.ToString(attr.Value))
		}
	}
	return nil
}
