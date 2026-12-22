package framework

import (
	"flag"
	"strings"
	"time"

	"github.com/pkg/errors"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/controller"
)

const (
	IPv4 = "IPv4"
	IPv6 = "IPv6"
)

var globalOptions Options

func init() {
	globalOptions.BindFlags()
}

// Options are the configuration options.
type Options struct {
	ClusterName string
	AWSRegion   string
	AWSVPCID    string
	HelmChart   string
	KubeConfig  string

	// The timeout to consider failed DNS propagation.
	DNSTimeout time.Duration

	// AWS Load Balancer Controller image. leave empty to use default one from helm chart.
	ControllerImage string

	// Additional parameters for e2e tests
	S3BucketName         string
	CertificateARNs      string
	IPFamily             string
	TestImageRegistry    string
	ResolveImageTags     bool
	EnableGatewayTests   bool
	EnableAGATests       bool
	EnableCertMgmtTests  bool
	EnableMigrationTests bool

	// AutoModeNodeClassName, when set, derives cluster zones from the status subnets of this
	// EKS Auto Mode NodeClass instead of the zone labels of the current nodes.
	AutoModeNodeClassName string

	// QUIC CID encryption key delivery configuration for e2e tests. Both must be set for the key
	// delivery specs to run: the flag asserts the cluster prerequisites (Secrets Store CSI driver
	// and the AWS provider) are installed, and the role ARN is the IAM identity test pods assume
	// to read the load-balancer-managed QUIC CID encryption secret.
	EnableQuicCidTests         bool
	EnableQuicCidDeliveryTests bool
	QuicCidKeyReaderRoleARN    string

	// AWSAPIEndpointsRaw overrides AWS service endpoints for the framework's own AWS client, in
	// the same format as the controller's --aws-api-endpoints flag:
	// "serviceID=URL,serviceID2=URL2".
	//
	// This must match whatever the controller under test is using. A controller pointed at a
	// non-default endpoint creates its load balancers there, and they are invisible to a framework
	// client pointed at the default endpoint: FindLoadBalancerByDNSName simply reports
	// "couldn't find LoadBalancer with dnsName: ...".
	AWSAPIEndpointsRaw string
	// AWSAPIEndpoints is AWSAPIEndpointsRaw parsed into serviceID -> URL. Populated by Validate.
	AWSAPIEndpoints map[string]string

	// ACM Certificate Management configuration for e2e test
	Route53ValidationDomain string
	PCAARN                  string

	// Cross-account ACM DNS validation configuration for e2e test. The role is in the account that owns
	// the public hosted zone of the domain. The external ID is optional.
	CrossAccountValidationDomain string
	CrossAccountRoleArn          string
	CrossAccountExternalID       string

	// Default role for cross-account ACM DNS validation (controller flag --default-cross-account-dns-validation-role).
	// The default domain is a domain whose public hosted zone is in the account of the default role. The external ID is optional.
	CrossAccountDefaultRoleArn    string
	CrossAccountDefaultExternalID string
	CrossAccountDefaultDomain     string

	// Cognito configuration for e2e tests
	CognitoUserPoolArn      string
	CognitoUserPoolClientId string
	CognitoUserPoolDomain   string

	// mTLS configuration for e2e tests
	TrustStoreArnOrName string
	ClientCertPath      string
	ClientKeyPath       string
}

