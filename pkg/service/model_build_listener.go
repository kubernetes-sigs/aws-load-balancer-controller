package service

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/annotations"
	acmModel "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/acm"
	elbv2model "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/elbv2"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/shared_utils"
)

var validMultiProtocolSet = sets.New(string(elbv2model.ProtocolTCP), string(elbv2model.ProtocolUDP))

func (t *defaultModelBuildTask) buildListeners(ctx context.Context, scheme elbv2model.LoadBalancerScheme) error {
	if t.shouldUseTCPUDP() {
		return t.buildListenersWithTCPUDPSupport(ctx, scheme)
	}
	return t.buildListenersLegacy(ctx, scheme)
}

func (t *defaultModelBuildTask) buildListenersLegacy(ctx context.Context, scheme elbv2model.LoadBalancerScheme) error {
	cfg, err := t.buildListenerConfig(ctx, sets.New[int32]())
	if err != nil {
		return err
	}

	mutualAuthenticationAttributes, err := t.computeServiceMutualAuthentication(ctx)
	if err != nil {
		return err
	}

	for _, port := range t.service.Spec.Ports {
		_, err = t.buildListener(ctx, port, cfg, scheme, mutualAuthenticationAttributes[port.Port])
		if err != nil {
			return err
		}
	}
	return nil
}

func (t *defaultModelBuildTask) buildListenersWithTCPUDPSupport(ctx context.Context, scheme elbv2model.LoadBalancerScheme) error {
	// group by listener port number
	portMap := make(map[int32][]corev1.ServicePort)
	for _, port := range t.service.Spec.Ports {
		key := port.Port
		if vals, exists := portMap[key]; exists {
			portMap[key] = append(vals, port)
		} else {
			portMap[key] = []corev1.ServicePort{port}
		}
	}

	// Now calculate any multi-protocol usage.
	tcpUdpPortSet := sets.New[int32]()
	for _, servicePorts := range portMap {
		if len(servicePorts) > 1 {
			err := validateMultiProtocolUsage(servicePorts)
			if err != nil {
				return err
			}
			tcpUdpPortSet.Insert(servicePorts[0].Port)
		}
	}

	cfg, err := t.buildListenerConfig(ctx, tcpUdpPortSet)
	if err != nil {
		return err
	}

	mutualAuthenticationAttributes, err := t.computeServiceMutualAuthentication(ctx)
	if err != nil {
		return err
	}

	// Finally, build the listeners.
	// This code loops over port map 3 times! But the port map should be relatively small.
	for _, servicePorts := range portMap {
		_, err = t.buildListener(ctx, servicePorts[0], cfg, scheme, mutualAuthenticationAttributes[servicePorts[0].Port])
		if err != nil {
			return err
		}
	}

	return nil
}

func (t *defaultModelBuildTask) buildListener(ctx context.Context, port corev1.ServicePort, cfg *listenerConfig,
	scheme elbv2model.LoadBalancerScheme, mutualAuthentication *elbv2model.MutualAuthenticationAttributes,
) (*elbv2model.Listener, error) {
	if t.shouldEnableDualStackRouting() {
		targetType, err := t.buildTargetType(ctx, t.service, t.service.Annotations, port)
		if err != nil {
			return nil, err
		}
		if targetType == elbv2model.TargetTypeIP {
			return nil, errors.New("dual-stack routing is not supported with ip target type")
		}
		_, listenerProtocol, err := buildProtocols(port, cfg)
		if err != nil {
			return nil, err
		}
		actionsAnnotationExists, _, err := t.buildActionConfigViaAnnotation(t.service.Annotations, listenerProtocol, port.Port)
		if err != nil {
			return nil, err
		}
		if actionsAnnotationExists {
			return nil, errors.New("dual-stack routing annotation is incompatible with the actions annotation")
		}
	}
	lsSpec, err := t.buildListenerSpec(ctx, port, cfg, scheme, mutualAuthentication)
	if err != nil {
		return nil, err
	}
	listenerResID := fmt.Sprintf("%v", port.Port)
	// Listener must be created before buildDualStackIPv4ListenerRule so its ARN token is available for the rule spec.
	ls := elbv2model.NewListener(t.stack, listenerResID, lsSpec)
	if err := t.buildDualStackIPv4ListenerRule(ctx, ls, port, cfg, scheme); err != nil {
		return nil, err
	}
	return ls, nil
}

