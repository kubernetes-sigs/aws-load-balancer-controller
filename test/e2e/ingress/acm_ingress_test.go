package ingress

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/acm/types"
	. "github.com/onsi/ginkgo/v2"

	. "github.com/onsi/gomega"
	apierrs "k8s.io/apimachinery/pkg/api/errors"

	networking "k8s.io/api/networking/v1"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/deploy/tracking"

	"github.com/gavv/httpexpect/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/k8s"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/fixture"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/manifest"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/utils"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/verifier"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("certificate management ingress tests", func() {
	var (
		ctx context.Context
		// sandbox namespace
		sandboxNS *corev1.Namespace
	)

	exact := networking.PathTypeExact

	BeforeEach(func() {
		ctx = context.Background()

		if !tf.Options.EnableCertMgmtTests {
			Skip("Skipping certificiate management tests (not enabled)")
		}

		By("setup sandbox namespace", func() {
			tf.Logger.Info("allocating namespace")
			ns, err := tf.NSManager.AllocateNamespace(ctx, "aws-lb-e2e-cert-mgmt")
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

	Context("using amazon issued certificates", func() {
		BeforeEach(func() {
			if tf.Options.Route53ValidationDomain == "" {
				Skip("Skipping cert mgmt tests with amazon issued CA (no Route53 domain provided)")
			}
		})

		It("basic ingress", func() {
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
				"alb.ingress.kubernetes.io/scheme":          "internet-facing",
				"alb.ingress.kubernetes.io/target-type":     "ip",
				"alb.ingress.kubernetes.io/listen-ports":    `[{"HTTP": 80}, {"HTTPS": 443}]`,
				"alb.ingress.kubernetes.io/create-acm-cert": "true",
			}

			if tf.Options.IPFamily == framework.IPv6 {
				annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
			}

			ing := ingBuilder.
				AddHTTPRoute(tf.Options.Route53ValidationDomain, networking.HTTPIngressPath{Path: "/path", PathType: &exact, Backend: ingBackend}).
				WithIngressClassName(ingClass.Name).
				WithAnnotations(annotation).Build(sandboxNS.Name, "ing")
			resStack := fixture.NewK8SResourceStack(tf, dp, svc, ingClass, ing)
			err := resStack.Setup(ctx)
			Expect(err).NotTo(HaveOccurred())

			defer resStack.TearDown(ctx)

			certARN, _ := ExpectOneCertProvisionedForIngress(ctx, tf, ing)
			ExpectCertTypeToBe(ctx, certARN, types.CertificateTypeAmazonIssued)
			ExpectCertKeyAlgorithmToBe(ctx, certARN, types.KeyAlgorithmRsa2048)
			lbARN, lbDNS := ExpectOneLBProvisionedForIngress(ctx, tf, ing)
			ExpectCertToBeInStatus(ctx, certARN, types.CertificateStatusIssued)
			ExpectCertToBeInUse(ctx, certARN)

			// test traffic (http)
			ExpectLBDNSBeAvailable(ctx, tf, lbARN, lbDNS)
			httpsExp := httpexpect.WithConfig(httpexpect.Config{
				Reporter: tf.LoggerReporter,
				Client: &http.Client{
					Transport: &http.Transport{
						TLSClientConfig: &tls.Config{
							// accept any certificate; for testing only! (the dns name of the LB doesn't match the domain we issued a cert for)
							InsecureSkipVerify: true,
						},
					},
				},
				BaseURL: fmt.Sprintf("https://%s", lbDNS),
			})
			httpsExp.GET("/path").WithHeader("Host", tf.Options.Route53ValidationDomain).Expect().
				Status(http.StatusOK).Body().Equal("Hello World!")
		})

		It("ingress fronted by a wildcard host", func() {
			// Hosts are a sorted set and '*' sorts ahead of alphanumerics, so the wildcard
			// host becomes the cert DomainName. The DomainName feeds the resourceID tag value,
			// which ACM rejects '*' in, so the '*' must be sanitized out of the resourceID
			// (not the DomainName) for provisioning to succeed.
			wildcardHost := fmt.Sprintf("*.%s", tf.Options.Route53ValidationDomain)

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
				"alb.ingress.kubernetes.io/scheme":          "internet-facing",
				"alb.ingress.kubernetes.io/target-type":     "ip",
				"alb.ingress.kubernetes.io/listen-ports":    `[{"HTTP": 80}, {"HTTPS": 443}]`,
				"alb.ingress.kubernetes.io/create-acm-cert": "true",
			}

			if tf.Options.IPFamily == framework.IPv6 {
				annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
			}

			ing := ingBuilder.
				AddHTTPRoute(wildcardHost, networking.HTTPIngressPath{Path: "/path", PathType: &exact, Backend: ingBackend}).
				AddHTTPRoute(tf.Options.Route53ValidationDomain, networking.HTTPIngressPath{Path: "/path", PathType: &exact, Backend: ingBackend}).
				WithIngressClassName(ingClass.Name).
				WithAnnotations(annotation).Build(sandboxNS.Name, "ing")
			resStack := fixture.NewK8SResourceStack(tf, dp, svc, ingClass, ing)
			err := resStack.Setup(ctx)
			Expect(err).NotTo(HaveOccurred())

			defer resStack.TearDown(ctx)

			certARN, _ := ExpectOneCertProvisionedForIngress(ctx, tf, ing)
			ExpectCertTypeToBe(ctx, certARN, types.CertificateTypeAmazonIssued)
			ExpectCertDomainNameToBe(ctx, certARN, wildcardHost)
			lbARN, lbDNS := ExpectOneLBProvisionedForIngress(ctx, tf, ing)
			ExpectCertToBeInStatus(ctx, certARN, types.CertificateStatusIssued)
			ExpectCertToBeInUse(ctx, certARN)

			// test traffic (https)
			ExpectLBDNSBeAvailable(ctx, tf, lbARN, lbDNS)
			httpsExp := httpexpect.WithConfig(httpexpect.Config{
				Reporter: tf.LoggerReporter,
				Client: &http.Client{
					Transport: &http.Transport{
						TLSClientConfig: &tls.Config{
							// accept any certificate; for testing only! (the dns name of the LB doesn't match the domain we issued a cert for)
							InsecureSkipVerify: true,
						},
					},
				},
				BaseURL: fmt.Sprintf("https://%s", lbDNS),
			})
			httpsExp.GET("/path").WithHeader("Host", tf.Options.Route53ValidationDomain).Expect().
				Status(http.StatusOK).Body().Equal("Hello World!")
		})
	})

	Context("using PCA issued certificate", func() {
		BeforeEach(func() {
			if tf.Options.PCAARN == "" {
				Skip("Skipping cert mgmt tests with private CA (no PCA ARN provided)")
			}
		})

		It("basic ingress", func() {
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
				"alb.ingress.kubernetes.io/scheme":          "internet-facing",
				"alb.ingress.kubernetes.io/target-type":     "ip",
				"alb.ingress.kubernetes.io/listen-ports":    `[{"HTTP": 80}, {"HTTPS": 443}]`,
				"alb.ingress.kubernetes.io/create-acm-cert": "true",
				"alb.ingress.kubernetes.io/acm-pca-arn":     tf.Options.PCAARN,
			}

			if tf.Options.IPFamily == framework.IPv6 {
				annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
			}

			ing := ingBuilder.
				AddHTTPRoute("example.com", networking.HTTPIngressPath{Path: "/path", PathType: &exact, Backend: ingBackend}).
				WithIngressClassName(ingClass.Name).
				WithAnnotations(annotation).Build(sandboxNS.Name, "ing")
			resStack := fixture.NewK8SResourceStack(tf, dp, svc, ingClass, ing)
			err := resStack.Setup(ctx)
			Expect(err).NotTo(HaveOccurred())

			defer resStack.TearDown(ctx)

			certARN, _ := ExpectOneCertProvisionedForIngress(ctx, tf, ing)
			ExpectCertTypeToBe(ctx, certARN, types.CertificateTypePrivate)
			ExpectCertKeyAlgorithmToBe(ctx, certARN, types.KeyAlgorithmRsa2048)
			lbARN, lbDNS := ExpectOneLBProvisionedForIngress(ctx, tf, ing)
			ExpectCertToBeInStatus(ctx, certARN, types.CertificateStatusIssued)
			ExpectCertToBeInUse(ctx, certARN)

			// test traffic (http)
			ExpectLBDNSBeAvailable(ctx, tf, lbARN, lbDNS)
			httpsExp := httpexpect.WithConfig(httpexpect.Config{
				Reporter: tf.LoggerReporter,
				Client: &http.Client{
					Transport: &http.Transport{
						TLSClientConfig: &tls.Config{
							// accept any certificate; for testing only! (the dns name of the LB doesn't match the domain we issued a cert for)
							InsecureSkipVerify: true,
						},
					},
				},
				BaseURL: fmt.Sprintf("https://%s", lbDNS),
			})
			httpsExp.GET("/path").WithHeader("Host", "example.com").Expect().
				Status(http.StatusOK).Body().Equal("Hello World!")
		})
	})

	Context("using different key algorithms", func() {
		skipWithoutRoute53Domain := func() {
			if tf.Options.Route53ValidationDomain == "" {
				Skip("Skipping cert mgmt tests with amazon issued CA (no Route53 domain provided)")
			}
		}
		skipWithoutPCA := func() {
			if tf.Options.PCAARN == "" {
				Skip("Skipping cert mgmt tests with private CA (no PCA ARN provided)")
			}
		}

		// deploys one ingress per certificate and verifies each gets a certificate with the requested key algorithm.
		// the ingresses form an explicit group if groupName is set, otherwise each one is its own implicit group.
		testKeyAlgorithms := func(groupName string, certs []keyAlgorithmTestCert) {
			dp, svc := manifest.NewFixedResponseServiceBuilder().Build(sandboxNS.Name, "app", tf.Options.TestImageRegistry)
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

			objs := []client.Object{dp, svc, ingClass}
			var ings []*networking.Ingress
			for i, cert := range certs {
				annotation := map[string]string{
					"alb.ingress.kubernetes.io/scheme":            "internet-facing",
					"alb.ingress.kubernetes.io/target-type":       "ip",
					"alb.ingress.kubernetes.io/listen-ports":      `[{"HTTP": 80}, {"HTTPS": 443}]`,
					"alb.ingress.kubernetes.io/create-acm-cert":   "true",
					"alb.ingress.kubernetes.io/acm-key-algorithm": string(cert.keyAlgorithm),
				}
				domain := tf.Options.Route53ValidationDomain
				if cert.certType == types.CertificateTypePrivate {
					domain = "example.com"
					annotation["alb.ingress.kubernetes.io/acm-pca-arn"] = tf.Options.PCAARN
				}
				if groupName != "" {
					annotation[groupNameAnnotation] = groupName
				}
				if tf.Options.IPFamily == framework.IPv6 {
					annotation["alb.ingress.kubernetes.io/ip-address-type"] = "dualstack"
				}

				// ACM reuses the validation record for certificates of the same domain, so use a unique host per certificate
				// to not interfere with tests running in parallel. Kept short as ACM limits the DomainName to 64 characters.
				host := fmt.Sprintf("%s-%d.%s", string(sandboxNS.UID)[:8], i, domain)
				ing := manifest.NewIngressBuilder().
					AddHTTPRoute(host, networking.HTTPIngressPath{Path: "/path", PathType: &exact, Backend: ingBackend}).
					WithIngressClassName(ingClass.Name).
					WithAnnotations(annotation).Build(sandboxNS.Name, fmt.Sprintf("ing-%d", i))
				ings = append(ings, ing)
				objs = append(objs, ing)
			}

			resStack := fixture.NewK8SResourceStack(tf, objs...)
			defer resStack.TearDown(ctx)
			err := resStack.Setup(ctx)
			Expect(err).NotTo(HaveOccurred())

			var lbARN string
			certARNs := make([]string, 0, len(certs))
			for i, cert := range certs {
				certARN, hosts := ExpectOneCertProvisionedForIngress(ctx, tf, ings[i])
				Expect(certARNs).NotTo(ContainElement(certARN))
				certARNs = append(certARNs, certARN)
				ExpectCertTypeToBe(ctx, certARN, cert.certType)
				ExpectCertKeyAlgorithmToBe(ctx, certARN, cert.keyAlgorithm)
				ExpectCertToBeInStatus(ctx, certARN, types.CertificateStatusIssued)

				ingLBARN, lbDNS := ExpectOneLBProvisionedForIngress(ctx, tf, ings[i])
				if groupName != "" && i > 0 {
					Expect(ingLBARN).To(Equal(lbARN), "ingresses of an explicit group should share one ALB")
				}
				lbARN = ingLBARN
				ExpectCertToBeInUse(ctx, certARN)

				ExpectLBDNSBeAvailable(ctx, tf, lbARN, lbDNS)
				ExpectHTTPSServedWithKeyAlgorithm(ctx, lbDNS, hosts[0], "/path", cert.keyAlgorithm)
			}
			ExpectCertsToBeKeptAfterReconcile(ctx, ings[0], lbARN, certARNs)
		}

		DescribeTable("implicit group with amazon issued certificate", func(keyAlgorithm types.KeyAlgorithm) {
			skipWithoutRoute53Domain()
			testKeyAlgorithms("", []keyAlgorithmTestCert{{types.CertificateTypeAmazonIssued, keyAlgorithm}})
		},
			Entry("RSA_2048", types.KeyAlgorithmRsa2048),
			Entry("EC_prime256v1", types.KeyAlgorithmEcPrime256v1),
			Entry("EC_secp384r1", types.KeyAlgorithmEcSecp384r1),
		)

		DescribeTable("implicit group with private certificate", func(keyAlgorithm types.KeyAlgorithm) {
			skipWithoutPCA()
			if !slices.Contains(pcaKeyAlgorithms(), keyAlgorithm) {
				Skip(fmt.Sprintf("Skipping %s (not in pca-key-algorithms)", keyAlgorithm))
			}
			testKeyAlgorithms("", []keyAlgorithmTestCert{{types.CertificateTypePrivate, keyAlgorithm}})
		},
			Entry("RSA_2048", types.KeyAlgorithmRsa2048),
			Entry("EC_prime256v1", types.KeyAlgorithmEcPrime256v1),
			Entry("EC_secp384r1", types.KeyAlgorithmEcSecp384r1),
		)

		It("explicit group with amazon issued certificates", func() {
			skipWithoutRoute53Domain()
			testKeyAlgorithms(sandboxNS.Name, []keyAlgorithmTestCert{
				{types.CertificateTypeAmazonIssued, types.KeyAlgorithmRsa2048},
				{types.CertificateTypeAmazonIssued, types.KeyAlgorithmEcPrime256v1},
				{types.CertificateTypeAmazonIssued, types.KeyAlgorithmEcSecp384r1},
			})
		})

		It("explicit group with private certificates", func() {
			skipWithoutPCA()
			var certs []keyAlgorithmTestCert
			for _, keyAlgorithm := range pcaKeyAlgorithms() {
				certs = append(certs, keyAlgorithmTestCert{types.CertificateTypePrivate, keyAlgorithm})
			}
			if len(certs) < 2 {
				Skip("Skipping explicit group with private certificates (needs at least two pca-key-algorithms)")
			}
			testKeyAlgorithms(sandboxNS.Name, certs)
		})

		It("explicit group mixing amazon issued and private certificates", func() {
			skipWithoutRoute53Domain()
			skipWithoutPCA()
			keyAlgorithms := pcaKeyAlgorithms()
			Expect(keyAlgorithms).NotTo(BeEmpty())
			// prefer different key algorithms for the two certificate types
			amazonIssuedKeyAlgorithm := types.KeyAlgorithmEcPrime256v1
			if keyAlgorithms[0] == amazonIssuedKeyAlgorithm {
				amazonIssuedKeyAlgorithm = types.KeyAlgorithmRsa2048
			}
			testKeyAlgorithms(sandboxNS.Name, []keyAlgorithmTestCert{
				{types.CertificateTypeAmazonIssued, amazonIssuedKeyAlgorithm},
				{types.CertificateTypePrivate, keyAlgorithms[0]},
			})
		})
	})
})

const groupNameAnnotation = "alb.ingress.kubernetes.io/group.name"

// keyAlgorithmTestCert is a certificate to be requested by the key algorithm tests
type keyAlgorithmTestCert struct {
	certType     types.CertificateType
	keyAlgorithm types.KeyAlgorithm
}

// pcaKeyAlgorithms returns the key algorithms to test for private certificates
func pcaKeyAlgorithms() []types.KeyAlgorithm {
	var keyAlgorithms []types.KeyAlgorithm
	for _, keyAlgorithm := range strings.Split(tf.Options.PCAKeyAlgorithms, ",") {
		if keyAlgorithm = strings.TrimSpace(keyAlgorithm); keyAlgorithm != "" {
			keyAlgorithms = append(keyAlgorithms, types.KeyAlgorithm(keyAlgorithm))
		}
	}
	return keyAlgorithms
}

// ExpectOneCertProvisionedForIngress expects one Certificate provisioned for Ingress
func ExpectOneCertProvisionedForIngress(ctx context.Context, tf *framework.Framework, ing *networking.Ingress) (certARN string, hosts []string) {
	// the stack is named after the group for explicit groups and after the ingress for implicit ones
	stackID := fmt.Sprintf("%s/%s", ing.Namespace, ing.Name)
	if groupName := ing.Annotations[groupNameAnnotation]; groupName != "" {
		stackID = groupName
	}
	Eventually(func(g Gomega) {
		err := tf.K8sClient.Get(ctx, k8s.NamespacedName(ing), ing)
		g.Expect(err).NotTo(HaveOccurred())
		hosts = FindIngressHostnames(ing)
		g.Expect(hosts).ShouldNot(BeEmpty())
		certARN, err = tf.CertManager.FindCertificateByHostnames(ctx, hosts, tracking.TagsAsTagFilter(map[string]string{"ingress.k8s.aws/stack": stackID}))
		g.Expect(err).ShouldNot(HaveOccurred())
		g.Expect(certARN).ShouldNot(BeEmpty())
	}, utils.CertReconcileTimeout, utils.PollIntervalMedium).Should(Succeed())

	tf.Logger.Info("Cert provisioned", "arn", certARN)

	return certARN, hosts
}

func ExpectCertToBeInUse(ctx context.Context, certARN string) {
	var inUseBy []string
	Eventually(func(g Gomega) {
		detail, err := tf.CertManager.GetCertificateDetail(ctx, certARN)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(detail.InUseBy).ToNot(BeEmpty())
		inUseBy = detail.InUseBy
	}, utils.PollTimeoutMedium, utils.PollIntervalMedium).Should(Succeed())

	tf.Logger.Info("Cert in use", "arn", certARN, "inUseBy", inUseBy)
}

func ExpectCertToBeInStatus(ctx context.Context, certARN string, status types.CertificateStatus) {
	Eventually(func(g Gomega) {
		detail, err := tf.CertManager.GetCertificateDetail(ctx, certARN)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(detail.Status).To(Equal(status))
	}, utils.CertReconcileTimeout, utils.PollIntervalLong).Should(Succeed())

	tf.Logger.Info("Cert in expected status", "arn", certARN, "status", string(status))
}

func ExpectCertTypeToBe(ctx context.Context, certARN string, t types.CertificateType) {
	detail, err := tf.CertManager.GetCertificateDetail(ctx, certARN)
	Expect(err).NotTo(HaveOccurred())
	Expect(detail.Type).To(Equal(t))

	tf.Logger.Info("Cert of expected type", "arn", certARN, "type", detail.Type)
}

func ExpectCertDomainNameToBe(ctx context.Context, certARN string, domainName string) {
	detail, err := tf.CertManager.GetCertificateDetail(ctx, certARN)
	Expect(err).NotTo(HaveOccurred())
	Expect(awssdk.ToString(detail.DomainName)).To(Equal(domainName))

	tf.Logger.Info("Cert of expected domain name", "arn", certARN, "domainName", awssdk.ToString(detail.DomainName))
}

func ExpectCertKeyAlgorithmToBe(ctx context.Context, certARN string, keyAlgorithm types.KeyAlgorithm) {
	detail, err := tf.CertManager.GetCertificateDetail(ctx, certARN)
	Expect(err).NotTo(HaveOccurred())
	// DescribeCertificate returns the key algorithm hyphenated (RSA-2048) instead of as defined by the SDK (RSA_2048)
	Expect(strings.ReplaceAll(string(detail.KeyAlgorithm), "-", "_")).To(Equal(string(keyAlgorithm)))

	tf.Logger.Info("Cert of expected key algorithm", "arn", certARN, "keyAlgorithm", detail.KeyAlgorithm)
}

// ExpectHTTPSServedWithKeyAlgorithm expects the LB to respond for the host using a certificate with the given key algorithm
func ExpectHTTPSServedWithKeyAlgorithm(ctx context.Context, lbDNS string, host string, path string, keyAlgorithm types.KeyAlgorithm) {
	httpClient := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true, // always do a new TLS handshake
			TLSClientConfig: &tls.Config{
				ServerName: host, // the LB selects the certificate by SNI
				// accept any certificate; for testing only! (private certificates aren't signed by a trusted CA)
				InsecureSkipVerify: true,
			},
		},
	}
	Eventually(func(g Gomega) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("https://%s%s", lbDNS, path), nil)
		g.Expect(err).NotTo(HaveOccurred())
		req.Host = host
		resp, err := httpClient.Do(req)
		g.Expect(err).NotTo(HaveOccurred())
		defer resp.Body.Close()

		leaf := resp.TLS.PeerCertificates[0]
		g.Expect(leaf.VerifyHostname(host)).To(Succeed())
		g.Expect(keyAlgorithmOfCert(leaf)).To(Equal(keyAlgorithm))
		g.Expect(resp.StatusCode).To(Equal(http.StatusOK))
	}, utils.PollTimeoutMedium, utils.PollIntervalMedium).Should(Succeed())

	tf.Logger.Info("LB serves cert of expected key algorithm", "host", host, "keyAlgorithm", keyAlgorithm)
}

