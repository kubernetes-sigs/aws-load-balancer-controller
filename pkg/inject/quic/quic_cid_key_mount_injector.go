package quic

import (
	"context"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	secretsstorev1 "sigs.k8s.io/secrets-store-csi-driver/apis/v1"

	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/annotations"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/k8s"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/quiccid"
)

const (
	secretsStoreCSIDriver = "secrets-store.csi.k8s.io"
	spcVolumeAttribute    = "secretProviderClass"
)

var secretProviderClassGVK = secretsstorev1.SchemeGroupVersion.WithKind("SecretProviderClass")

// encryptionTarget is a resolved (service, port) a pod backs via a QUIC-CID-encryption-enabled
// Service. port is the canonical numeric Service port, matching the identity the controller uses
// for the same SPC name. targetPort is the container-facing port it maps to.
type encryptionTarget struct {
	service    string
	port       int32
	targetPort intstr.IntOrString
}

func (t encryptionTarget) key() string { return t.service + ":" + strconv.FormatInt(int64(t.port), 10) }

// QUICCidKeyMountInjector is a pod mutator that mounts the NLB-managed QUIC CID encryption key into
// QUIC containers via a Secrets Store CSI volume.
type QUICCidKeyMountInjector interface {
	Mutate(ctx context.Context, pod *corev1.Pod) error
}

// quicCidKeyMountInjectorImpl is the concrete implementation of QUICCidKeyMountInjector.
type quicCidKeyMountInjectorImpl struct {
	config           CidKeyMountInjectionConfig
	k8sClient        client.Client
	annotationParser annotations.Parser
	restMapper       meta.RESTMapper
	logger           logr.Logger
}

// NewQUICCidKeyMountInjector constructs a new injector that mounts the QUIC CID encryption key into
// QUIC containers. It reads Services (to infer the encryption-enabled (service, port) for a pod) via
// k8sClient, and parses their annotations with annotationParser so prefix handling matches the
// controller exactly.
func NewQUICCidKeyMountInjector(config CidKeyMountInjectionConfig, k8sClient client.Client, annotationParser annotations.Parser, restMapper meta.RESTMapper, logger logr.Logger) QUICCidKeyMountInjector {
	return &quicCidKeyMountInjectorImpl{
		config:           config,
		k8sClient:        k8sClient,
		annotationParser: annotationParser,
		restMapper:       restMapper,
		logger:           logger,
	}
}

// Mutate injects the Secrets Store CSI volume, per-container mount, and key-directory env var that
// deliver the NLB-managed QUIC CID encryption key.
//
// Injection is unconditional on SecretProviderClass *existence*. The only prerequisite gate is the CSI driver's CRD: if it
// is absent the volume could never resolve
//
// Every ambiguity fails OPEN : no matching encryption Service -> skip; CRD absent -> skip; and
// NLB does not support shared-target case - MORE THAN ONE encryption Service selecting the pod ->
// skip + log a QuicKeyConflict (the webhook never guesses which key the customer meant).
func (m *quicCidKeyMountInjectorImpl) Mutate(ctx context.Context, pod *corev1.Pod) error {
	if pod.Annotations == nil {
		return nil
	}

	containerNameList, ok := pod.Annotations[annotations.QuicCidEncryptionEnabledContainersAnnotation]
	if !ok {
		// Absence of the annotation means the pod has not opted in to QUIC CID encryption at all -
		// there is nothing to mount into.
		return nil
	}
	if strings.TrimSpace(containerNameList) == "" {
		m.logger.Info("QUIC CID encryption annotation present but empty; skipping key-mount injection",
			"annotation", annotations.QuicCidEncryptionEnabledContainersAnnotation, "pod", podKey(pod))
		return nil
	}

	if !m.isSecretProviderClassCRDAvailable() {
		m.logger.Info("SecretProviderClass CRD not installed; skipping QUIC CID key-mount injection",
			"pod", podKey(pod))
		return nil
	}

	// Infer the encryption-enabled (service, port, targetPort) triples visible to this pod.
	targets, err := m.inferEncryptionTargets(ctx, pod)
	if err != nil {
		m.logger.Error(err, "failed to resolve QUIC CID encryption Service for pod; skipping key-mount injection",
			"pod", podKey(pod))
		return nil
	}
	if len(targets) == 0 {
		m.logger.Info("pod opted into QUIC CID encryption but no encryption-enabled Service selects it; starting keyless",
			"pod", podKey(pod))
		return nil
	}

	containerNameSet := sets.New(strings.Split(containerNameList, ",")...)
	m.mutatePerContainer(pod, containerNameSet, targets)
	return nil
}