func (options *Options) BindFlags() {
	flag.StringVar(&options.ClusterName, "cluster-name", "", `Kubernetes cluster name (required)`)
	flag.StringVar(&options.AWSRegion, "aws-region", "", `AWS Region for the kubernetes cluster`)
	flag.StringVar(&options.AWSVPCID, "aws-vpc-id", "", `ID of VPC to create load balancers in`)
	flag.StringVar(&options.HelmChart, "helm-chart", controller.AWSLoadBalancerControllerHelmChart, `Helm chart`)
	flag.DurationVar(&options.DNSTimeout, "dns-propagation", 10*time.Minute, `The timeout we expect the DNS records of ALB to be propagated.`)

	flag.StringVar(&options.ControllerImage, "controller-image", "", `AWS Load Balancer Controller image`)

	flag.StringVar(&options.S3BucketName, "s3-bucket-name", "", `S3 bucket to use for testing load balancer access logging feature`)
	flag.StringVar(&options.CertificateARNs, "certificate-arns", "", `Certificate ARNs to use for TLS listeners`)
	flag.StringVar(&options.IPFamily, "ip-family", IPv4, "the ip family used for the cluster, can be IPv4 or IPv6")
	flag.StringVar(&options.TestImageRegistry, "test-image-registry", "617930562442.dkr.ecr.us-west-2.amazonaws.com", "the aws registry in test-infra-* accounts where e2e test images are stored")
	flag.BoolVar(&options.ResolveImageTags, "resolve-image-tags", false, "resolve test image tags from ECR at runtime; required in partitions where :latest is not replicated")

	flag.BoolVar(&options.EnableGatewayTests, "enable-gateway-tests", false, "enables gateway tests")
	flag.BoolVar(&options.EnableAGATests, "enable-aga-tests", false, "enables AWS Global Accelerator tests")
	flag.BoolVar(&options.EnableCertMgmtTests, "enable-cert-tests", false, "enables AWS ACM Certificate Management tests")
	flag.BoolVar(&options.EnableMigrationTests, "enable-migration-tests", false, "enables ingress-to-gateway migration tests")
	flag.StringVar(&options.AutoModeNodeClassName, "automode-nodeclass-name", "", "name of the EKS Auto Mode NodeClass (e.g. default) to detect cluster zones from; when empty, zones are detected from node zone labels")

	flag.BoolVar(&options.EnableQuicCidTests, "enable-quic-cid-tests", false,
		"enables the QUIC CID encryption e2e tests. Off by default because QUIC CID encryption is not "+
			"available in every region, so the specs only run where it is supported, with "+
			"--aws-api-endpoints pointed at a matching endpoint if the controller under test uses one. "+
			"Independent of --enable-quic-cid-delivery-tests, so the driver-absent fail-open case stays "+
			"testable without the CSI driver installed.")
	flag.BoolVar(&options.EnableQuicCidDeliveryTests, "enable-quic-cid-delivery-tests", false,
		"enables QUIC CID encryption key delivery tests; requires the Secrets Store CSI driver and the AWS provider (ASCP) to be installed on the cluster")
	flag.StringVar(&options.QuicCidKeyReaderRoleARN, "quic-cid-key-reader-role-arn", "",
		"IAM role ARN that QUIC CID key delivery test pods assume to read the load-balancer-managed encryption secret")

	flag.StringVar(&options.AWSAPIEndpointsRaw, "aws-api-endpoints", "",
		`Custom AWS endpoints for the test framework's AWS client, format: serviceID1=URL1,serviceID2=URL2. Must match the controller's --aws-api-endpoints.`)

	flag.StringVar(&options.Route53ValidationDomain, "route53-validation-domain", "", `Route53 domain that can be used for requesting amazon_issued certificates`)
	flag.StringVar(&options.PCAARN, "pca-arn", "", `PCA ARN of CA that can be used to request private certificates`)

	flag.StringVar(&options.CrossAccountValidationDomain, "cross-account-validation-domain", "", `Domain whose public hosted zone is in another account, for cross-account ACM validation tests`)
	flag.StringVar(&options.CrossAccountRoleArn, "cross-account-role-arn", "", `IAM role ARN in the DNS account that the controller assumes to write validation records`)
	flag.StringVar(&options.CrossAccountExternalID, "cross-account-external-id", "", `External ID for the cross-account role (optional)`)
	flag.StringVar(&options.CrossAccountDefaultRoleArn, "cross-account-default-role-arn", "", `IAM role ARN the controller assumes for opted-in hosts with no map entry (default role)`)
	flag.StringVar(&options.CrossAccountDefaultExternalID, "cross-account-default-external-id", "", `External ID for the default cross-account role (optional)`)
	flag.StringVar(&options.CrossAccountDefaultDomain, "cross-account-default-domain", "", `Domain whose public hosted zone is in the account of the default role, not covered by the map`)

	flag.StringVar(&options.CognitoUserPoolArn, "cognito-user-pool-arn", "", `Cognito User Pool ARN for authenticate-cognito tests`)
	flag.StringVar(&options.CognitoUserPoolClientId, "cognito-user-pool-client-id", "", `Cognito User Pool Client ID for authenticate-cognito tests`)
	flag.StringVar(&options.CognitoUserPoolDomain, "cognito-user-pool-domain", "", `Cognito User Pool Domain for authenticate-cognito tests`)

	flag.StringVar(&options.TrustStoreArnOrName, "trust-store", "", `Trust Store ARN or name for mTLS tests`)
	flag.StringVar(&options.ClientCertPath, "client-cert-path", "", `Path to client certificate for mTLS tests`)
	flag.StringVar(&options.ClientKeyPath, "client-key-path", "", `Path to client key for mTLS tests`)
}

