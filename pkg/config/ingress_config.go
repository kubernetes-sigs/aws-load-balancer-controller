package config

import (
	"encoding/json"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/pkg/errors"
	"github.com/spf13/pflag"
)

const (
	flagIngressClass                            = "ingress-class"
	flagDisableIngressClassAnnotation           = "disable-ingress-class-annotation"
	flagDisableIngressGroupNameAnnotation       = "disable-ingress-group-name-annotation"
	flagIngressMaxConcurrentReconciles          = "ingress-max-concurrent-reconciles"
	flagTolerateNonExistentBackendService       = "tolerate-non-existent-backend-service"
	flagTolerateNonExistentBackendAction        = "tolerate-non-existent-backend-action"
	flagAllowedCAArns                           = "allowed-certificate-authority-arns"
	flagEnableACMCertificates                   = "enable-acm-certificates"
	flagDefaultPCAARN                           = "default-pca-arn"
	flagCrossAccountDNSValidationsMap           = "cross-account-dns-validations-map"
	flagDefaultCrossAccountDNSValidationRole    = "default-cross-account-dns-validation-role"
	flagDefaultCrossAccountDNSValidationExtID   = "default-cross-account-dns-validation-external-id"
	flagRoute53ValidationRecordRoutingPolicy    = "route53-validation-record-routing-policy"
	flagRoute53ValidationRecordWeight           = "route53-validation-record-weight"
	defaultIngressClass                         = "alb"
	defaultDisableIngressClassAnnotation        = false
	defaultDisableIngressGroupNameAnnotation    = false
	defaultMaxIngressConcurrentReconciles       = 3
	defaultTolerateNonExistentBackendService    = true
	defaultTolerateNonExistentBackendAction     = true
	defaultDefaultPCAArn                        = ""
	defaultCrossAccountDefaultRole              = ""
	defaultCrossAccountDefaultExtID             = ""
	defaultRoute53ValidationRecordRoutingPolicy = Route53RoutingPolicySimple
	defaultRoute53ValidationRecordWeight        = int64(100)

	// Route53RoutingPolicySimple creates one Simple record per validation CNAME.
	// Only one controller can own the record for a given name at a time; a second controller
	// creating a validation record for the same domain will fail.
	Route53RoutingPolicySimple = "simple"

	// Route53RoutingPolicyWeighted creates validation records using Route53's Weighted routing
	// policy instead, identified by this controller's cluster name. This lets multiple independent
	// LBC deployments (e.g. blue/green clusters) each own a validation record for the same domain
	// without conflicting.
	Route53RoutingPolicyWeighted = "weighted"
)

// IngressConfig contains the configurations for the Ingress controller
type IngressConfig struct {
	// Name of the Ingress class this controller satisfies.
	// If empty, all with a `kubernetes.io/ingress.class`
	// annotation of `alb` get considered.
	// Also, if empty, all ingresses without either a `kubernetes.io/ingress.class` annotation or
	// an IngressClassName get considered.
	IngressClass string

	// DisableIngressClassAnnotation specifies whether to disable new use of the `kubernetes.io/ingress.class` annotation.
	DisableIngressClassAnnotation bool

	// DisableIngressGroupNameAnnotation specifies whether to disable new use of the `alb.ingress.kubernetes.io/group.name` annotation.
	DisableIngressGroupNameAnnotation bool

	// Max concurrent reconcile loops for Ingress objects
	MaxConcurrentReconciles int

	// TolerateNonExistentBackendService specifies whether to allow rules that reference a backend service that does not
	// exist. In this case, requests to that rule will result in a 503 error.
	TolerateNonExistentBackendService bool

	// TolerateNonExistentBackendAction specifies whether to allow rules that reference a backend action that does not
	// exist. In this case, requests to that rule will result in a 503 error.
	TolerateNonExistentBackendAction bool

	// AllowedCertificateAuthoritiyARNs contains a list of all CAs to consider when discovering certificates for ingress resources
	AllowedCertificateAuthorityARNs []string

	// ACM Certificates Management feature
	DefaultPCAArn string

	// CrossAccountDNSValidationsMap maps domains to the IAM role LBC assumes to write ACM DNS validation records.
	// Empty means off.
	CrossAccountDNSValidationsMap CrossAccountDNSValidationsMap

	// DefaultCrossAccountDNSValidation names the role LBC assumes for a host that opted in to cross-account zones and
	// matches no CrossAccountDNSValidationsMap entry. Only RoleArn and ExternalID are used. Empty RoleArn means off.
	DefaultCrossAccountDNSValidation CrossAccountDNSValidation

	// Route53ValidationRecordRoutingPolicy controls the Route53 routing policy used for the DNS
	// validation records this controller creates.
	Route53ValidationRecordRoutingPolicy string

	// Route53ValidationRecordWeight is the weight assigned to this controller's validation records
	// when Route53ValidationRecordRoutingPolicy is "weighted".
	Route53ValidationRecordWeight int64
}

