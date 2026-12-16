package quic

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/annotations"
)

const (
	testKeyDirEnvVar = "AWS_LBC_QUIC_CID_KEY_DIR"
	testKeyMountPath = "/etc/aws-lbc/quic-cid"

	encAnno   = "service.beta.kubernetes.io/aws-load-balancer-quic-cid-encryption"
	portsAnno = "service.beta.kubernetes.io/aws-load-balancer-quic-enabled-ports"
)

// restMapperWithSPC returns a RESTMapper that knows the SecretProviderClass CRD when present, and an
// empty mapper (CRD absent) otherwise.
func restMapperWithSPC(present bool) meta.RESTMapper {
	if !present {
		return meta.NewDefaultRESTMapper(nil)
	}
	rm := meta.NewDefaultRESTMapper([]schema.GroupVersion{secretProviderClassGVK.GroupVersion()})
	rm.Add(secretProviderClassGVK, meta.RESTScopeNamespace)
	return rm
}

func newTestInjector(crdPresent bool, objs ...client.Object) QUICCidKeyMountInjector {
	scheme := k8sruntime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	return NewQUICCidKeyMountInjector(
		CidKeyMountInjectionConfig{KeyDirEnvVar: testKeyDirEnvVar, KeyMountPath: testKeyMountPath},
		fakeClient,
		annotations.NewSuffixAnnotationParser("service.beta.kubernetes.io"),
		restMapperWithSPC(crdPresent),
		logr.Discard(),
	)
}

// encSvc builds a QUIC-CID-encryption-enabled Service with the given name, QUIC-enabled port(s), and
// selector. ports is the comma-separated QUIC-enabled-ports annotation value (matching portsAnno);
// each port number also gets a real corev1.ServicePort entry (TargetPort defaulting to itself, the
// standard k8s Service default for an omitted TargetPort) so resolveTargetPort has something to
// resolve against - a bare Service with no spec.Ports never matches any port downstream.
func encSvc(name, ports string, selector map[string]string) *corev1.Service {
	var svcPorts []corev1.ServicePort
	for _, p := range strings.Split(ports, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		portNum, err := strconv.ParseInt(p, 10, 32)
		if err != nil {
			continue
		}
		svcPorts = append(svcPorts, corev1.ServicePort{Port: int32(portNum)})
	}
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "ns",
			Name:      name,
			Annotations: map[string]string{
				encAnno:   "true",
				portsAnno: ports,
			},
		},
		Spec: corev1.ServiceSpec{Selector: selector, Ports: svcPorts},
	}
}

// containerSpec is a lightweight description of a container's name + declared containerPort, used
// to build pods for the per-container matching tests.
type containerSpec struct {
	name string
	port int32
}

func podWithContainers(labels, annos map[string]string, containers ...containerSpec) *corev1.Pod {
	pod := &corev1.Pod{}
	pod.Namespace = "ns"
	pod.Name = "p1"
	pod.Labels = labels
	pod.Annotations = annos
	for _, c := range containers {
		cont := corev1.Container{Name: c.name}
		if c.port != 0 {
			cont.Ports = []corev1.ContainerPort{{ContainerPort: c.port}}
		}
		pod.Spec.Containers = append(pod.Spec.Containers, cont)
	}
	return pod
}

func findVolume(pod *corev1.Pod, name string) *corev1.Volume {
	for i := range pod.Spec.Volumes {
		if pod.Spec.Volumes[i].Name == name {
			return &pod.Spec.Volumes[i]
		}
	}
	return nil
}

func containerByName(pod *corev1.Pod, name string) *corev1.Container {
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == name {
			return &pod.Spec.Containers[i]
		}
	}
	return nil
}

func hasMount(c *corev1.Container, volName string) bool {
	for _, vm := range c.VolumeMounts {
		if vm.Name == volName {
			return true
		}
	}
	return false
}

