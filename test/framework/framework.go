package framework

import (
	"github.com/gavv/httpexpect/v2"
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	agav1beta1 "sigs.k8s.io/aws-load-balancer-controller/v3/apis/aga/v1beta1"
	elbv2api "sigs.k8s.io/aws-load-balancer-controller/v3/apis/elbv2/v1beta1"
	elbv2gw "sigs.k8s.io/aws-load-balancer-controller/v3/apis/gateway/v1"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/aws"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/aws/services"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/aws/throttle"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/controller"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/helm"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/http"
	awsresources "sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/resources/aws"
	k8sresources "sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/resources/k8s"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/udp"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/utils"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"
	gwbeta1 "sigs.k8s.io/gateway-api/apis/v1beta1"
	secretsstorev1 "sigs.k8s.io/secrets-store-csi-driver/apis/v1"
)

type Framework struct {
	Options   Options
	RestCfg   *rest.Config
	K8sClient client.Client
	Cloud     services.Cloud

	CTRLInstallationManager controller.InstallationManager
	NSManager               k8sresources.NamespaceManager
	DPManager               k8sresources.DeploymentManager
	SVCManager              k8sresources.ServiceManager
	INGManager              k8sresources.IngressManager
	CertManager             awsresources.CertificateManager
	LBManager               awsresources.LoadBalancerManager
	TGManager               awsresources.TargetGroupManager

	HTTPVerifier http.Verifier
	UDPVerifier  udp.Verifier

	Logger         logr.Logger
	LoggerReporter httpexpect.LoggerReporter
}

func InitFramework() (*Framework, error) {
	err := globalOptions.Validate()
	if err != nil {
		return nil, err
	}
	restCfg := ctrl.GetConfigOrDie()

	k8sSchema := runtime.NewScheme()
	clientgoscheme.AddToScheme(k8sSchema)
	agav1beta1.AddToScheme(k8sSchema)
	elbv2api.AddToScheme(k8sSchema)
	gwv1.AddToScheme(k8sSchema)
	elbv2gw.AddToScheme(k8sSchema)
	gwbeta1.AddToScheme(k8sSchema)
	// Secrets Store CSI driver types, for the QUIC CID encryption key delivery specs. Registering
	// the scheme does not require the CRD to be installed; specs that need the CRD skip when the
	// driver is absent.
	secretsstorev1.AddToScheme(k8sSchema)

	k8sClient, err := client.New(restCfg, client.Options{Scheme: k8sSchema})
	if err != nil {
		return nil, err
	}

	logger, loggerReporter := utils.NewGinkgoLogger()

	cloud, err := aws.NewCloud(aws.CloudConfig{
		Region:         globalOptions.AWSRegion,
		VpcID:          globalOptions.AWSVPCID,
		MaxRetries:     3,
		AWSEndpoints:   globalOptions.AWSAPIEndpoints,
		ThrottleConfig: throttle.NewDefaultServiceOperationsThrottleConfig(),
	}, "clusterName", nil, logger, nil, globalOptions.DNSTimeout)
	if err != nil {
		return nil, err
	}

	f := &Framework{
		Options:   globalOptions,
		RestCfg:   restCfg,
		K8sClient: k8sClient,
		Cloud:     cloud,

		CTRLInstallationManager: buildControllerInstallationManager(globalOptions, logger),
		NSManager:               k8sresources.NewDefaultNamespaceManager(k8sClient, logger),
		DPManager:               k8sresources.NewDefaultDeploymentManager(k8sClient, logger),
		SVCManager:              k8sresources.NewDefaultServiceManager(k8sClient, logger),
		INGManager:              k8sresources.NewDefaultIngressManager(k8sClient, logger),
		LBManager:               awsresources.NewDefaultLoadBalancerManager(cloud.ELBV2(), logger),
		TGManager:               awsresources.NewDefaultTargetGroupManager(cloud.ELBV2(), logger),
		CertManager:             awsresources.NewDefaultCertificateManager(cloud.ACM(), logger),

		HTTPVerifier: http.NewDefaultVerifier(),
		UDPVerifier:  udp.NewDefaultVerifier(),

		Logger:         logger,
		LoggerReporter: loggerReporter,
	}

	return f, nil
}

func buildControllerInstallationManager(options Options, logger logr.Logger) controller.InstallationManager {
	helmReleaseManager := helm.NewDefaultReleaseManager(options.KubeConfig, logger)
	ctrlInstallationManager := controller.NewDefaultInstallationManager(helmReleaseManager, options.ClusterName, options.AWSRegion, options.AWSVPCID, options.HelmChart, logger)
	return ctrlInstallationManager
}