// buildProtocols resolves the target-group and listener protocols for a port, applying
// TCP→UDP, TLS, and QUIC upgrades from the listener config.
func buildProtocols(port corev1.ServicePort, cfg *listenerConfig) (tgProtocol, listenerProtocol elbv2model.Protocol, err error) {
	if cfg != nil && cfg.tcpUdpPortsSet.Has(port.Port) {
		tgProtocol = elbv2model.ProtocolTCP_UDP
		listenerProtocol = elbv2model.ProtocolTCP_UDP
	} else {
		tgProtocol = elbv2model.Protocol(port.Protocol)
		listenerProtocol = elbv2model.Protocol(port.Protocol)
	}

	if cfg != nil && (tgProtocol != elbv2model.ProtocolUDP && tgProtocol != elbv2model.ProtocolTCP_UDP) && len(cfg.certificates) != 0 && (cfg.tlsPortsSet.Len() == 0 ||
		cfg.tlsPortsSet.Has(port.Name) || cfg.tlsPortsSet.Has(strconv.Itoa(int(port.Port)))) {
		if cfg.backendProtocol == "ssl" {
			tgProtocol = elbv2model.ProtocolTLS
		}
		listenerProtocol = elbv2model.ProtocolTLS
	}

	if cfg != nil && (cfg.quicPortsSet.Has(port.Name) || cfg.quicPortsSet.Has(strconv.Itoa(int(port.Port)))) {
		switch listenerProtocol {
		case elbv2model.ProtocolUDP:
			tgProtocol = elbv2model.ProtocolQUIC
			listenerProtocol = elbv2model.ProtocolQUIC
			break
		case elbv2model.ProtocolTCP_UDP:
			tgProtocol = elbv2model.ProtocolTCP_QUIC
			listenerProtocol = elbv2model.ProtocolTCP_QUIC
			break
		default:
			return "", "", errors.Errorf("Unsupported QUIC upgrade for protocol %v", listenerProtocol)
		}
	}
	return tgProtocol, listenerProtocol, nil
}