// mutatePerContainer resolves each annotated container's single encryptionTarget by matching its
// declared containerPort (or named port) against the targets' resolved targetPort - the same
// Service->Pod port-routing contract Kubernetes itself defines. Zero matches starts the container
// keyless (logged); more than one match is a shared-target conflict (logged as QuicKeyConflict,
// keyless) - evaluated per container, so one container's conflict never blocks another's
// unambiguous mount.
func (m *quicCidKeyMountInjectorImpl) mutatePerContainer(pod *corev1.Pod, containerNameSet sets.Set[string], targets []encryptionTarget) {
	mutateList := func(containers []corev1.Container) {
		for i := range containers {
			cont := &containers[i]
			if !containerNameSet.Has(cont.Name) {
				continue
			}
			matches := matchingTargets(cont, targets)
			switch len(matches) {
			case 0:
				m.logger.Info("QUIC CID encryption container's declared containerPort matches no encryption target; starting keyless for this container",
					"pod", podKey(pod), "container", cont.Name)
				continue
			case 1:
				// Exactly one - proceed.
			default:
				keys := make([]string, 0, len(matches))
				for _, t := range matches {
					keys = append(keys, t.key())
				}
				m.logger.Info("QUIC CID encryption container's declared containerPort matches more than one encryption target (shared target, unsupported by NLB); refusing injection and starting keyless for this container (QuicKeyConflict)",
					"pod", podKey(pod), "container", cont.Name, "candidates", strings.Join(keys, ","))
				continue
			}

			target := matches[0]
			portStr := strconv.FormatInt(int64(target.port), 10)
			spcName := quiccid.SecretProviderClassName(target.service, portStr)
			volumeName := CidKeyVolumeNameForTarget(target.service, portStr)

			if conflictPath, ok := existingMountPath(cont, m.config.KeyMountPath, volumeName); ok {
				m.logger.Info("QUIC CID encryption container already has a volume mounted at the configured key mount path; refusing injection",
					"pod", podKey(pod), "container", cont.Name, "mountPath", m.config.KeyMountPath, "existingVolume", conflictPath)
				continue
			}

			m.ensureVolume(pod, volumeName, spcName)
			m.mutateContainerSpec(cont, volumeName)
		}
	}
	mutateList(pod.Spec.Containers)
	mutateList(pod.Spec.InitContainers)
}

// existingMountPath reports whether cont already has a volume other than expectedVolume mounted at
// mountPath.
//
// The expected volume is matched by exact name rather than by the shared CidKeyVolumeName prefix.
// Matching on the prefix would exempt any volume merely named like one of ours - including a
// user-supplied volume, or the volume generated for a different (service, port) target - and
// mutateContainerSpec would then add a second mount at the same mountPath, which the API server
// rejects with "mountPath: must be unique". Exact matching keeps repeated admission of the same pod
// idempotent while still refusing injection for anything else occupying the path.
func existingMountPath(cont *corev1.Container, mountPath string, expectedVolume string) (string, bool) {
	for _, vm := range cont.VolumeMounts {
		if vm.MountPath == mountPath && vm.Name != expectedVolume {
			return vm.Name, true
		}
	}
	return "", false
}

// matchingTargets returns every encryptionTarget whose resolved targetPort equals one of the
// container's declared ports - matched by number against ContainerPort, or by name against the
// container's own named port.
func matchingTargets(cont *corev1.Container, targets []encryptionTarget) []encryptionTarget {
	declaredPorts := sets.New[int32]()
	declaredNames := sets.New[string]()
	for _, p := range cont.Ports {
		declaredPorts.Insert(p.ContainerPort)
		if p.Name != "" {
			declaredNames.Insert(p.Name)
		}
	}
	var matches []encryptionTarget
	seen := sets.New[string]()
	for _, t := range targets {
		switch t.targetPort.Type {
		case intstr.Int:
			if !declaredPorts.Has(t.targetPort.IntVal) {
				continue
			}
		case intstr.String:
			if t.targetPort.StrVal == "" || !declaredNames.Has(t.targetPort.StrVal) {
				continue
			}
		default:
			continue
		}
		if seen.Has(t.key()) {
			continue
		}
		seen.Insert(t.key())
		matches = append(matches, t)
	}
	return matches
}

