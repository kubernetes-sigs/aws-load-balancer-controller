package ingress

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/service/acm/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/fixture"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/manifest"
	awsresources "sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/resources/aws"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/utils"
)

// resourceStack is what fixture.NewK8SResourceStack returns (its type is unexported).
type resourceStack interface {
	Setup(ctx context.Context) error
	TearDown(ctx context.Context) error
}

// These tests need the controller installed with certManagement.crossAccountDNSValidationsMap for the
// cross-account domain (the suite does this when --controller-image and the three cross-account flags are set).
// The controller caches hosted zones for 5 minutes, so the zones must exist before the controller starts.
var _ = Describe("certificate management cross-account ingress tests", func() {
	var (
		ctx       context.Context
		sandboxNS *corev1.Namespace
		// validation records in the DNS account, for the hosts of this test
		dnsAccountRecords awsresources.ValidationRecordManager
		// validation records in the test account, for the hosts of this test
		ownAccountRecords awsresources.ValidationRecordManager
		// hosts used by the test, their records are removed from the DNS account in AfterEach
		hosts []string
	)

	exact := networking.PathTypeExact

	BeforeEach(func() {
		ctx = context.Background()
		hosts = nil

		if !tf.Options.EnableCertMgmtTests {
			Skip("Skipping certificate management tests (not enabled)")
		}
		if !tf.Options.CrossAccountEnabled() {
			Skip("Skipping cross-account cert mgmt tests (--cross-account-validation-domain and --cross-account-role-arn are required)")
		}

		By("build route53 clients", func() {
			dnsRoute53, err := tf.Cloud.GetAssumedRoleRoute53(ctx, tf.Options.CrossAccountRoleArn, tf.Options.CrossAccountExternalID)
			Expect(err).NotTo(HaveOccurred())
			dnsAccountRecords = awsresources.NewValidationRecordManager(dnsRoute53)
			ownAccountRecords = awsresources.NewValidationRecordManager(tf.Cloud.Route53())
		})

		By("setup sandbox namespace", func() {
			ns, err := tf.NSManager.AllocateNamespace(ctx, "aws-lb-e2e-cert-xacct")
			Expect(err).NotTo(HaveOccurred())
			tf.Logger.Info("allocated namespace", "name", ns.Name)
			sandboxNS = ns
		})
	})

	AfterEach(func() {
		// remove what the controller left behind, so a failed test does not block the next run
		for _, host := range hosts {
			if dnsAccountRecords == nil {
				break
			}
			err := dnsAccountRecords.DeleteValidationRecords(ctx, host)
			if err != nil {
				tf.Logger.Info("failed to clean validation records in DNS account", "host", host, "error", err.Error())
			}
		}
		if sandboxNS != nil {
			By("teardown sandbox namespace", func() {
				err := tf.K8sClient.Delete(ctx, sandboxNS)
				Expect(err).Should(SatisfyAny(BeNil(), Satisfy(apierrs.IsNotFound)))
				err = tf.NSManager.WaitUntilNamespaceDeleted(ctx, sandboxNS)
				Expect(err).NotTo(HaveOccurred())
			})
		}
	})

	// buildStack builds a fixed response app behind an Ingress with create-acm-cert and the extra annotations.
	buildStack := func(host string, extraAnnotations map[string]string) (*networking.Ingress, resourceStack) {
		appBuilder := manifest.NewFixedResponseServiceBuilder()
		ingBuilder := manifest.NewIngressBuilder()
		dp, svc := appBuilder.Build(sandboxNS.Name, "app", tf.Options.TestImageRegistry)
		ingBackend := networking.IngressBackend{
			Service: &networking.IngressServiceBackend{
				Name: svc.Name,
				Port: networking.ServiceBackendPort{Number: 80},
			},
		}
		ingClass := &networking.IngressClass{
			ObjectMeta: metav1.ObjectMeta{Name: sandboxNS.Name},
			Spec:       networking.IngressClassSpec{Controller: "ingress.k8s.aws/alb"},
		}
		annotation := map[string]string{
			"alb.ingress.kubernetes.io/scheme":          "internet-facing",
			"alb.ingress.kubernetes.io/target-type":     "ip",
			"alb.ingress.kubernetes.io/listen-ports":    `[{"HTTP": 80}, {"HTTPS": 443}]`,
			"alb.ingress.kubernetes.io/create-acm-cert": "true",
		}
		if tf.Options.IPFamily == framework.IPv6 {
			annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
		}
		for k, v := range extraAnnotations {
			annotation[k] = v
		}
		ing := ingBuilder.
			AddHTTPRoute(host, networking.HTTPIngressPath{Path: "/path", PathType: &exact, Backend: ingBackend}).
			WithIngressClassName(ingClass.Name).
			WithAnnotations(annotation).Build(sandboxNS.Name, "ing")
		return ing, fixture.NewK8SResourceStack(tf, dp, svc, ingClass, ing)
	}

	// expectNoRecords expects no validation CNAME for the host. A missing public zone also counts as none.
	expectNoRecords := func(m awsresources.ValidationRecordManager, host string) {
		records, err := m.ListValidationRecords(ctx, host)
		if err != nil {
			Expect(err.Error()).To(ContainSubstring("no public Route 53 hosted zone found"))
			return
		}
		Expect(records).To(BeEmpty())
	}

	Context("using amazon issued certificates", func() {
		It("creates the validation record in the DNS account and removes it on delete", func() {
			host := fmt.Sprintf("%s.%s", utils.RandomDNS1123Label(8), tf.Options.CrossAccountValidationDomain)
			hosts = append(hosts, host)

			ing, resStack := buildStack(host, map[string]string{
				"alb.ingress.kubernetes.io/create-acm-cert-use-cross-account-zones": "true",
			})
			tornDown := false
			defer func() {
				if !tornDown {
					resStack.TearDown(ctx)
				}
			}()
			Expect(resStack.Setup(ctx)).To(Succeed())

			certARN, _ := ExpectOneCertProvisionedForIngress(ctx, tf, ing)
			ExpectOneLBProvisionedForIngress(ctx, tf, ing)
			ExpectCertToBeInStatus(ctx, certARN, types.CertificateStatusIssued)
			ExpectCertToBeInUse(ctx, certARN)

			records, err := dnsAccountRecords.ListValidationRecords(ctx, host)
			Expect(err).NotTo(HaveOccurred())
			Expect(records).To(HaveLen(1))
			expectNoRecords(ownAccountRecords, host)

			Expect(resStack.TearDown(ctx)).To(Succeed())
			tornDown = true
			Eventually(func(g Gomega) {
				records, err := dnsAccountRecords.ListValidationRecords(ctx, host)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(records).To(BeEmpty())
			}, utils.CertReconcileTimeout, utils.PollIntervalMedium).Should(Succeed())
			Eventually(func(g Gomega) {
				// DescribeCertificate returns ResourceNotFoundException once the certificate is deleted
				_, err := tf.CertManager.GetCertificateDetail(ctx, certARN)
				var notFound *types.ResourceNotFoundException
				g.Expect(errors.As(err, &notFound)).To(BeTrue(), "expected ResourceNotFoundException, got: %v", err)
			}, utils.CertReconcileTimeout, utils.PollIntervalMedium).Should(Succeed())
		})

		It("keeps the validation record in the own account when the annotation is off", func() {
			if tf.Options.Route53ValidationDomain == "" {
				Skip("Skipping annotation off test (no --route53-validation-domain provided)")
			}
			host := fmt.Sprintf("%s.%s", utils.RandomDNS1123Label(8), tf.Options.Route53ValidationDomain)
			hosts = append(hosts, host)

			ing, resStack := buildStack(host, nil)
			defer resStack.TearDown(ctx)
			Expect(resStack.Setup(ctx)).To(Succeed())

			certARN, _ := ExpectOneCertProvisionedForIngress(ctx, tf, ing)
			ExpectCertToBeInStatus(ctx, certARN, types.CertificateStatusIssued)

			records, err := ownAccountRecords.ListValidationRecords(ctx, host)
			Expect(err).NotTo(HaveOccurred())
			Expect(records).To(HaveLen(1))
			expectNoRecords(dnsAccountRecords, host)
		})
	})
})