func (t *defaultModelBuildTask) buildListenerSpec(ctx context.Context, port corev1.ServicePort, cfg *listenerConfig,
	scheme elbv2model.LoadBalancerScheme, mutualAuthentication *elbv2model.MutualAuthenticationAttributes,
) (elbv2model.ListenerSpec, error) {
	tgProtocol, listenerProtocol, err := buildProtocols(port, cfg)
	if err != nil {
		return elbv2model.ListenerSpec{}, err
	}

	tags, err := t.buildListenerTags(ctx)
	if err != nil {
		return elbv2model.ListenerSpec{}, err
	}

	var defaultActions []elbv2model.Action
	actionsAnnotationExists, actionCfg, err := t.buildActionConfigViaAnnotation(t.service.Annotations, listenerProtocol, port.Port)
	if err != nil {
		return elbv2model.ListenerSpec{}, err
	}

	baseSvcAnnotations := t.service.Annotations

	// If the actions annotation exists, build the enhanced backend
	if actionsAnnotationExists {
		// Load the backend services into backendServices
		err := t.enhancedBackendBuilder.Build(ctx, t.service, actionCfg, t.backendServices)
		if err != nil {
			return elbv2model.ListenerSpec{}, err
		}

		// Build the target groups
		targetGroups, err := t.buildTargetGroupTuples(ctx, listenerProtocol, port, tgProtocol, actionCfg, scheme)
		if err != nil {
			return elbv2model.ListenerSpec{}, err
		}

		// Build the default action
		defaultActions = t.buildListenerDefaultActionsViaAnnotation(actionCfg, targetGroups)
	} else {
		// For standard (non-weighted) NLB configurations, we pass nil as the base service parameter
		// as target group name uniqueness is already guaranteed by the service's own properties.
		targetGroup, err := t.buildTargetGroup(ctx, nil, t.service, baseSvcAnnotations, port, tgProtocol, scheme, "")
		if err != nil {
			return elbv2model.ListenerSpec{}, err
		}
		defaultActions = t.buildListenerDefaultActions(ctx, targetGroup)
	}

	alpnPolicy, err := t.buildListenerALPNPolicy(ctx, listenerProtocol, tgProtocol)
	if err != nil {
		return elbv2model.ListenerSpec{}, err
	}

	var sslPolicy *string
	var certificates []elbv2model.Certificate
	if listenerProtocol == elbv2model.ProtocolTLS {
		sslPolicy = cfg.sslPolicy
		certificates = cfg.certificates
	}

	lsAttributes, attributesErr := t.buildListenerAttributes(ctx, t.service.Annotations, port.Port, listenerProtocol)
	if attributesErr != nil {
		return elbv2model.ListenerSpec{}, attributesErr
	}
	if mutualAuthentication != nil && listenerProtocol != elbv2model.ProtocolTLS {
		return elbv2model.ListenerSpec{}, errors.Errorf("mutual authentication requires a TLS listener on port %d, got %s", port.Port, listenerProtocol)
	}
	return elbv2model.ListenerSpec{
		LoadBalancerARN:      t.loadBalancer.LoadBalancerARN(),
		Port:                 port.Port,
		Protocol:             listenerProtocol,
		Certificates:         certificates,
		SSLPolicy:            sslPolicy,
		ALPNPolicy:           alpnPolicy,
		DefaultActions:       defaultActions,
		MutualAuthentication: mutualAuthentication,
		Tags:                 tags,
		ListenerAttributes:   lsAttributes,
	}, nil
}

func (t *defaultModelBuildTask) buildListenerDefaultActions(_ context.Context, targetGroup *elbv2model.TargetGroup) []elbv2model.Action {
	return []elbv2model.Action{
		{
			Type: elbv2model.ActionTypeForward,
			ForwardConfig: &elbv2model.ForwardActionConfig{
				TargetGroups: []elbv2model.TargetGroupTuple{
					{
						TargetGroupARN: targetGroup.TargetGroupARN(),
					},
				},
			},
		},
	}
}

// Parse the actions annotation, if it exists
func (t *defaultModelBuildTask) buildActionConfigViaAnnotation(svcAnnotations map[string]string, protocol elbv2model.Protocol, port int32) (bool, Action, error) {
	actionCfg := Action{}
	annotationKey := fmt.Sprintf("actions.%v-%d", protocol, port)
	annotationExists, err := t.annotationParser.ParseJSONAnnotation(annotationKey, &actionCfg, svcAnnotations)
	if !annotationExists {
		return annotationExists, actionCfg, nil
	}
	if err != nil {
		return annotationExists, Action{}, err
	}
	// Validate the actionCfg
	if err := actionCfg.validate(); err != nil {
		return annotationExists, Action{}, err
	}
	return annotationExists, actionCfg, nil
}

// Builds listener default action config using the annotation, supports forwarding to weighted target groups
func (t *defaultModelBuildTask) buildListenerDefaultActionsViaAnnotation(actionCfg Action, targetGroupTuples []elbv2model.TargetGroupTuple) []elbv2model.Action {
	var stickinessCfg *elbv2model.TargetGroupStickinessConfig
	if actionCfg.ForwardConfig != nil && actionCfg.ForwardConfig.TargetGroupStickinessConfig != nil {
		stickinessCfg = &elbv2model.TargetGroupStickinessConfig{
			Enabled: actionCfg.ForwardConfig.TargetGroupStickinessConfig.Enabled,
		}
	}
	return []elbv2model.Action{
		{
			Type: elbv2model.ActionTypeForward,
			ForwardConfig: &elbv2model.ForwardActionConfig{
				TargetGroups:                targetGroupTuples,
				TargetGroupStickinessConfig: stickinessCfg,
			},
		},
	}
}