// onlyMount returns the single VolumeMount name on the container (test helper - fails the assertion
// context if there isn't exactly one, since per-container tests expect at most one mount).
func onlyMount(c *corev1.Container) (string, bool) {
	if len(c.VolumeMounts) != 1 {
		return "", false
	}
	return c.VolumeMounts[0].Name, true
}

func envValue(c *corev1.Container, name string) (string, bool) {
	for _, e := range c.Env {
		if e.Name == name {
			return e.Value, true
		}
	}
	return "", false
}

func Test_quicCidKeyMountInjector_Mutate(t *testing.T) {
	const containersAnno = annotations.QuicCidEncryptionEnabledContainersAnnotation
	appLabels := map[string]string{"app": "echo"}

	t.Run("infers svc+port from the encryption Service and injects into the QUIC container", func(t *testing.T) {
		pod := podWithContainers(appLabels, map[string]string{
			containersAnno: "app",
		}, containerSpec{name: "app", port: 443}, containerSpec{name: "sidecar"})
		inj := newTestInjector(true, encSvc("my-svc", "443", appLabels))
		assert.NoError(t, inj.Mutate(context.Background(), pod))

		expectedVolName := CidKeyVolumeNameForTarget("my-svc", "443")
		vol := findVolume(pod, expectedVolName)
		if assert.NotNil(t, vol, "expected the CSI volume to be injected") {
			assert.NotNil(t, vol.CSI)
			assert.Equal(t, secretsStoreCSIDriver, vol.CSI.Driver)
			assert.NotNil(t, vol.CSI.ReadOnly)
			assert.True(t, *vol.CSI.ReadOnly)
			assert.Equal(t, "my-svc-443-quic-cid", vol.CSI.VolumeAttributes[spcVolumeAttribute])
		}

		app := containerByName(pod, "app")
		assert.True(t, hasMount(app, expectedVolName), "QUIC container should mount the key volume")
		if v, ok := envValue(app, testKeyDirEnvVar); assert.True(t, ok) {
			assert.Equal(t, testKeyMountPath, v)
		}

		// The non-QUIC container is untouched.
		sidecar := containerByName(pod, "sidecar")
		assert.Empty(t, sidecar.VolumeMounts)
		_, ok := envValue(sidecar, testKeyDirEnvVar)
		assert.False(t, ok)
	})

	t.Run("no opt-in annotation is a no-op", func(t *testing.T) {
		pod := podWithContainers(appLabels, map[string]string{}, containerSpec{name: "app", port: 443})
		assert.NoError(t, newTestInjector(true, encSvc("my-svc", "443", appLabels)).Mutate(context.Background(), pod))
		assert.Empty(t, pod.Spec.Volumes)
		assert.Empty(t, containerByName(pod, "app").VolumeMounts)
	})

	t.Run("empty opt-in annotation value is skipped fail-open", func(t *testing.T) {
		pod := podWithContainers(appLabels, map[string]string{containersAnno: ""}, containerSpec{name: "app", port: 443})
		assert.NoError(t, newTestInjector(true, encSvc("my-svc", "443", appLabels)).Mutate(context.Background(), pod))
		assert.Empty(t, pod.Spec.Volumes, "an empty annotation value must not inject")
	})

	t.Run("fail-open when the SecretProviderClass CRD is absent", func(t *testing.T) {
		pod := podWithContainers(appLabels, map[string]string{containersAnno: "app"}, containerSpec{name: "app", port: 443})
		assert.NoError(t, newTestInjector(false, encSvc("my-svc", "443", appLabels)).Mutate(context.Background(), pod))
		assert.Empty(t, pod.Spec.Volumes, "must not inject when the CSI driver CRD is absent")
		assert.Empty(t, containerByName(pod, "app").VolumeMounts)
	})

	t.Run("no matching encryption Service -> keyless (no injection)", func(t *testing.T) {
		// Service exists but selects a different pod.
		pod := podWithContainers(appLabels, map[string]string{containersAnno: "app"}, containerSpec{name: "app", port: 443})
		other := encSvc("other-svc", "443", map[string]string{"app": "other"})
		assert.NoError(t, newTestInjector(true, other).Mutate(context.Background(), pod))
		assert.Empty(t, pod.Spec.Volumes)
	})

	t.Run("matching Service without encryption enabled -> keyless", func(t *testing.T) {
		plain := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "plain", Annotations: map[string]string{portsAnno: "443"}},
			Spec:       corev1.ServiceSpec{Selector: appLabels},
		}
		pod := podWithContainers(appLabels, map[string]string{containersAnno: "app"}, containerSpec{name: "app", port: 443})
		assert.NoError(t, newTestInjector(true, plain).Mutate(context.Background(), pod))
		assert.Empty(t, pod.Spec.Volumes)
	})

	t.Run("encryption Service with no quic-enabled-ports -> keyless", func(t *testing.T) {
		svc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "my-svc", Annotations: map[string]string{encAnno: "true"}},
			Spec:       corev1.ServiceSpec{Selector: appLabels},
		}
		pod := podWithContainers(appLabels, map[string]string{containersAnno: "app"}, containerSpec{name: "app", port: 443})
		assert.NoError(t, newTestInjector(true, svc).Mutate(context.Background(), pod))
		assert.Empty(t, pod.Spec.Volumes)
	})

	t.Run("single container whose port matches two encryption Services -> QuicKeyConflict for that container", func(t *testing.T) {
		// Both Services declare port 443, and the container's own containerPort is 443, so BOTH
		// targets match this one container - the real shared-target case.
		pod := podWithContainers(appLabels, map[string]string{containersAnno: "app"}, containerSpec{name: "app", port: 443})
		svcA := encSvc("svc-a", "443", appLabels)
		svcB := encSvc("svc-b", "443", appLabels)
		assert.NoError(t, newTestInjector(true, svcA, svcB).Mutate(context.Background(), pod))
		assert.Empty(t, pod.Spec.Volumes, "ambiguous shared-target on one container must fail open to keyless")
		assert.Empty(t, containerByName(pod, "app").VolumeMounts)
	})

	t.Run("two containers in one pod each matching a DIFFERENT target get their OWN volumes", func(t *testing.T) {
		// container-a backs svc-a:443 (its own NLB/TG), container-b backs svc-b:8443 (a different
		// NLB/TG) - this is NOT a shared-target conflict, it's two independent, unambiguous targets
		// that happen to live in the same pod.
		pod := podWithContainers(appLabels, map[string]string{containersAnno: "container-a,container-b"},
			containerSpec{name: "container-a", port: 443},
			containerSpec{name: "container-b", port: 8443},
		)
		svcA := encSvc("svc-a", "443", appLabels)
		svcB := encSvc("svc-b", "8443", appLabels)
		assert.NoError(t, newTestInjector(true, svcA, svcB).Mutate(context.Background(), pod))

		volA := CidKeyVolumeNameForTarget("svc-a", "443")
		volB := CidKeyVolumeNameForTarget("svc-b", "8443")
		assert.NotEqual(t, volA, volB, "distinct targets must get distinct volume names")
		assert.Len(t, pod.Spec.Volumes, 2, "expected one CSI volume per distinct target")

		contA := containerByName(pod, "container-a")
		if name, ok := onlyMount(contA); assert.True(t, ok, "container-a should have exactly one mount") {
			assert.Equal(t, volA, name)
		}
		contB := containerByName(pod, "container-b")
		if name, ok := onlyMount(contB); assert.True(t, ok, "container-b should have exactly one mount") {
			assert.Equal(t, volB, name)
		}

		volAObj := findVolume(pod, volA)
		if assert.NotNil(t, volAObj) {
			assert.Equal(t, "svc-a-443-quic-cid", volAObj.CSI.VolumeAttributes[spcVolumeAttribute])
		}
		volBObj := findVolume(pod, volB)
		if assert.NotNil(t, volBObj) {
			assert.Equal(t, "svc-b-8443-quic-cid", volBObj.CSI.VolumeAttributes[spcVolumeAttribute])
		}
	})

	t.Run("container whose declared port matches no target starts keyless, unrelated container unaffected", func(t *testing.T) {
		pod := podWithContainers(appLabels, map[string]string{containersAnno: "container-a,container-b"},
			containerSpec{name: "container-a", port: 443},
			containerSpec{name: "container-b", port: 9999}, // no target maps to 9999
		)
		svcA := encSvc("svc-a", "443", appLabels)
		assert.NoError(t, newTestInjector(true, svcA).Mutate(context.Background(), pod))

		contA := containerByName(pod, "container-a")
		assert.Len(t, contA.VolumeMounts, 1, "container-a's port matches the only target")
		contB := containerByName(pod, "container-b")
		assert.Empty(t, contB.VolumeMounts, "container-b's port matches no target; stays keyless")
	})

	t.Run("no matching container leaves no orphan volume", func(t *testing.T) {
		pod := podWithContainers(appLabels, map[string]string{containersAnno: "does-not-exist"}, containerSpec{name: "app", port: 443})
		assert.NoError(t, newTestInjector(true, encSvc("my-svc", "443", appLabels)).Mutate(context.Background(), pod))
		assert.Empty(t, pod.Spec.Volumes, "no container named in the annotation matched, so no volume should be added")
	})

	t.Run("idempotent across repeated admission", func(t *testing.T) {
		pod := podWithContainers(appLabels, map[string]string{containersAnno: "app"}, containerSpec{name: "app", port: 443})
		inj := newTestInjector(true, encSvc("my-svc", "443", appLabels))
		assert.NoError(t, inj.Mutate(context.Background(), pod))
		assert.NoError(t, inj.Mutate(context.Background(), pod))

		assert.Len(t, pod.Spec.Volumes, 1)
		app := containerByName(pod, "app")
		assert.Len(t, app.VolumeMounts, 1)
		assert.Len(t, app.Env, 1)
	})

	t.Run("mutates init containers too", func(t *testing.T) {
		pod := podWithContainers(appLabels, map[string]string{containersAnno: "init-app"})
		pod.Spec.InitContainers = []corev1.Container{{Name: "init-app", Ports: []corev1.ContainerPort{{ContainerPort: 443}}}}
		assert.NoError(t, newTestInjector(true, encSvc("my-svc", "443", appLabels)).Mutate(context.Background(), pod))
		expectedVolName := CidKeyVolumeNameForTarget("my-svc", "443")
		assert.NotNil(t, findVolume(pod, expectedVolName))
		assert.True(t, hasMount(&pod.Spec.InitContainers[0], expectedVolName))
	})

	t.Run("gateway-backed Service (no TargetGroupConfiguration present at all) resolves via the same annotation path", func(t *testing.T) {
		// The Gateway path does not require a TargetGroupConfiguration or TCPRoute to
		// exist - a Service carrying the same encryption + port annotations as the plain
		// LoadBalancer-type case resolves identically, regardless of what (if anything) fronts it.
		pod := podWithContainers(appLabels, map[string]string{containersAnno: "app"}, containerSpec{name: "app", port: 443})
		svc := encSvc("gw-svc", "443", appLabels) // ClusterIP-shaped Service, no LB-type needed
		assert.NoError(t, newTestInjector(true, svc).Mutate(context.Background(), pod))
		expectedVolName := CidKeyVolumeNameForTarget("gw-svc", "443")
		vol := findVolume(pod, expectedVolName)
		if assert.NotNil(t, vol) {
			assert.Equal(t, "gw-svc-443-quic-cid", vol.CSI.VolumeAttributes[spcVolumeAttribute])
		}
	})

	t.Run("container already has a different volume mounted at the key path -> refuse injection, start keyless (regression for PR #10 comment #5)", func(t *testing.T) {
		// Injecting unconditionally would produce two VolumeMounts at the same MountPath,
		// which the API server rejects at admission.
		pod := podWithContainers(appLabels, map[string]string{containersAnno: "app"}, containerSpec{name: "app", port: 443})
		app := containerByName(pod, "app")
		app.VolumeMounts = []corev1.VolumeMount{{Name: "customer-owned-volume", MountPath: testKeyMountPath}}
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: "customer-owned-volume"})

		assert.NoError(t, newTestInjector(true, encSvc("my-svc", "443", appLabels)).Mutate(context.Background(), pod))

		assert.Len(t, app.VolumeMounts, 1, "the customer's existing mount must be left alone, and no second mount added")
		assert.Equal(t, "customer-owned-volume", app.VolumeMounts[0].Name)
		_, hasEnv := envValue(app, testKeyDirEnvVar)
		assert.False(t, hasEnv, "the key-dir env var must not be injected either, since the container stays keyless")
		assert.Len(t, pod.Spec.Volumes, 1, "no CSI volume should be added to the pod")
	})

	t.Run("container re-admitted with its OWN previously-injected mount at the key path is not treated as a conflict", func(t *testing.T) {
		// existingMountPath must not flag the injector's own volume as a foreign conflict on re-admission.
		pod := podWithContainers(appLabels, map[string]string{containersAnno: "app"}, containerSpec{name: "app", port: 443})
		inj := newTestInjector(true, encSvc("my-svc", "443", appLabels))
		assert.NoError(t, inj.Mutate(context.Background(), pod))
		assert.NoError(t, inj.Mutate(context.Background(), pod)) // second admission, same pod object

		app := containerByName(pod, "app")
		assert.Len(t, app.VolumeMounts, 1, "re-admission must not be treated as a foreign conflict against its own mount")
		expectedVolName := CidKeyVolumeNameForTarget("my-svc", "443")
		assert.Equal(t, expectedVolName, app.VolumeMounts[0].Name)
	})

	t.Run("foreign volume merely sharing the key-volume name prefix is still a conflict", func(t *testing.T) {
		// A prefix match would exempt this volume and a second mount would be added at the same
		// mountPath, which the API server rejects. Only the exact expected volume name is exempt.
		foreignName := CidKeyVolumeName + "-customer-supplied"
		pod := podWithContainers(appLabels, map[string]string{containersAnno: "app"}, containerSpec{name: "app", port: 443})
		app := containerByName(pod, "app")
		app.VolumeMounts = []corev1.VolumeMount{{Name: foreignName, MountPath: testKeyMountPath}}
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: foreignName})

		assert.NoError(t, newTestInjector(true, encSvc("my-svc", "443", appLabels)).Mutate(context.Background(), pod))

		assert.Len(t, app.VolumeMounts, 1, "no second mount may be added at the same mountPath")
		assert.Equal(t, foreignName, app.VolumeMounts[0].Name)
		assert.Len(t, pod.Spec.Volumes, 1, "no CSI volume should be added to the pod")
	})

	t.Run("volume generated for a different target at the key path is a conflict", func(t *testing.T) {
		// Same shape as above, but the occupying volume is one the injector itself would generate
		// for another (service, port) pair. It is still not this container's expected volume.
		otherTargetVol := CidKeyVolumeNameForTarget("other-svc", "8443")
		pod := podWithContainers(appLabels, map[string]string{containersAnno: "app"}, containerSpec{name: "app", port: 443})
		app := containerByName(pod, "app")
		app.VolumeMounts = []corev1.VolumeMount{{Name: otherTargetVol, MountPath: testKeyMountPath}}
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: otherTargetVol})

		assert.NoError(t, newTestInjector(true, encSvc("my-svc", "443", appLabels)).Mutate(context.Background(), pod))

		assert.Len(t, app.VolumeMounts, 1)
		assert.Equal(t, otherTargetVol, app.VolumeMounts[0].Name)
		assert.Len(t, pod.Spec.Volumes, 1)
	})
}

