package config

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"os"
	"time"

	"github.com/pkg/errors"
	"github.com/spf13/pflag"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

const (
	flagMetricsBindAddr         = "metrics-bind-addr"
	flagHealthProbeBindAddr     = "health-probe-bind-addr"
	flagWebhookBindPort         = "webhook-bind-port"
	flagEnableLeaderElection    = "enable-leader-election"
	flagLeaderElectionID        = "leader-election-id"
	flagLeaderElectionNamespace = "leader-election-namespace"
	flagWatchNamespace          = "watch-namespace"
	flagNamespaceSelector       = "namespace-selector"
	flagSyncPeriod              = "sync-period"
	flagKubeconfig              = "kubeconfig"
	flagWebhookCertDir          = "webhook-cert-dir"
	flagWebhookCertName         = "webhook-cert-file"
	flagWebhookKeyName          = "webhook-key-file"
	flagKubernetesCaPemFilepath = "kube-ca-pem-filepath"

	defaultKubeconfig              = ""
	defaultLeaderElectionID        = "aws-load-balancer-controller-leader"
	defaultLeaderElectionNamespace = ""
	defaultWatchNamespace          = corev1.NamespaceAll
	defaultNamespaceSelector       = ""
	defaultMetricsAddr             = ":8080"
	defaultHealthProbeBindAddress  = ":61779"
	defaultSyncPeriod              = 10 * time.Hour
	defaultWebhookBindPort         = 9443
	// High enough QPS to fit all expected use cases. QPS=0 is not set here, because
	// client code is overriding it.
	defaultQPS = 1e6
	// High enough Burst to fit all expected use cases. Burst=0 is not set here, because
	// client code is overriding it.
	defaultBurst           = 1e6
	defaultWebhookCertDir  = ""
	defaultWebhookCertName = ""
	defaultWebhookKeyName  = ""
)

// RuntimeConfig stores the configuration for the controller-runtime
type RuntimeConfig struct {
	APIServer               string
	KubeConfig              string
	WebhookBindPort         int
	MetricsBindAddress      string
	HealthProbeBindAddress  string
	EnableLeaderElection    bool
	LeaderElectionID        string
	LeaderElectionNamespace string
	WatchNamespace          string
	// NamespaceSelector restricts which namespaces are watched using standard Kubernetes label
	// selector syntax (for example "!tenant" or "team=platform").
	NamespaceSelector       string
	SyncPeriod              time.Duration
	WebhookCertDir          string
	WebhookCertName         string
	WebhookKeyName          string
	KubernetesCaPemFilePath string
}

// BindFlags binds the command line flags to the fields in the config object
func (c *RuntimeConfig) BindFlags(fs *pflag.FlagSet) {
	fs.StringVar(&c.KubeConfig, flagKubeconfig, defaultKubeconfig,
		"Path to the kubeconfig file containing authorization and API server information.")
	fs.StringVar(&c.MetricsBindAddress, flagMetricsBindAddr, defaultMetricsAddr,
		"The address the metric endpoint binds to.")
	fs.StringVar(&c.HealthProbeBindAddress, flagHealthProbeBindAddr, defaultHealthProbeBindAddress,
		"The address the health probes binds to.")
	fs.IntVar(&c.WebhookBindPort, flagWebhookBindPort, defaultWebhookBindPort,
		"The TCP port the Webhook server binds to.")
	fs.BoolVar(&c.EnableLeaderElection, flagEnableLeaderElection, true,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	fs.StringVar(&c.LeaderElectionID, flagLeaderElectionID, defaultLeaderElectionID,
		"Name of the leader election ID to use for this controller")
	fs.StringVar(&c.LeaderElectionNamespace, flagLeaderElectionNamespace, defaultLeaderElectionNamespace,
		"Name of the leader election ID to use for this controller")
	fs.StringVar(&c.WatchNamespace, flagWatchNamespace, defaultWatchNamespace,
		"Namespace the controller watches for updates to Kubernetes objects. If empty, all namespaces are watched. Mutually exclusive with --namespace-selector.")
	fs.StringVar(&c.NamespaceSelector, flagNamespaceSelector, defaultNamespaceSelector,
		"Label selector to restrict which namespaces the controller watches. Uses standard Kubernetes label selector syntax "+
			"(e.g. '!tenant', 'team in (platform,ingress)', 'env!=production'). Mutually exclusive with --watch-namespace. "+
			"Resolved once at startup; restart the controller after namespace label changes.")
	fs.DurationVar(&c.SyncPeriod, flagSyncPeriod, defaultSyncPeriod,
		"Period at which the controller forces the repopulation of its local object stores.")
	fs.StringVar(&c.WebhookCertDir, flagWebhookCertDir, defaultWebhookCertDir, "WebhookCertDir is the directory that contains the webhook server key and certificate.")
	fs.StringVar(&c.WebhookCertName, flagWebhookCertName, defaultWebhookCertName, "WebhookCertName is the webhook server certificate name.")
	fs.StringVar(&c.WebhookKeyName, flagWebhookKeyName, defaultWebhookKeyName, "WebhookKeyName is the webhook server key name.")
	fs.StringVar(&c.KubernetesCaPemFilePath, flagKubernetesCaPemFilepath, "", "Location of Kubernetes CA file on disk.")

}

// BuildRestConfig builds the REST config for the controller runtime
func BuildRestConfig(rtCfg RuntimeConfig) (*rest.Config, error) {
	var restCFG *rest.Config
	var err error
	if rtCfg.KubeConfig == "" {
		restCFG, err = rest.InClusterConfig()
	} else {
		restCFG, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			&clientcmd.ClientConfigLoadingRules{ExplicitPath: rtCfg.KubeConfig}, &clientcmd.ConfigOverrides{}).ClientConfig()
	}
	if err != nil {
		return nil, err
	}

	restCFG.AcceptContentTypes = "application/vnd.kubernetes.protobuf,application/json"
	restCFG.QPS = defaultQPS
	restCFG.Burst = defaultBurst
	return restCFG, nil
}