func (t *defaultModelBuildTask) buildSSLNegotiationPolicy(_ context.Context) *string {
	rawSslPolicyStr := ""
	if exists := t.annotationParser.ParseStringAnnotation(annotations.SvcLBSuffixSSLNegotiationPolicy, &rawSslPolicyStr, t.service.Annotations); exists {
		return &rawSslPolicyStr
	}
	return &t.defaultSSLPolicy
}

func (t *defaultModelBuildTask) buildListenerCertificates(_ context.Context) []elbv2model.Certificate {
	var rawCertificateARNs []string
	_ = t.annotationParser.ParseStringSliceAnnotation(annotations.SvcLBSuffixSSLCertificate, &rawCertificateARNs, t.service.Annotations)

	var certificates []elbv2model.Certificate
	for _, cert := range rawCertificateARNs {
		certificates = append(certificates, elbv2model.Certificate{CertificateARN: acmModel.NewExistingCertificate(cert).CertificateARN()})
	}
	return certificates
}

func validateTLSPortsSet(rawTLSPorts []string, ports []corev1.ServicePort) error {
	unusedPorts := make([]string, 0)

	for _, tlsPort := range rawTLSPorts {
		isPortUsed := false
		for _, portObj := range ports {
			if portObj.Name == tlsPort || strconv.Itoa(int(portObj.Port)) == tlsPort {
				isPortUsed = true
				break
			}
		}

		if !isPortUsed {
			unusedPorts = append(unusedPorts, tlsPort)
		}
	}

	if len(unusedPorts) > 0 {
		unusedPortErr := errors.Errorf("Unused port in ssl-ports annotation %v", unusedPorts)
		return unusedPortErr
	}

	return nil
}

func (t *defaultModelBuildTask) buildTLSPortsSet(_ context.Context) (sets.Set[string], error) {
	var rawTLSPorts []string

	_ = t.annotationParser.ParseStringSliceAnnotation(annotations.SvcLBSuffixSSLPorts, &rawTLSPorts, t.service.Annotations)

	err := validateTLSPortsSet(rawTLSPorts, t.service.Spec.Ports)
	if err != nil {
		return nil, err
	}

	return sets.New[string](rawTLSPorts...), nil
}

func (t *defaultModelBuildTask) buildQUICPortsSet() sets.Set[string] {
	var rawQUICPorts []string
	_ = t.annotationParser.ParseStringSliceAnnotation(annotations.SvcLBSuffixQUICEnabledPorts, &rawQUICPorts, t.service.Annotations)
	return sets.New[string](rawQUICPorts...)
}

func (t *defaultModelBuildTask) buildBackendProtocol(_ context.Context) string {
	rawBackendProtocol := ""
	_ = t.annotationParser.ParseStringAnnotation(annotations.SvcLBSuffixBEProtocol, &rawBackendProtocol, t.service.Annotations)
	return rawBackendProtocol
}

func (t *defaultModelBuildTask) buildListenerALPNPolicy(ctx context.Context, listenerProtocol elbv2model.Protocol,
	targetGroupProtocol elbv2model.Protocol,
) ([]string, error) {
	if listenerProtocol != elbv2model.ProtocolTLS {
		return nil, nil
	}
	var rawALPNPolicy string
	if exists := t.annotationParser.ParseStringAnnotation(annotations.SvcLBSuffixALPNPolicy, &rawALPNPolicy, t.service.Annotations); !exists {
		return nil, nil
	}
	switch elbv2model.ALPNPolicy(rawALPNPolicy) {
	case elbv2model.ALPNPolicyNone, elbv2model.ALPNPolicyHTTP1Only, elbv2model.ALPNPolicyHTTP2Only,
		elbv2model.ALPNPolicyHTTP2Preferred, elbv2model.ALPNPolicyHTTP2Optional:
		return []string{rawALPNPolicy}, nil
	default:
		return nil, errors.Errorf("invalid ALPN policy %v, policy must be one of [%v, %v, %v, %v, %v]",
			rawALPNPolicy, elbv2model.ALPNPolicyNone, elbv2model.ALPNPolicyHTTP1Only, elbv2model.ALPNPolicyHTTP2Only,
			elbv2model.ALPNPolicyHTTP2Optional, elbv2model.ALPNPolicyHTTP2Preferred)
	}
}