// keyAlgorithmOfCert returns the ACM key algorithm matching the public key of the certificate
func keyAlgorithmOfCert(cert *x509.Certificate) types.KeyAlgorithm {
	switch key := cert.PublicKey.(type) {
	case *rsa.PublicKey:
		return types.KeyAlgorithm(fmt.Sprintf("RSA_%d", key.N.BitLen()))
	case *ecdsa.PublicKey:
		switch key.Curve {
		case elliptic.P256():
			return types.KeyAlgorithmEcPrime256v1
		case elliptic.P384():
			return types.KeyAlgorithmEcSecp384r1
		}
	}
	return types.KeyAlgorithm(fmt.Sprintf("unknown (%T)", cert.PublicKey))
}

// ExpectCertsToBeKeptAfterReconcile triggers another reconcile and expects the HTTPS listener to keep using the same
// certificates, i.e. that the controller recognizes the existing certificates as up to date instead of reissuing them.
func ExpectCertsToBeKeptAfterReconcile(ctx context.Context, ing *networking.Ingress, lbARN string, certARNs []string) {
	oldIng := ing.DeepCopy()
	ing.Annotations["alb.ingress.kubernetes.io/load-balancer-attributes"] = "idle_timeout.timeout_seconds=61"
	err := tf.K8sClient.Patch(ctx, ing, client.MergeFrom(oldIng))
	Expect(err).NotTo(HaveOccurred())

	// the changed attribute tells us when the reconcile happened. Certificates are reconciled before it, so use the
	// certificate timeout to have a reissue reported as such.
	Eventually(func() error {
		return verifier.VerifyLoadBalancerAttributes(ctx, tf, lbARN, map[string]string{"idle_timeout.timeout_seconds": "61"})
	}, utils.CertReconcileTimeout, utils.PollIntervalMedium).Should(Succeed())

	Consistently(func(g Gomega) {
		listeners, err := tf.LBManager.GetLoadBalancerListeners(ctx, lbARN)
		g.Expect(err).NotTo(HaveOccurred())
		var listenerCertARNs []string
		for _, listener := range listeners {
			if awssdk.ToInt32(listener.Port) != 443 {
				continue
			}
			certs, err := tf.LBManager.GetLoadBalancerListenerCertificates(ctx, awssdk.ToString(listener.ListenerArn))
			g.Expect(err).NotTo(HaveOccurred())
			for _, cert := range certs {
				// the default certificate can be listed twice
				if certARN := awssdk.ToString(cert.CertificateArn); !slices.Contains(listenerCertARNs, certARN) {
					listenerCertARNs = append(listenerCertARNs, certARN)
				}
			}
		}
		g.Expect(listenerCertARNs).To(ConsistOf(certARNs))
	}, utils.PollTimeoutShort, utils.PollIntervalMedium).Should(Succeed())

	tf.Logger.Info("Certs kept after reconcile", "arns", certARNs)
}