// ResolveWatchedNamespaces returns the namespaces the controller should watch.
// A nil return means all namespaces. watch-namespace and namespace-selector are mutually exclusive.
func ResolveWatchedNamespaces(ctx context.Context, clientset kubernetes.Interface, rtCfg RuntimeConfig) ([]string, error) {
	hasWatchNamespace := rtCfg.WatchNamespace != corev1.NamespaceAll && rtCfg.WatchNamespace != ""
	hasNamespaceSelector := rtCfg.NamespaceSelector != ""

	if hasWatchNamespace && hasNamespaceSelector {
		return nil, errors.New("--watch-namespace and --namespace-selector are mutually exclusive")
	}

	if hasWatchNamespace {
		return []string{rtCfg.WatchNamespace}, nil
	}

	if !hasNamespaceSelector {
		return nil, nil
	}

	selector, err := labels.Parse(rtCfg.NamespaceSelector)
	if err != nil {
		return nil, errors.Wrapf(err, "invalid --namespace-selector %q", rtCfg.NamespaceSelector)
	}

	nsList, err := clientset.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, errors.Wrap(err, "failed to list namespaces for --namespace-selector")
	}

	watched := make([]string, 0, len(nsList.Items))
	for _, ns := range nsList.Items {
		if selector.Matches(labels.Set(ns.Labels)) {
			watched = append(watched, ns.Name)
		}
	}
	if len(watched) == 0 {
		return nil, errors.Errorf("--namespace-selector %q matched no namespaces", rtCfg.NamespaceSelector)
	}
	return watched, nil
}

// BuildRuntimeOptions builds the options for the controller runtime based on config.
// watchedNamespaces scopes the cache; nil or empty means all namespaces.
func BuildRuntimeOptions(rtCfg RuntimeConfig, scheme *runtime.Scheme, watchedNamespaces []string) (ctrl.Options, error) {
	baseOpts := []func(config *tls.Config){
		func(config *tls.Config) {
			config.MinVersion = tls.VersionTLS12
			config.CipherSuites = []uint16{
				// AEADs w/ ECDHE
				tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
				tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384, tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
				tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305, tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305,

				// AEADs w/o ECDHE
				tls.TLS_RSA_WITH_AES_128_GCM_SHA256,
				tls.TLS_RSA_WITH_AES_256_GCM_SHA384,
			}
		},
	}

	if rtCfg.KubernetesCaPemFilePath != "" {
		caCertPool := x509.NewCertPool()
		data, err := os.ReadFile(rtCfg.KubernetesCaPemFilePath)
		if err != nil {
			return ctrl.Options{}, err
		}
		if !caCertPool.AppendCertsFromPEM(data) {
			return ctrl.Options{}, errors.Errorf("Unable to append CA PEM to pool")
		}
		// This ensures that only the CA configured in the LBC options is allowed to invoke the webhook.
		baseOpts = append(baseOpts, func(config *tls.Config) {
			config.ClientCAs = caCertPool
			config.ClientAuth = tls.RequireAndVerifyClientCert
		})
	}

	opt := ctrl.Options{
		Scheme:                        scheme,
		HealthProbeBindAddress:        rtCfg.HealthProbeBindAddress,
		LeaderElection:                rtCfg.EnableLeaderElection,
		LeaderElectionResourceLock:    resourcelock.LeasesResourceLock,
		LeaderElectionID:              rtCfg.LeaderElectionID,
		LeaderElectionNamespace:       rtCfg.LeaderElectionNamespace,
		LeaderElectionReleaseOnCancel: true,
		Cache: cache.Options{
			SyncPeriod: &rtCfg.SyncPeriod,
		},
		Client: client.Options{
			Cache: &client.CacheOptions{
				DisableFor: []client.Object{&corev1.Secret{}},
			},
		},
		Metrics: server.Options{
			BindAddress: rtCfg.MetricsBindAddress,
		},
		WebhookServer: webhook.NewServer(webhook.Options{
			Port:     rtCfg.WebhookBindPort,
			CertDir:  rtCfg.WebhookCertDir,
			CertName: rtCfg.WebhookCertName,
			KeyName:  rtCfg.WebhookKeyName,
			TLSOpts:  baseOpts,
		}),
	}

	// cannot set DefaultNamespaces = corev1.NamespaceAll
	// https://github.com/kubernetes-sigs/controller-runtime/issues/2628
	if len(watchedNamespaces) > 0 {
		opt.Cache.DefaultNamespaces = make(map[string]cache.Config, len(watchedNamespaces))
		for _, ns := range watchedNamespaces {
			opt.Cache.DefaultNamespaces[ns] = cache.Config{}
		}
	}

	return opt, nil
}