type listenerConfig struct {
	certificates    []elbv2model.Certificate
	tlsPortsSet     sets.Set[string]
	quicPortsSet    sets.Set[string]
	tcpUdpPortsSet  sets.Set[int32]
	sslPolicy       *string
	backendProtocol string
}

func (t *defaultModelBuildTask) buildListenerConfig(ctx context.Context, tcpUdpPortsSet sets.Set[int32]) (*listenerConfig, error) {
	certificates := t.buildListenerCertificates(ctx)
	tlsPortsSet, err := t.buildTLSPortsSet(ctx)
	if err != nil {
		return nil, err
	}

	quicPortsSets := t.buildQUICPortsSet()

	// QUIC CID encryption applies to QUIC target groups only, so enabling it without any
	// QUIC-enabled port is a misconfiguration; fail fast rather than silently doing nothing.
	quicCidEncryptionEnabled := false
	if _, err := t.annotationParser.ParseBoolAnnotation(annotations.SvcLBSuffixQuicCidEncryption, &quicCidEncryptionEnabled, t.service.Annotations); err != nil {
		return nil, err
	}
	if quicCidEncryptionEnabled && quicPortsSets.Len() == 0 {
		return nil, errors.Errorf("%s requires at least one QUIC-enabled port set via %s",
			annotations.SvcLBSuffixQuicCidEncryption, annotations.SvcLBSuffixQUICEnabledPorts)
	}

	backendProtocol := t.buildBackendProtocol(ctx)
	sslPolicy := t.buildSSLNegotiationPolicy(ctx)

	return &listenerConfig{
		certificates:    certificates,
		tlsPortsSet:     tlsPortsSet,
		quicPortsSet:    quicPortsSets,
		tcpUdpPortsSet:  tcpUdpPortsSet,
		sslPolicy:       sslPolicy,
		backendProtocol: backendProtocol,
	}, nil
}

// Returns a map of port to Mutual Authentication attributes
func (t *defaultModelBuildTask) computeServiceMutualAuthentication(ctx context.Context) (map[int32]*elbv2model.MutualAuthenticationAttributes, error) {
	var rawMtlsConfigString string
	if exists := t.annotationParser.ParseStringAnnotation(annotations.SvcLBSuffixMutualAuthentication, &rawMtlsConfigString, t.service.Annotations); !exists {
		return nil, nil
	}

	var annotationEntries []shared_utils.MutualAuthenticationConfig

	if err := json.Unmarshal([]byte(rawMtlsConfigString), &annotationEntries); err != nil {
		return nil, errors.Wrapf(err, "failed to parse mutualAuthentication configuration from service annotation: `%s`", rawMtlsConfigString)
	}
	if len(annotationEntries) == 0 {
		return nil, errors.Errorf("empty mutualAuthentication configuration from service annotation: `%s`", rawMtlsConfigString)
	}

	for _, annotationEntry := range annotationEntries {
		hasPort := slices.ContainsFunc(t.service.Spec.Ports, func(servicePort corev1.ServicePort) bool {
			return servicePort.Port == annotationEntry.Port
		})

		if !hasPort {
			return nil, errors.Errorf("mutualAuthentication annotation references port %d, which is not a port on service %s/%s", annotationEntry.Port, t.service.Namespace, t.service.Name)
		}
	}

	portAndMtlsAttributesMap, err := shared_utils.ParseMtlsConfigEntries(ctx, t.elbv2Client, annotationEntries, elbv2model.ProtocolTLS)
	if err != nil {
		return nil, err
	}

	return portAndMtlsAttributesMap, nil
}