// CrossAccountEnabled reports whether the domain and the role are both set.
func (options *Options) CrossAccountEnabled() bool {
	return options.CrossAccountValidationDomain != "" && options.CrossAccountRoleArn != ""
}

// CrossAccountDefaultRoleEnabled reports whether the default role and its domain are both set.
func (options *Options) CrossAccountDefaultRoleEnabled() bool {
	return options.CrossAccountDefaultRoleArn != "" && options.CrossAccountDefaultDomain != ""
}

// CrossAccountDefaultRole returns the controller install setting, or nil when no default role is configured.
func (options *Options) CrossAccountDefaultRole() *controller.CrossAccountDefaultRole {
	if options.CrossAccountDefaultRoleArn == "" {
		return nil
	}
	return &controller.CrossAccountDefaultRole{
		RoleArn:    options.CrossAccountDefaultRoleArn,
		ExternalID: options.CrossAccountDefaultExternalID,
	}
}

// CrossAccountDNSValidation returns the controller install setting, or nil when cross-account is not configured.
func (options *Options) CrossAccountDNSValidation() *controller.CrossAccountDNSValidation {
	if !options.CrossAccountEnabled() {
		return nil
	}
	return &controller.CrossAccountDNSValidation{
		Domain:     options.CrossAccountValidationDomain,
		RoleArn:    options.CrossAccountRoleArn,
		ExternalID: options.CrossAccountExternalID,
	}
}

func (options *Options) Validate() error {
	if err := options.rebindFlags(); err != nil {
		return err
	}
	if err := options.parseAWSAPIEndpoints(); err != nil {
		return err
	}
	if len(options.ClusterName) == 0 {
		return errors.Errorf("%s must be set!", "cluster-name")
	}
	if len(options.AWSRegion) == 0 {
		return errors.Errorf("%s must be set!", "aws-region")
	}
	if len(options.AWSVPCID) == 0 {
		return errors.Errorf("%s must be set!", "aws-vpc-id")
	}
	if len(options.TestImageRegistry) == 0 {
		return errors.Errorf("%s must be set!", "test-image-registry")
	}
	return nil
}

// parseAWSAPIEndpoints parses AWSAPIEndpointsRaw into AWSAPIEndpoints. Entries are separated by
// commas and each is split on its FIRST "=", because AWS service IDs contain spaces but no commas
// or equals signs (e.g. "Elastic Load Balancing v2=https://host").
func (options *Options) parseAWSAPIEndpoints() error {
	options.AWSAPIEndpoints = nil
	if len(options.AWSAPIEndpointsRaw) == 0 {
		return nil
	}
	endpoints := map[string]string{}
	for _, entry := range strings.Split(options.AWSAPIEndpointsRaw, ",") {
		entry = strings.TrimSpace(entry)
		if len(entry) == 0 {
			continue
		}
		serviceID, url, found := strings.Cut(entry, "=")
		if !found || len(serviceID) == 0 || len(url) == 0 {
			return errors.Errorf("invalid %s entry %q, expected serviceID=URL", "aws-api-endpoints", entry)
		}
		endpoints[serviceID] = url
	}
	options.AWSAPIEndpoints = endpoints
	return nil
}

func (options *Options) rebindFlags() error {
	// kubeconfig is already defined by controller-runtime. we rebind it to our KubeConfig variable.
	kubeConfigFlag := flag.Lookup("kubeconfig")
	if kubeConfigFlag == nil {
		return errors.Errorf("%s must be set!", "kubeconfig")
	}
	options.KubeConfig = kubeConfigFlag.Value.(flag.Getter).Get().(string)
	return nil
}