func Test_resolveTargetPort(t *testing.T) {
	svc := &corev1.Service{
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{
			{Port: 443, TargetPort: intstr.FromInt32(8443)},
			{Port: 80},
			{Port: 9090, TargetPort: intstr.FromString("quic-http3")},
		}},
	}
	assert.Equal(t, intstr.FromInt32(8443), resolveTargetPort(svc.Spec.Ports[0]))
	assert.Equal(t, intstr.FromInt32(80), resolveTargetPort(svc.Spec.Ports[1]))
	assert.Equal(t, intstr.FromString("quic-http3"), resolveTargetPort(svc.Spec.Ports[2]))

	t.Run("zero TargetPort defaults to the Service port", func(t *testing.T) {
		zeroTP := corev1.ServicePort{Port: 443, TargetPort: intstr.FromInt32(0)}
		assert.Equal(t, intstr.FromInt32(443), resolveTargetPort(zeroTP))
	})
}

func Test_resolveServicePort(t *testing.T) {
	svc := &corev1.Service{
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{
			{Port: 443, TargetPort: intstr.FromInt32(8443)},
			{Port: 9090, Name: "http3", TargetPort: intstr.FromString("quic-http3")},
		}},
	}

	t.Run("name resolves same as its numeric equivalent", func(t *testing.T) {
		byName, ok := resolveServicePort(svc, "http3")
		assert.True(t, ok)
		assert.Equal(t, int32(9090), byName.Port)

		byNumber, ok := resolveServicePort(svc, "9090")
		assert.True(t, ok)
		assert.Equal(t, byName, byNumber)
	})

	t.Run("no matching port returns ok=false", func(t *testing.T) {
		_, ok := resolveServicePort(svc, "9999")
		assert.False(t, ok)
	})

	t.Run("no matching name returns ok=false", func(t *testing.T) {
		_, ok := resolveServicePort(svc, "not-a-real-name")
		assert.False(t, ok)
	})
}