// CrossAccountDNSValidation names the IAM role LBC assumes to write ACM DNS validation records for a domain
// and its subdomains. ExternalID is optional.
type CrossAccountDNSValidation struct {
	Domain     string `json:"domain"`
	RoleArn    string `json:"roleArn"`
	ExternalID string `json:"externalId,omitempty"`
}

// CrossAccountDNSValidationsMap is a pflag.Value that parses a JSON list of CrossAccountDNSValidation.
type CrossAccountDNSValidationsMap []CrossAccountDNSValidation

func (r *CrossAccountDNSValidationsMap) String() string {
	if len(*r) == 0 {
		return ""
	}
	b, _ := json.Marshal(*r)
	return string(b)
}

func (r *CrossAccountDNSValidationsMap) Set(value string) error {
	if strings.TrimSpace(value) == "" {
		*r = nil
		return nil
	}
	var roles CrossAccountDNSValidationsMap
	if err := json.Unmarshal([]byte(value), &roles); err != nil {
		return errors.Wrapf(err, "%v must be a JSON list of {domain, roleArn, externalId}", flagCrossAccountDNSValidationsMap)
	}
	*r = roles
	return nil
}

func (r *CrossAccountDNSValidationsMap) Type() string {
	return "json"
}

// BindFlags binds the command line flags to the fields in the config object
func (cfg *IngressConfig) BindFlags(fs *pflag.FlagSet) {
	fs.StringVar(&cfg.IngressClass, flagIngressClass, defaultIngressClass,
		"Name of the ingress class this controller satisfies")
	fs.BoolVar(&cfg.DisableIngressClassAnnotation, flagDisableIngressClassAnnotation, defaultDisableIngressClassAnnotation,
		"Disable new usage of kubernetes.io/ingress.class annotation")
	fs.BoolVar(&cfg.DisableIngressGroupNameAnnotation, flagDisableIngressGroupNameAnnotation, defaultDisableIngressGroupNameAnnotation,
		"Disable new usage of alb.ingress.kubernetes.io/group.name annotation")
	fs.IntVar(&cfg.MaxConcurrentReconciles, flagIngressMaxConcurrentReconciles, defaultMaxIngressConcurrentReconciles,
		"Maximum number of concurrently running reconcile loops for ingress")
	fs.BoolVar(&cfg.TolerateNonExistentBackendService, flagTolerateNonExistentBackendService, defaultTolerateNonExistentBackendService,
		"Tolerate rules that specify a non-existent backend service")
	fs.BoolVar(&cfg.TolerateNonExistentBackendAction, flagTolerateNonExistentBackendAction, defaultTolerateNonExistentBackendAction,
		"Tolerate rules that specify a non-existent backend action")
	fs.StringSliceVar(&cfg.AllowedCertificateAuthorityARNs, flagAllowedCAArns, []string{}, "Specify an optional list of CA ARNs to filter on in cert discovery")
	fs.StringVar(&cfg.DefaultPCAArn, flagDefaultPCAARN, defaultDefaultPCAArn, "Default PCA ARN to use for creating ACM certificates")
	fs.Var(&cfg.CrossAccountDNSValidationsMap, flagCrossAccountDNSValidationsMap,
		`JSON list of {"domain", "roleArn", "externalId"} naming the IAM role to assume for ACM DNS validation records per domain. Empty means off`)
	fs.StringVar(&cfg.DefaultCrossAccountDNSValidation.RoleArn, flagDefaultCrossAccountDNSValidationRole, defaultCrossAccountDefaultRole,
		"IAM role ARN to assume for ACM DNS validation records of hosts that opted in to cross-account zones and match no entry of "+flagCrossAccountDNSValidationsMap+". Empty means off")
	fs.StringVar(&cfg.DefaultCrossAccountDNSValidation.ExternalID, flagDefaultCrossAccountDNSValidationExtID, defaultCrossAccountDefaultExtID,
		"Optional external ID to use when assuming the role of "+flagDefaultCrossAccountDNSValidationRole)
	fs.StringVar(&cfg.Route53ValidationRecordRoutingPolicy, flagRoute53ValidationRecordRoutingPolicy, defaultRoute53ValidationRecordRoutingPolicy,
		"Route53 routing policy to use for ACM DNS validation records this controller creates: simple(default), weighted")
	fs.Int64Var(&cfg.Route53ValidationRecordWeight, flagRoute53ValidationRecordWeight, defaultRoute53ValidationRecordWeight,
		"Weight to use for this controller's ACM DNS validation records when route53-validation-record-routing-policy is weighted")
}