// inferEncryptionTargets returns the distinct (service, port, targetPort) triples the pod backs via
// a QUIC-CID-encryption-enabled Service - by label selector match + the
// aws-load-balancer-quic-cid-encryption/-quic-enabled-ports annotations. targetPort is resolved
// alongside the Service port so the caller can match each target to the specific container it
// should mount into.
func (m *quicCidKeyMountInjectorImpl) inferEncryptionTargets(ctx context.Context, pod *corev1.Pod) ([]encryptionTarget, error) {
	svcList := &corev1.ServiceList{}
	if err := m.k8sClient.List(ctx, svcList, client.InNamespace(pod.Namespace)); err != nil {
		return nil, err
	}

	podLabels := labels.Set(pod.Labels)
	selecting := make(map[string]*corev1.Service)
	for i := range svcList.Items {
		svc := &svcList.Items[i]
		if len(svc.Spec.Selector) == 0 {
			continue
		}
		if labels.SelectorFromSet(labels.Set(svc.Spec.Selector)).Matches(podLabels) {
			selecting[svc.Name] = svc
		}
	}

	seen := sets.New[string]()
	var targets []encryptionTarget

	for _, svc := range selecting {
		enabled := false
		exists, err := m.annotationParser.ParseBoolAnnotation(annotations.SvcLBSuffixQuicCidEncryption, &enabled, svc.Annotations)
		if err != nil {
			m.logger.Info("ignoring Service with invalid QUIC CID encryption annotation while resolving pod key mount",
				"service", svc.Namespace+"/"+svc.Name, "error", err.Error())
			continue
		}
		if !exists || !enabled {
			continue
		}
		var quicPorts []string
		m.annotationParser.ParseStringSliceAnnotation(annotations.SvcLBSuffixQUICEnabledPorts, &quicPorts, svc.Annotations)
		for _, p := range quicPorts {
			portStr := strings.TrimSpace(p)
			if portStr == "" {
				continue
			}
			svcPort, portOK := resolveServicePort(svc, portStr)
			if !portOK {
				m.logger.Info("quic-enabled-ports entry does not match any ServicePort on the Service; dropping instead of guessing",
					"service", svc.Namespace+"/"+svc.Name, "port", portStr)
				continue
			}
			t := encryptionTarget{service: svc.Name, port: svcPort.Port, targetPort: resolveTargetPort(svcPort)}
			if seen.Has(t.key()) {
				continue
			}
			seen.Insert(t.key())
			targets = append(targets, t)
		}
	}

	return targets, nil
}

// resolveServicePort resolves a port annotation entry (name or number) against the Service's
// ServicePorts. Returns ok=false if nothing matches.
func resolveServicePort(svc *corev1.Service, portStr string) (corev1.ServicePort, bool) {
	var portRef intstr.IntOrString
	if portNum, err := strconv.ParseInt(portStr, 10, 32); err == nil {
		portRef = intstr.FromInt32(int32(portNum))
	} else {
		portRef = intstr.FromString(portStr)
	}
	svcPort, err := k8s.LookupServicePort(svc, portRef)
	if err != nil {
		return corev1.ServicePort{}, false
	}
	return svcPort, true
}

// resolveTargetPort returns the container-facing port a ServicePort maps to, defaulting to the
// Service port itself when TargetPort is omitted/zero.
func resolveTargetPort(svcPort corev1.ServicePort) intstr.IntOrString {
	switch svcPort.TargetPort.Type {
	case intstr.Int:
		if svcPort.TargetPort.IntVal != 0 {
			return intstr.FromInt32(svcPort.TargetPort.IntVal)
		}
	case intstr.String:
		if svcPort.TargetPort.StrVal != "" {
			return intstr.FromString(svcPort.TargetPort.StrVal)
		}
	}
	return intstr.FromInt32(svcPort.Port)
}

// mutateContainerSpec adds the given volume's mount and the key-directory env var to a container.
func (m *quicCidKeyMountInjectorImpl) mutateContainerSpec(cont *corev1.Container, volumeName string) {
	mountPresent := false
	for _, vm := range cont.VolumeMounts {
		if vm.Name == volumeName {
			mountPresent = true
			break
		}
	}
	if !mountPresent {
		cont.VolumeMounts = append(cont.VolumeMounts, corev1.VolumeMount{
			Name:      volumeName,
			MountPath: m.config.KeyMountPath,
			ReadOnly:  true,
		})
	}

	envPresent := false
	for _, env := range cont.Env {
		if env.Name == m.config.KeyDirEnvVar {
			envPresent = true
			break
		}
	}
	if !envPresent {
		cont.Env = append(cont.Env, corev1.EnvVar{
			Name:  m.config.KeyDirEnvVar,
			Value: m.config.KeyMountPath,
		})
	}
}

// ensureVolume appends the Secrets Store CSI volume that surfaces the given SecretProviderClass
// under the given volume name
func (m *quicCidKeyMountInjectorImpl) ensureVolume(pod *corev1.Pod, volumeName, spcName string) {
	for i := range pod.Spec.Volumes {
		if pod.Spec.Volumes[i].Name == volumeName {
			return
		}
	}
	readOnly := true
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
		Name: volumeName,
		VolumeSource: corev1.VolumeSource{
			CSI: &corev1.CSIVolumeSource{
				Driver:   secretsStoreCSIDriver,
				ReadOnly: &readOnly,
				VolumeAttributes: map[string]string{
					spcVolumeAttribute: spcName,
				},
			},
		},
	})
}

// isSecretProviderClassCRDAvailable reports whether the Secrets Store CSI SecretProviderClass CRD is
// served by the cluster.
func (m *quicCidKeyMountInjectorImpl) isSecretProviderClassCRDAvailable() bool {
	_, err := m.restMapper.RESTMapping(secretProviderClassGVK.GroupKind(), secretProviderClassGVK.Version)
	return err == nil
}

func podKey(pod *corev1.Pod) string {
	if pod.Name != "" {
		return pod.Namespace + "/" + pod.Name
	}
	// On CREATE admission the name may be empty (generateName); fall back to the namespace.
	return pod.Namespace + "/<generateName:" + pod.GenerateName + ">"
}