func Test_matchingTargets_namedPort(t *testing.T) {
	targets := []encryptionTarget{
		{service: "qlearn-encrypted-svc", port: 9090, targetPort: intstr.FromString("quic-http3")},
	}

	t.Run("container with matching named port matches", func(t *testing.T) {
		cont := &corev1.Container{Ports: []corev1.ContainerPort{{Name: "quic-http3", ContainerPort: 8443}}}
		matches := matchingTargets(cont, targets)
		assert.Len(t, matches, 1)
		assert.Equal(t, "qlearn-encrypted-svc", matches[0].service)
	})

	t.Run("container with a different named port does not match", func(t *testing.T) {
		cont := &corev1.Container{Ports: []corev1.ContainerPort{{Name: "other", ContainerPort: 8443}}}
		assert.Empty(t, matchingTargets(cont, targets))
	})

	t.Run("container with an unnamed port matching the numeric Service port does not false-match a named target", func(t *testing.T) {
		cont := &corev1.Container{Ports: []corev1.ContainerPort{{ContainerPort: 9090}}}
		assert.Empty(t, matchingTargets(cont, targets))
	})
}

func Test_CidKeyVolumeNameForTarget(t *testing.T) {
	a := CidKeyVolumeNameForTarget("svc-a", "443")
	b := CidKeyVolumeNameForTarget("svc-b", "443")
	c := CidKeyVolumeNameForTarget("svc-a", "8443")
	assert.NotEqual(t, a, b)
	assert.NotEqual(t, a, c)
	assert.Equal(t, a, CidKeyVolumeNameForTarget("svc-a", "443"), "deterministic for the same input")
	assert.LessOrEqual(t, len(a), 63, "must be a valid DNS-1123 label length")
}