// Validate validates the IngressConfigs routing options and ACM validation roles.
// Each ACM validation role entry needs a domain and an IAM role ARN, and no domain may repeat.
// Duplicates are detected ignoring case, with one trailing dot trimmed. acm's lookupDomainRole matches case-sensitively.
func (cfg *IngressConfig) Validate() error {
	switch cfg.Route53ValidationRecordRoutingPolicy {
	case Route53RoutingPolicySimple, Route53RoutingPolicyWeighted:
	default:
		return errors.Errorf("invalid value %v for %v, must be one of: %v, %v",
			cfg.Route53ValidationRecordRoutingPolicy, flagRoute53ValidationRecordRoutingPolicy, Route53RoutingPolicySimple, Route53RoutingPolicyWeighted)
	}
	if cfg.Route53ValidationRecordRoutingPolicy == Route53RoutingPolicyWeighted && (cfg.Route53ValidationRecordWeight <= 0 || cfg.Route53ValidationRecordWeight > 255) {
		return errors.Errorf("%v must be between 1 and 255 when %v is %v, got %v",
			flagRoute53ValidationRecordWeight, flagRoute53ValidationRecordRoutingPolicy, Route53RoutingPolicyWeighted, cfg.Route53ValidationRecordWeight)
	}
	seen := make(map[string]int, len(cfg.CrossAccountDNSValidationsMap))
	for i, entry := range cfg.CrossAccountDNSValidationsMap {
		domain := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(entry.Domain), "."))
		if domain == "" {
			return errors.Errorf("%v entry %d (roleArn %q): domain must not be empty", flagCrossAccountDNSValidationsMap, i, entry.RoleArn)
		}
		if err := validateRoleArn(entry.RoleArn); err != nil {
			return errors.Errorf("%v entry %d (domain %q): %v", flagCrossAccountDNSValidationsMap, i, entry.Domain, err)
		}
		if j, ok := seen[domain]; ok {
			return errors.Errorf("%v entry %d (domain %q): duplicate domain, already set by entry %d", flagCrossAccountDNSValidationsMap, i, entry.Domain, j)
		}
		seen[domain] = i
	}
	dflt := cfg.DefaultCrossAccountDNSValidation
	if dflt.RoleArn == "" && dflt.ExternalID != "" {
		return errors.Errorf("%v requires %v", flagDefaultCrossAccountDNSValidationExtID, flagDefaultCrossAccountDNSValidationRole)
	}
	if dflt.RoleArn != "" {
		if err := validateRoleArn(dflt.RoleArn); err != nil {
			return errors.Errorf("%v: %v", flagDefaultCrossAccountDNSValidationRole, err)
		}
	}
	return nil
}

func validateRoleArn(roleArn string) error {
	parsed, err := arn.Parse(roleArn)
	if err != nil {
		return errors.Errorf("roleArn %q is not a valid ARN: %v", roleArn, err)
	}
	if parsed.Service != "iam" || !strings.HasPrefix(parsed.Resource, "role/") || strings.HasSuffix(parsed.Resource, "/") {
		return errors.Errorf("roleArn %q is not an IAM role ARN", roleArn)
	}
	return nil
}
