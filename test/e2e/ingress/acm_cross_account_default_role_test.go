package ingress

import (
	"context"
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

// These tests cover --default-cross-account-dns-validation-role. The suite installs the controller with the
// default role when --controller-image and --cross-account-default-role-arn are set.
// Run with the map and the default role both set. The default role and the map role may be in the same account when each role's policy covers only its own zone.
// A role that looks up the other role's zone gets AccessDenied, which expectNoRecords accepts.
// Lookup order for an opted-in host: map entry (longest suffix), then default role, else an error.
var _ = Describe("certificate management cross-account default role tests", func() {
	var (
		ctx       context.Context
		sandboxNS *corev1.Namespace
		hosts     []string
		// route53 clients per role, used to clean records after each test
		cleanup []awsresources.ValidationRecordManager
	)

	exact := networking.PathTypeExact

	BeforeEach(func() {
		ctx = context.Background()
		hosts = nil
		cleanup = nil

		if !tf.Options.EnableCertMgmtTests {
			Skip("Skipping certificate management tests (not enabled)")
		}
		By("setup sandbox namespace", func() {
			ns, err := tf.NSManager.AllocateNamespace(ctx, "aws-lb-e2e-cert-xdef")
			Expect(err).NotTo(HaveOccurred())
			tf.Logger.Info("allocated namespace", "name", ns.Name)
			sandboxNS = ns
		})
	})

	AfterEach(func() {
		for _, host := range hosts {
			for _, m := range cleanup {
				if err := m.DeleteValidationRecords(ctx, host); err != nil {
					tf.Logger.Info("failed to clean validation records", "host", host, "error", err.Error())
				}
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

	// buildStack builds a fixed response app behind an Ingress named after name, with create-acm-cert and the extra annotations.
	buildStack := func(name string, host string, extraAnnotations map[string]string) (*networking.Ingress, resourceStack) {
		appBuilder := manifest.NewFixedResponseServiceBuilder()
		ingBuilder := manifest.NewIngressBuilder()
		dp, svc := appBuilder.Build(sandboxNS.Name, "app-"+name, tf.Options.TestImageRegistry)
		ingBackend := networking.IngressBackend{
			Service: &networking.IngressServiceBackend{
				Name: svc.Name,
				Port: networking.ServiceBackendPort{Number: 80},
			},
		}
		ingClass := &networking.IngressClass{
			ObjectMeta: metav1.ObjectMeta{Name: sandboxNS.Name + "-" + name},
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
			WithAnnotations(annotation).Build(sandboxNS.Name, "ing-"+name)
		return ing, fixture.NewK8SResourceStack(tf, dp, svc, ingClass, ing)
	}

	// expectNoRecords expects no validation CNAME for the host that the role of m can see. Two errors also count as none:
	// no public zone for the host (the role's account has no such zone), and AccessDenied on the zone (the zone is in the
	// same account but the role's policy covers only its own zone).
	expectNoRecords := func(m awsresources.ValidationRecordManager, host string) {
		records, err := m.ListValidationRecords(ctx, host)
		if err != nil {
			Expect(err.Error()).To(SatisfyAny(
				ContainSubstring("no public Route 53 hosted zone found"),
				ContainSubstring("AccessDenied"),
			))
			return
		}
		Expect(records).To(BeEmpty())
	}

	expectOneRecord := func(m awsresources.ValidationRecordManager, host string) {
		records, err := m.ListValidationRecords(ctx, host)
		Expect(err).NotTo(HaveOccurred())
		Expect(records).To(HaveLen(1))
	}

	expectRecordsRemoved := func(m awsresources.ValidationRecordManager, host string) {
		Eventually(func(g Gomega) {
			records, err := m.ListValidationRecords(ctx, host)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(records).To(BeEmpty())
		}, utils.CertReconcileTimeout, utils.PollIntervalMedium).Should(Succeed())
	}

	defaultRoleManager := func() awsresources.ValidationRecordManager {
		r53, err := tf.Cloud.GetAssumedRoleRoute53(ctx, tf.Options.CrossAccountDefaultRoleArn, tf.Options.CrossAccountDefaultExternalID)
		Expect(err).NotTo(HaveOccurred())
		return awsresources.NewValidationRecordManager(r53)
	}

	mapRoleManager := func() awsresources.ValidationRecordManager {
		r53, err := tf.Cloud.GetAssumedRoleRoute53(ctx, tf.Options.CrossAccountRoleArn, tf.Options.CrossAccountExternalID)
		Expect(err).NotTo(HaveOccurred())
		return awsresources.NewValidationRecordManager(r53)
	}

	ownRoleManager := func() awsresources.ValidationRecordManager {
		return awsresources.NewValidationRecordManager(tf.Cloud.Route53())
	}

	crossAccountAnnotation := map[string]string{
		"alb.ingress.kubernetes.io/create-acm-cert-use-cross-account-zones": "true",
	}

	Context("using amazon issued certificates", func() {
		It("uses the map entry for a mapped host and the default role for an unmapped host, and removes both records on delete", func() {
			if !tf.Options.CrossAccountDefaultRoleEnabled() || !tf.Options.CrossAccountEnabled() {
				Skip("Skipping map plus default role test (the map flags and the default role flags are all required)")
			}
			mapRecords := mapRoleManager()
			defRecords := defaultRoleManager()
			cleanup = append(cleanup, mapRecords, defRecords)
			mappedHost := fmt.Sprintf("%s.%s", utils.RandomDNS1123Label(8), tf.Options.CrossAccountValidationDomain)
			unmappedHost := fmt.Sprintf("%s.%s", utils.RandomDNS1123Label(8), tf.Options.CrossAccountDefaultDomain)
			hosts = append(hosts, mappedHost, unmappedHost)

			mappedIng, mappedStack := buildStack("m", mappedHost, crossAccountAnnotation)
			unmappedIng, unmappedStack := buildStack("u", unmappedHost, crossAccountAnnotation)
			tornDown := false
			defer func() {
				if !tornDown {
					mappedStack.TearDown(ctx)
					unmappedStack.TearDown(ctx)
				}
			}()
			Expect(mappedStack.Setup(ctx)).To(Succeed())
			Expect(unmappedStack.Setup(ctx)).To(Succeed())

			mappedCert, _ := ExpectOneCertProvisionedForIngress(ctx, tf, mappedIng)
			unmappedCert, _ := ExpectOneCertProvisionedForIngress(ctx, tf, unmappedIng)
			ExpectCertToBeInStatus(ctx, mappedCert, types.CertificateStatusIssued)
			ExpectCertToBeInStatus(ctx, unmappedCert, types.CertificateStatusIssued)

			// the mapped host is only in the map role's zone, the unmapped host only in the default role's zone
			expectOneRecord(mapRecords, mappedHost)
			expectNoRecords(defRecords, mappedHost)
			expectOneRecord(defRecords, unmappedHost)
			expectNoRecords(mapRecords, unmappedHost)
			expectNoRecords(ownRoleManager(), mappedHost)
			expectNoRecords(ownRoleManager(), unmappedHost)

			Expect(mappedStack.TearDown(ctx)).To(Succeed())
			Expect(unmappedStack.TearDown(ctx)).To(Succeed())
			tornDown = true
			expectRecordsRemoved(mapRecords, mappedHost)
			expectRecordsRemoved(defRecords, unmappedHost)
		})
	})
})
