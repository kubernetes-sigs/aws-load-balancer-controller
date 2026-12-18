/*


Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"fmt"
	"os"
	"sync"

	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/aga"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/certs"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/deploy"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/deploy/tracking"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/shared_utils"

	"k8s.io/apimachinery/pkg/util/sets"
	elbv2gw "sigs.k8s.io/aws-load-balancer-controller/v3/apis/gateway/v1"
	"sigs.k8s.io/aws-load-balancer-controller/v3/controllers/gateway"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/aws/services"
	gateway_constants "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/gateway/constants"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/gateway/crddetect"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/gateway/referencecounter"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/gateway/routeutils"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/inject/pod_readiness"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/inject/quic"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"
	secretsstorev1 "sigs.k8s.io/secrets-store-csi-driver/apis/v1"

	"k8s.io/client-go/util/workqueue"

	elbv2deploy "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/deploy/elbv2"

	"github.com/go-logr/logr"
	"github.com/spf13/pflag"
	zapraw "go.uber.org/zap"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth/gcp"
	"k8s.io/klog/v2"
	agaapi "sigs.k8s.io/aws-load-balancer-controller/v3/apis/aga/v1beta1"
	elbv2api "sigs.k8s.io/aws-load-balancer-controller/v3/apis/elbv2/v1beta1"
	agacontroller "sigs.k8s.io/aws-load-balancer-controller/v3/controllers/aga"
	elbv2controller "sigs.k8s.io/aws-load-balancer-controller/v3/controllers/elbv2"
	"sigs.k8s.io/aws-load-balancer-controller/v3/controllers/ingress"
	quiccidcontroller "sigs.k8s.io/aws-load-balancer-controller/v3/controllers/quiccid"
	"sigs.k8s.io/aws-load-balancer-controller/v3/controllers/service"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/annotations"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/aws"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/aws/throttle"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/config"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/inject/albtargetcontrol"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/k8s"
	awsmetrics "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/metrics/aws"
	lbcmetrics "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/metrics/lbc"
	metricsutil "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/metrics/util"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/networking"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/runtime"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/targetgroupbinding"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/version"
	agawebhook "sigs.k8s.io/aws-load-balancer-controller/v3/webhooks/aga"
	corewebhook "sigs.k8s.io/aws-load-balancer-controller/v3/webhooks/core"
	elbv2webhook "sigs.k8s.io/aws-load-balancer-controller/v3/webhooks/elbv2"
	networkingwebhook "sigs.k8s.io/aws-load-balancer-controller/v3/webhooks/networking"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = k8sruntime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	_ = clientgoscheme.AddToScheme(scheme)

	_ = agaapi.AddToScheme(scheme)
	_ = elbv2api.AddToScheme(scheme)
	_ = elbv2gw.AddToScheme(scheme)
	_ = gwv1.AddToScheme(scheme)
	_ = secretsstorev1.AddToScheme(scheme)
	// +kubebuilder:scaffold:scheme
}

// Define a struct to hold common gateway controller dependencies
type gatewayControllerConfig struct {
	routeLoader              routeutils.Loader
	cloud                    services.Cloud
	k8sClient                client.Client
	controllerCFG            config.ControllerConfig
	finalizerManager         k8s.FinalizerManager
	sgReconciler             networking.SecurityGroupReconciler
	sgManager                networking.SecurityGroupManager
	elbv2TaggingManager      elbv2deploy.TaggingManager
	subnetResolver           networking.SubnetsResolver
	vpcInfoProvider          networking.VPCInfoProvider
	backendSGProvider        networking.BackendSGProvider
	sgResolver               networking.SecurityGroupResolver
	metricsCollector         lbcmetrics.MetricCollector
	reconcileCounters        *metricsutil.ReconcileCounters
	serviceReferenceCounter  referencecounter.ServiceReferenceCounter
	networkingManager        networking.NetworkingManager
	targetGroupCollector     awsmetrics.TargetGroupCollector
	targetGroupARNMapper     shared_utils.TargetGroupARNMapper
	certDiscovery            certs.CertDiscovery
	listenerSetStatusUpdater gateway.ListenerSetStatusSubmitter
}

func main() {
	infoLogger := getLoggerWithLogLevel("info")
	infoLogger.Info("version",
		"GitVersion", version.GitVersion,
		"GitCommit", version.GitCommit,
		"BuildDate", version.BuildDate,
	)
	controllerCFG, err := loadControllerConfig()
	if err != nil {
		infoLogger.Error(err, "unable to load controller config")
		os.Exit(1)
	}

	appLogger := getLoggerWithLogLevel(controllerCFG.LogLevel)
	ctrl.SetLogger(appLogger)
	klog.SetLoggerWithOptions(appLogger, klog.ContextualLogger(true))

	var awsMetricsCollector *awsmetrics.Collector

	if metrics.Registry != nil {
		awsMetricsCollector = awsmetrics.NewCollector(metrics.Registry)
	}

	cloud, err := aws.NewCloud(controllerCFG.AWSConfig, controllerCFG.ClusterName, awsMetricsCollector, ctrl.Log, nil, aws.DefaultLbStabilizationTime)
	if err != nil {
		setupLog.Error(err, "unable to initialize AWS cloud")
		os.Exit(1)
	}
	restCFG, err := config.BuildRestConfig(controllerCFG.RuntimeConfig)
	if err != nil {
		setupLog.Error(err, "unable to build REST config")
		os.Exit(1)
	}
	clientSet, err := kubernetes.NewForConfig(restCFG)
	if err != nil {
		setupLog.Error(err, "unable to obtain clientSet")
		os.Exit(1)
	}
	watchedNamespaces, err := config.ResolveWatchedNamespaces(context.Background(), clientSet, controllerCFG.RuntimeConfig)
	if err != nil {
		setupLog.Error(err, "unable to resolve watched namespaces")
		os.Exit(1)
	}
	if controllerCFG.RuntimeConfig.NamespaceSelector != "" {
		setupLog.Info("watching namespaces matching namespace-selector",
			"selector", controllerCFG.RuntimeConfig.NamespaceSelector,
			"count", len(watchedNamespaces))
	} else if len(watchedNamespaces) > 0 {
		setupLog.Info("watching namespace", "namespace", watchedNamespaces[0])
	}
	rtOpts, err := config.BuildRuntimeOptions(controllerCFG.RuntimeConfig, scheme, watchedNamespaces)
	if err != nil {
		setupLog.Error(err, "unable to build runtime options")
		os.Exit(1)
	}
	mgr, err := ctrl.NewManager(restCFG, rtOpts)
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	reconcileCounters := metricsutil.NewReconcileCounters()
	lbcMetricsCollector := lbcmetrics.NewCollector(metrics.Registry, mgr, reconcileCounters, ctrl.Log.WithName("controller_metrics"))
	targetGroupCollector := awsmetrics.NewTargetGroupCollector(metrics.Registry)

	// Gateway API CRD auto-detection: check which CRDs are installed and disable
	// feature flags for missing CRDs before any controller setup reads them.
	err = crddetect.ApplyGatewayCRDDetection(clientSet.Discovery(), controllerCFG.FeatureGates, setupLog)
	if err != nil {
		setupLog.Error(err, "unable to obtain CRD information")
		os.Exit(1)
	}

	nlbGatewayEnabled := controllerCFG.FeatureGates.Enabled(config.NLBGatewayAPI)
	albGatewayEnabled := controllerCFG.FeatureGates.Enabled(config.ALBGatewayAPI)
	podInfoRepo := k8s.NewDefaultPodInfoRepo(clientSet.CoreV1().RESTClient(), controllerCFG.RuntimeConfig.WatchNamespace, controllerCFG.ServerIDInjectionConfig.EnvironmentVariableName, ctrl.Log)
	finalizerManager := k8s.NewDefaultFinalizerManager(mgr.GetClient(), ctrl.Log)
	sgManager := networking.NewDefaultSecurityGroupManager(cloud.EC2(), ctrl.Log)
	sgReconciler := networking.NewDefaultSecurityGroupReconciler(sgManager, ctrl.Log)
	azInfoProvider := networking.NewDefaultAZInfoProvider(cloud.EC2(), ctrl.Log.WithName("az-info-provider"))
	vpcInfoProvider := networking.NewDefaultVPCInfoProvider(cloud.EC2(), ctrl.Log.WithName("vpc-info-provider"))
	subnetResolver := networking.NewDefaultSubnetsResolver(azInfoProvider, cloud.EC2(), cloud.VpcID(), controllerCFG.ClusterName,
		controllerCFG.FeatureGates.Enabled(config.SubnetsClusterTagCheck),
		controllerCFG.FeatureGates.Enabled(config.ALBSingleSubnet),
		controllerCFG.FeatureGates.Enabled(config.SubnetDiscoveryByReachability),
		ctrl.Log.WithName("subnets-resolver"))
	multiClusterManager := targetgroupbinding.NewMultiClusterManager(mgr.GetClient(), mgr.GetAPIReader(), ctrl.Log)

	nodeInfoProvider := networking.NewDefaultNodeInfoProvider(cloud.EC2(), ctrl.Log)
	podENIResolver := networking.NewDefaultPodENIInfoResolver(mgr.GetClient(), cloud.EC2(), nodeInfoProvider, cloud.VpcID(), ctrl.Log)
	nodeENIResolver := networking.NewDefaultNodeENIInfoResolver(nodeInfoProvider, ctrl.Log)

	networkingManager := networking.NewDefaultNetworkingManager(mgr.GetClient(), podENIResolver, nodeENIResolver, sgManager, sgReconciler, cloud.VpcID(), controllerCFG.ClusterName, controllerCFG.ServiceTargetENISGTags, ctrl.Log, controllerCFG.DisableRestrictedSGRules)

	tgArnMapper := shared_utils.NewTargetGroupNameToArnMapper(cloud.ELBV2())

	azIDTranslator := networking.NewDefaultAZIDTranslator(cloud.EC2(), ctrl.Log.WithName("az-id-translator"))
	tgbResManager := targetgroupbinding.NewDefaultResourceManager(mgr.GetClient(), cloud.ELBV2(),
		podInfoRepo, networkingManager, vpcInfoProvider, azIDTranslator, multiClusterManager, lbcMetricsCollector,
		cloud.VpcID(), controllerCFG.FeatureGates.Enabled(config.EndpointsFailOpen), controllerCFG.EnableEndpointSlices,
		mgr.GetEventRecorderFor("targetGroupBinding"), ctrl.Log, controllerCFG.MaxTargetsPerTargetGroup, controllerCFG.TargetGroupBindingRequeueDuration)
	backendSGProvider := networking.NewBackendSGProvider(controllerCFG.ClusterName, controllerCFG.BackendSecurityGroup,
		cloud.VpcID(), cloud.EC2(), mgr.GetClient(), controllerCFG.DefaultTags, nlbGatewayEnabled || albGatewayEnabled,
		controllerCFG.GatewayFinalizerConfig.ALBGatewayFinalizer, controllerCFG.GatewayFinalizerConfig.NLBGatewayFinalizer,
		ctrl.Log.WithName("backend-sg-provider"))
	sgResolver := networking.NewDefaultSecurityGroupResolver(cloud.EC2(), cloud.VpcID())
	elbv2TaggingManager := elbv2deploy.NewDefaultTaggingManager(cloud.ELBV2(), cloud.VpcID(), controllerCFG.FeatureGates, cloud.RGT(), ctrl.Log)
	requiredLabelKey, requiredLabelValue := config.ParseRequiredSecretsLabel(controllerCFG.RequiredSecretsLabel)
	secretsManager := k8s.NewSecretsManager(clientSet, nil, ctrl.Log.WithName("secrets-manager"), requiredLabelKey, requiredLabelValue)
	ingGroupReconciler := ingress.NewGroupReconciler(cloud, mgr.GetClient(), mgr.GetEventRecorderFor("ingress"),
		finalizerManager, sgManager, networkingManager, sgReconciler, subnetResolver, elbv2TaggingManager,
		controllerCFG, backendSGProvider, sgResolver, secretsManager, ctrl.Log.WithName("controllers").WithName("ingress"), lbcMetricsCollector, reconcileCounters,
		targetGroupCollector, tgArnMapper)
	svcReconciler := service.NewServiceReconciler(cloud, mgr.GetClient(), mgr.GetEventRecorderFor("service"),
		finalizerManager, networkingManager, sgManager, sgReconciler, subnetResolver, vpcInfoProvider, elbv2TaggingManager,
		controllerCFG, backendSGProvider, sgResolver, ctrl.Log.WithName("controllers").WithName("service"), lbcMetricsCollector, reconcileCounters,
		targetGroupCollector)

	delayingQueue := workqueue.NewDelayingQueueWithConfig(workqueue.DelayingQueueConfig{
		Name: "delayed-target-group-binding",
	})

	deferredTGBQueue := elbv2controller.NewDeferredTargetGroupBindingReconciler(delayingQueue, controllerCFG.RuntimeConfig.SyncPeriod, mgr.GetClient(), ctrl.Log.WithName("deferredTGBQueue"))
	tgbReconciler := elbv2controller.NewTargetGroupBindingReconciler(mgr.GetClient(), mgr.GetEventRecorderFor("targetGroupBinding"),
		finalizerManager, tgbResManager, controllerCFG, deferredTGBQueue, ctrl.Log.WithName("controllers").WithName("targetGroupBinding"), lbcMetricsCollector, reconcileCounters, podInfoRepo.GetInformer(), cloud.ELBV2())

	ctx := ctrl.SetupSignalHandler()
	if err = ingGroupReconciler.SetupWithManager(ctx, mgr, clientSet); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Ingress")
		os.Exit(1)
	}

	// Setup service reconciler only if AllowServiceType is set to true.
	if controllerCFG.FeatureGates.Enabled(config.EnableServiceController) {
		if err = svcReconciler.SetupWithManager(ctx, mgr); err != nil {
			setupLog.Error(err, "Unable to create controller", "controller", "Service")
			os.Exit(1)
		}
	}

	if err := tgbReconciler.SetupWithManager(ctx, mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "TargetGroupBinding")
		os.Exit(1)
	}

	// QUIC CID encryption key delivery: reconcile a Secrets Store CSI SecretProviderClass for every
	// QUIC/TCP_QUIC TargetGroupBinding whose encryption uses LBC-managed key delivery.
	// Fail-open when the CSI driver CRD is absent.
	quicCidSPCReconciler := quiccidcontroller.NewSecretProviderClassReconciler(mgr.GetClient(),
		mgr.GetEventRecorderFor("quicCidSecretProviderClass"), mgr.GetRESTMapper(), mgr.GetScheme(),
		controllerCFG, cloud.Region(),
		ctrl.Log.WithName("controllers").WithName("quicCidSecretProviderClass"), lbcMetricsCollector)
	if err := quicCidSPCReconciler.SetupWithManager(ctx, mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "QuicCidSecretProviderClass")
		os.Exit(1)
	}

	// Setup GlobalAccelerator controller only if enabled
	if aga.IsGlobalAcceleratorControllerEnabled(controllerCFG.FeatureGates, cloud.Region()) {
		agaReconciler := agacontroller.NewGlobalAcceleratorReconciler(mgr.GetClient(), mgr.GetEventRecorderFor("globalAccelerator"),
			finalizerManager, controllerCFG, cloud, ctrl.Log.WithName("controllers").WithName("globalAccelerator"), lbcMetricsCollector, reconcileCounters)
		if err := agaReconciler.SetupWithManager(ctx, mgr, clientSet); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "GlobalAccelerator")
			os.Exit(1)
		}
	}

	// Initialize common gateway configuration
	if controllerCFG.FeatureGates.Enabled(config.NLBGatewayAPI) || controllerCFG.FeatureGates.Enabled(config.ALBGatewayAPI) {

		// create deferred route reconciler
		routeReconcilerQueue := workqueue.NewDelayingQueueWithConfig(workqueue.DelayingQueueConfig{
			Name: "gateway-route-status-update-reconciler",
		})

		listenerSetEnabled := controllerCFG.FeatureGates.Enabled(config.GatewayListenerSet)

		var listenerSetStatusUpdater gateway.ListenerSetStatusSubmitter
		var listenerSetReconciler gateway.ListenerSetStatusReconciler
		if listenerSetEnabled {
			listenerSetReconcilerQueue := workqueue.NewTypedDelayingQueueWithConfig[routeutils.ListenerSetStatusData](workqueue.TypedDelayingQueueConfig[routeutils.ListenerSetStatusData]{
				Name: "gateway-listenerset-status-update-reconciler",
			})
			listenerSetReconciler = gateway.NewListenerSetStatusReconciler(listenerSetReconcilerQueue, mgr.GetClient(), ctrl.Log.WithName("listenerSetReconciler"))
			listenerSetStatusUpdater = listenerSetReconciler
		} else {
			setupLog.Info("ListenerSet feature is disabled, using no-op status submitter")
			listenerSetStatusUpdater = &gateway.NoopListenerSetStatusSubmitter{}
		}

		routeReconciler := gateway.NewRouteReconciler(routeReconcilerQueue, mgr.GetClient(), ctrl.Log.WithName("routeReconciler"))
		serviceReferenceCounter := referencecounter.NewServiceReferenceCounter()
		certDiscovery := certs.NewACMCertDiscovery(cloud.ACM(), controllerCFG.IngressConfig.AllowedCertificateAuthorityARNs, false, ctrl.Log.WithName("gateway-cert-discovery"))

		gwControllerConfig := &gatewayControllerConfig{
			cloud:                    cloud,
			k8sClient:                mgr.GetClient(),
			controllerCFG:            controllerCFG,
			finalizerManager:         finalizerManager,
			sgReconciler:             sgReconciler,
			sgManager:                sgManager,
			elbv2TaggingManager:      elbv2TaggingManager,
			subnetResolver:           subnetResolver,
			vpcInfoProvider:          vpcInfoProvider,
			backendSGProvider:        backendSGProvider,
			sgResolver:               sgResolver,
			metricsCollector:         lbcMetricsCollector,
			reconcileCounters:        reconcileCounters,
			networkingManager:        networkingManager,
			serviceReferenceCounter:  serviceReferenceCounter,
			targetGroupCollector:     targetGroupCollector,
			targetGroupARNMapper:     tgArnMapper,
			certDiscovery:            certDiscovery,
			listenerSetStatusUpdater: listenerSetStatusUpdater,
		}

		enabledControllers := sets.Set[string]{}

		routeLoaderCreator := sync.OnceValue(func() routeutils.Loader {
			return routeutils.NewLoader(mgr.GetClient(), routeReconciler, controllerCFG.FeatureGates, mgr.GetLogger().WithName("gateway-route-loader"))
		})

		// Setup NLB Gateway controller if enabled
		if nlbGatewayEnabled {
			gwControllerConfig.routeLoader = routeLoaderCreator()
			if err := setupGatewayController(ctx, mgr, gwControllerConfig, gateway_constants.NLBGatewayController, nil); err != nil {
				setupLog.Error(err, "failed to setup NLB Gateway controller")
				os.Exit(1)
			}
			enabledControllers.Insert(gateway_constants.NLBGatewayController)
		}

		// Setup ALB Gateway controller if enabled
		if albGatewayEnabled {
			if gwControllerConfig.routeLoader == nil {
				gwControllerConfig.routeLoader = routeLoaderCreator()
			}
			if err := setupGatewayController(ctx, mgr, gwControllerConfig, gateway_constants.ALBGatewayController, clientSet); err != nil {
				setupLog.Error(err, "failed to setup ALB Gateway controller")
				os.Exit(1)
			}
			enabledControllers.Insert(gateway_constants.ALBGatewayController)
		}

		noOpSuccess := func(_, _ string) {}
		noOpFailure := func(_, _ string, _ error) {}

		gatewayClassReconciler := gateway.NewGatewayClassReconciler(
			mgr.GetClient(),
			mgr.GetEventRecorderFor(gateway_constants.GatewayClassController),
			controllerCFG,
			finalizerManager,
			enabledControllers,
			mgr.GetLogger().WithName("gatewayclass-controller"),
			noOpSuccess,
			noOpFailure,
		)

		controller, err := gatewayClassReconciler.SetupWithManager(ctx, mgr)
		if err != nil {
			setupLog.Error(err, "Unable to set up Gateway Class Manager")
			os.Exit(1)
		}

		err = gatewayClassReconciler.SetupWatches(ctx, controller, mgr, nil)
		if err != nil {
			setupLog.Error(err, "Unable to set up Gateway Class Watches")
			os.Exit(1)
		}

		loadbalancerConfigurationReconciler := gateway.NewLoadbalancerConfigurationReconciler(
			mgr.GetClient(),
			mgr.GetEventRecorderFor(gateway_constants.LoadBalancerConfigurationController),
			controllerCFG,
			finalizerManager,
			mgr.GetLogger().WithName("loadbalancerconfiguration-controller"),
			noOpSuccess,
			noOpFailure,
		)

		lbCfgController, err := loadbalancerConfigurationReconciler.SetupWithManager(ctx, mgr)
		if err != nil {
			setupLog.Error(err, "Unable to set up LoadBalancerConfiguration Manager")
			os.Exit(1)
		}

		err = loadbalancerConfigurationReconciler.SetupWatches(ctx, lbCfgController, mgr, nil)
		if err != nil {
			setupLog.Error(err, "Unable to set up LoadBalancerConfiguration Watches")
			os.Exit(1)
		}

		targetGroupConfigurationReconciler := gateway.NewTargetGroupConfigurationReconciler(
			mgr.GetClient(),
			mgr.GetEventRecorderFor(gateway_constants.TargetGroupConfigurationController),
			controllerCFG,
			serviceReferenceCounter,
			finalizerManager,
			mgr.GetLogger().WithName("targetgroupconfiguration-controller"),
			noOpSuccess,
			noOpFailure,
		)

		tgCfgController, err := targetGroupConfigurationReconciler.SetupWithManager(ctx, mgr)
		if err != nil {
			setupLog.Error(err, "Unable to set up TargetGroupConfiguration Manager")
			os.Exit(1)
		}

		err = targetGroupConfigurationReconciler.SetupWatches(ctx, tgCfgController, mgr, nil)
		if err != nil {
			setupLog.Error(err, "Unable to set up TargetGroupConfiguration Watches")
			os.Exit(1)
		}

		listenerRuleConfigurationReconciler := gateway.NewListenerRuleConfigurationReconciler(
			mgr.GetClient(),
			mgr.GetEventRecorderFor(gateway_constants.ListenerRuleConfigurationController),
			controllerCFG,
			finalizerManager,
			mgr.GetLogger().WithName("listenerruleconfiguration-controller"),
			noOpSuccess,
			noOpFailure,
		)

		listenerRuleCfgController, err := listenerRuleConfigurationReconciler.SetupWithManager(ctx, mgr)
		if err != nil {
			setupLog.Error(err, "Unable to set up ListenerRuleConfiguration Manager")
			os.Exit(1)
		}

		err = listenerRuleConfigurationReconciler.SetupWatches(ctx, listenerRuleCfgController, mgr, clientSet)
		if err != nil {
			setupLog.Error(err, "Unable to set up ListenerRuleConfiguration Watches")
			os.Exit(1)
		}

		go func() {
			setupLog.Info("starting gateway route reconciler")
			routeReconciler.Run()
		}()

		go func() {
			setupLog.Info("starting listener set reconciler")
			if listenerSetReconciler != nil {
				listenerSetReconciler.Run()
			}
		}()
	}
	// Add liveness probe
	err = mgr.AddHealthzCheck("health-ping", healthz.Ping)
	setupLog.Info("adding health check for controller")
	if err != nil {
		setupLog.Error(err, "unable add a health check")
		os.Exit(1)
	}

	// Add readiness probe
	err = mgr.AddReadyzCheck("ready-webhook", mgr.GetWebhookServer().StartedChecker())
	setupLog.Info("adding readiness check for webhook")
	if err != nil {
		setupLog.Error(err, "unable add a readiness check")
		os.Exit(1)
	}

	podReadinessGateInjector := pod_readiness.NewPodReadinessGate(controllerCFG.PodWebhookConfig,
		mgr.GetClient(), ctrl.Log.WithName("pod-readiness-gate-injector"))

	quicServerIDInjector := quic.NewQUICServerIDInjector(controllerCFG.ServerIDInjectionConfig, mgr.GetClient(), mgr.GetAPIReader(), ctrl.Log.WithName("quic-server-id-injector"))

	quicCidKeyMountInjector := quic.NewQUICCidKeyMountInjector(controllerCFG.CidKeyMountInjectionConfig, mgr.GetClient(),
		annotations.NewSuffixAnnotationParser("service.beta.kubernetes.io"), mgr.GetRESTMapper(), ctrl.Log.WithName("quic-cid-mount-injector"))

	corewebhook.NewPodReadinessGateMutator(podReadinessGateInjector, lbcMetricsCollector).SetupWithManager(mgr)
	corewebhook.NewPodServerIDMutator(quicServerIDInjector, lbcMetricsCollector).SetupWithManager(mgr)
	corewebhook.NewPodQuicCidMutator(quicCidKeyMountInjector, lbcMetricsCollector).SetupWithManager(mgr)

	// Setup ALB target control agent sidecar injector if enabled
	var targetControlAgentInjector albtargetcontrol.ALBTargetControlAgentInjector
	if controllerCFG.FeatureGates.Enabled(config.ALBTargetControlAgent) {
		targetControlAgentInjector = albtargetcontrol.NewALBTargetControlAgentInjector(
			mgr.GetClient(),
			mgr.GetAPIReader(),
			ctrl.Log.WithName(albtargetcontrol.LoggerName),
			albtargetcontrol.DefaultControllerNamespace,
		)
	}

	// Setup ALB sidecar injection webhook mutator
	if targetControlAgentInjector != nil {
		corewebhook.NewALBTargetControlAgentMutator(targetControlAgentInjector, lbcMetricsCollector).SetupWithManager(mgr)
	}
	corewebhook.NewServiceMutator(controllerCFG.ServiceConfig.LoadBalancerClass, ctrl.Log, lbcMetricsCollector).SetupWithManager(mgr)
	elbv2webhook.NewIngressClassParamsValidator(lbcMetricsCollector).SetupWithManager(mgr)
	elbv2webhook.NewTargetGroupBindingMutator(cloud.ELBV2(), ctrl.Log, lbcMetricsCollector).SetupWithManager(mgr)
	elbv2webhook.NewTargetGroupBindingValidator(mgr.GetClient(), cloud.ELBV2(), cloud.VpcID(), ctrl.Log, lbcMetricsCollector).SetupWithManager(mgr)
	networkingwebhook.NewIngressValidator(mgr.GetClient(), controllerCFG.IngressConfig, ctrl.Log, lbcMetricsCollector).SetupWithManager(mgr)

	// Setup GlobalAccelerator validator only if enabled
	if aga.IsGlobalAcceleratorControllerEnabled(controllerCFG.FeatureGates, cloud.Region()) {
		agawebhook.NewGlobalAcceleratorValidator(ctrl.Log, lbcMetricsCollector).SetupWithManager(mgr)
	}
	//+kubebuilder:scaffold:builder

	go func() {
		setupLog.Info("starting podInfo repo")
		if err := podInfoRepo.Start(ctx); err != nil {
			setupLog.Error(err, "problem running podInfo repo")
			os.Exit(1)
		}
	}()

	go func() {
		setupLog.Info("starting deferred tgb reconciler")
		deferredTGBQueue.Run()
	}()

	if err := podInfoRepo.WaitForCacheSync(ctx); err != nil {
		setupLog.Error(err, "problem wait for podInfo repo sync")
		os.Exit(1)
	}

	go func() {
		setupLog.Info("starting collect cache size")
		lbcMetricsCollector.StartCollectCacheSize(ctx)
	}()

	go func() {
		setupLog.Info("starting collect top talkers")
		lbcMetricsCollector.StartCollectTopTalkers(ctx)
	}()

	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// setupGatewayController handles the setup of both NLB and ALB gateway controllers
func setupGatewayController(ctx context.Context, mgr ctrl.Manager, cfg *gatewayControllerConfig, controllerType string, clientSet *kubernetes.Clientset) error {
	logger := ctrl.Log.WithName("controllers").WithName(controllerType)

	var reconciler gateway.Reconciler

	if controllerType != gateway_constants.ALBGatewayController && controllerType != gateway_constants.NLBGatewayController {
		return fmt.Errorf("invalid controller type: %s", controllerType)
	}

	gatewayTagPrefix := gateway_constants.NLBGatewayTagPrefix

	reconcilerCreator := gateway.NewNLBGatewayReconciler
	if controllerType == gateway_constants.ALBGatewayController {
		reconcilerCreator = gateway.NewALBGatewayReconciler
		gatewayTagPrefix = gateway_constants.ALBGatewayTagPrefix
	}

	trackingProvider := tracking.NewDefaultProvider(gatewayTagPrefix, cfg.controllerCFG.ClusterName)
	stackDeployer := deploy.NewDefaultStackDeployer(cfg.cloud, cfg.k8sClient, cfg.networkingManager, cfg.sgManager, cfg.sgReconciler, cfg.elbv2TaggingManager, cfg.controllerCFG, gatewayTagPrefix, logger, cfg.metricsCollector, controllerType, true, cfg.targetGroupCollector, controllerType == gateway_constants.NLBGatewayController)

	reconciler = reconcilerCreator(
		cfg.routeLoader,
		cfg.serviceReferenceCounter,
		cfg.cloud,
		cfg.k8sClient,
		cfg.certDiscovery,
		mgr.GetEventRecorderFor(controllerType),
		cfg.controllerCFG,
		cfg.finalizerManager,
		cfg.elbv2TaggingManager,
		trackingProvider,
		stackDeployer,
		cfg.subnetResolver,
		cfg.vpcInfoProvider,
		cfg.backendSGProvider,
		cfg.sgResolver,
		logger,
		cfg.metricsCollector,
		cfg.reconcileCounters,
		cfg.targetGroupARNMapper,
		cfg.listenerSetStatusUpdater,
		func(_, _ string) {
			// We don't track anything in this callback
		},
		func(_, _ string, err error) {
			// We don't track anything in this callback
		},
	)

	controller, err := reconciler.SetupWithManager(ctx, mgr)
	if err != nil {
		return fmt.Errorf("unable to create %s controller: %w", controllerType, err)
	}

	if err := reconciler.SetupWatches(ctx, controller, mgr, clientSet); err != nil {
		return fmt.Errorf("unable to setup watches for %s controller: %w", controllerType, err)
	}

	return nil
}

// loadControllerConfig loads the controller configuration.
func loadControllerConfig() (config.ControllerConfig, error) {
	defaultAWSThrottleCFG := throttle.NewDefaultServiceOperationsThrottleConfig()
	controllerCFG := config.ControllerConfig{
		AWSConfig: aws.CloudConfig{
			ThrottleConfig: defaultAWSThrottleCFG,
		},
		FeatureGates:           config.NewFeatureGates(),
		GatewayFinalizerConfig: config.NewDefaultGatewayFinalizerConfig(),
	}

	fs := pflag.NewFlagSet("", pflag.ExitOnError)
	controllerCFG.BindFlags(fs)

	if err := fs.Parse(os.Args); err != nil {
		return config.ControllerConfig{}, err
	}

	if err := controllerCFG.Validate(); err != nil {
		return config.ControllerConfig{}, err
	}
	return controllerCFG, nil
}

// getLoggerWithLogLevel returns logger with specific log level.
func getLoggerWithLogLevel(logLevel string) logr.Logger {
	var zapLevel zapraw.AtomicLevel
	switch logLevel {
	case "info":
		zapLevel = zapraw.NewAtomicLevelAt(zapraw.InfoLevel)
	case "debug":
		zapLevel = zapraw.NewAtomicLevelAt(zapraw.DebugLevel)
	default:
		zapLevel = zapraw.NewAtomicLevelAt(zapraw.InfoLevel)
	}

	logger := zap.New(zap.UseDevMode(false),
		zap.Level(zapLevel),
		zap.StacktraceLevel(zapraw.NewAtomicLevelAt(zapraw.FatalLevel)))
	return runtime.NewConciseLogger(logger)
}