func (t *defaultModelBuildTask) buildListenerTags(ctx context.Context) (map[string]string, error) {
	return t.buildAdditionalResourceTags(ctx)
}

// Build attributes for listener
func (t *defaultModelBuildTask) buildListenerAttributes(ctx context.Context, svcAnnotations map[string]string, port int32, listenerProtocol elbv2model.Protocol) ([]elbv2model.ListenerAttribute, error) {
	var rawAttributes map[string]string
	annotationKey := fmt.Sprintf("%v.%v-%v", annotations.SvcLBSuffixlsAttsAnnotationPrefix, listenerProtocol, port)
	if _, err := t.annotationParser.ParseStringMapAnnotation(annotationKey, &rawAttributes, svcAnnotations); err != nil {
		return nil, err
	}
	attributes := make([]elbv2model.ListenerAttribute, 0, len(rawAttributes))
	for attrKey, attrValue := range rawAttributes {
		attributes = append(attributes, elbv2model.ListenerAttribute{
			Key:   attrKey,
			Value: attrValue,
		})
	}
	return attributes, nil
}

func validateMultiProtocolUsage(ports []corev1.ServicePort) error {
	if len(ports) != 2 {
		return fmt.Errorf("can only merge two ports, not %d (%+v)", len(ports), ports)
	}
	for _, port := range ports {
		if !validMultiProtocolSet.Has(string(port.Protocol)) {
			return fmt.Errorf("unsupported protocol for merging: %s", port.Protocol)
		}
	}
	if ports[0].Protocol == ports[1].Protocol {
		return fmt.Errorf("protocols can't match for merging: %s", ports[0].Protocol)
	}
	return nil
}

func (t *defaultModelBuildTask) shouldUseTCPUDP() bool {
	annotationValue := t.isTCPUDPEnabledForService(t.service.Annotations)

	if annotationValue != nil {
		return *annotationValue
	}
	return t.enableTCPUDPSupport
}

func (t *defaultModelBuildTask) isTCPUDPEnabledForService(svcAnnotations map[string]string) *bool {
	var rawEnabled bool
	exists, err := t.annotationParser.ParseBoolAnnotation(annotations.SvcLBSuffixEnableTCPUDPListener, &rawEnabled, svcAnnotations)
	if !exists || err != nil {
		return nil
	}
	return &rawEnabled
}

// hasBothIPFamilies returns true when the Service explicitly lists both IPv4 and IPv6 in spec.ipFamilies.
func hasBothIPFamilies(svc *corev1.Service) bool {
	return hasIPFamily(svc, corev1.IPv4Protocol) && hasIPFamily(svc, corev1.IPv6Protocol)
}

// hasIPFamily returns true when the given IP family is present in the service's spec.ipFamilies.
func hasIPFamily(svc *corev1.Service, family corev1.IPFamily) bool {
	for _, f := range svc.Spec.IPFamilies {
		if f == family {
			return true
		}
	}
	return false
}

// shouldEnableDualStackRouting returns true when the dual-stack routing mode should be activated:
// the LB is dual-stack, the Service has both IP families, and the opt-in annotation is set.
func (t *defaultModelBuildTask) shouldEnableDualStackRouting() bool {
	var enabled bool
	exists, err := t.annotationParser.ParseBoolAnnotation(annotations.SvcLBSuffixDualStackRouting, &enabled, t.service.Annotations)
	if err != nil || !exists || !enabled {
		return false
	}
	if !isIPv6Supported(t.loadBalancer.Spec.IPAddressType) {
		t.logger.Info("dual-stack routing annotation is set but requires a dual-stack load balancer; annotation will be ignored",
			"annotation", annotations.SvcLBSuffixDualStackRouting,
			"lbIPAddressType", t.loadBalancer.Spec.IPAddressType)
		return false
	}
	if !hasBothIPFamilies(t.service) {
		t.logger.Info("dual-stack routing annotation is set but service does not have both IPv4 and IPv6 families; annotation will be ignored",
			"annotation", annotations.SvcLBSuffixDualStackRouting)
		return false
	}
	return true
}
