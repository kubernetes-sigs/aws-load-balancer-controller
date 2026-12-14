package quic

import (
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

func TestServerIDInjectionConfig_BindFlags_Integration(t *testing.T) {
	config := &ServerIDInjectionConfig{}
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)

	config.BindFlags(fs)

	// Test default value
	assert.Equal(t, defaultEnvironmentVariableName, config.EnvironmentVariableName)

	// Test setting custom value
	err := fs.Parse([]string{"--quic-environment-variable-name", "CUSTOM_QUIC_ID"})
	assert.NoError(t, err)
	assert.Equal(t, "CUSTOM_QUIC_ID", config.EnvironmentVariableName)
}

func TestServerIDInjectionConfig_DefaultValues(t *testing.T) {
	assert.Equal(t, "AWS_LBC_QUIC_SERVER_ID", defaultEnvironmentVariableName)
	assert.Equal(t, "quic-environment-variable-name", flagQUICEnvironmentVariableName)
}

func TestCidKeyMountInjectionConfig_BindFlags_Integration(t *testing.T) {
	config := &CidKeyMountInjectionConfig{}
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)

	config.BindFlags(fs)

	// Test default values
	assert.Equal(t, defaultCidKeyDirEnvVar, config.KeyDirEnvVar)
	assert.Equal(t, defaultCidKeyMountPath, config.KeyMountPath)

	// Test setting custom values
	err := fs.Parse([]string{
		"--quic-cid-key-dir-environment-variable-name", "CUSTOM_KEY_DIR",
		"--quic-cid-key-mount-path", "/custom/mount/path",
	})
	assert.NoError(t, err)
	assert.Equal(t, "CUSTOM_KEY_DIR", config.KeyDirEnvVar)
	assert.Equal(t, "/custom/mount/path", config.KeyMountPath)
}

func TestCidKeyMountInjectionConfig_DefaultValues(t *testing.T) {
	assert.Equal(t, "AWS_LBC_QUIC_CID_KEY_DIR", defaultCidKeyDirEnvVar)
	assert.Equal(t, "/etc/aws-lbc/quic-cid", defaultCidKeyMountPath)
	assert.Equal(t, "quic-cid-key-dir-environment-variable-name", flagQUICCidKeyDirEnvVar)
	assert.Equal(t, "quic-cid-key-mount-path", flagQUICCidKeyMountPath)
	assert.Equal(t, "aws-lbc-quic-cid", CidKeyVolumeName)
}

func TestCidKeyVolumeNameForTarget(t *testing.T) {
	// Deterministic: same (service, port) always produces the same volume name.
	assert.Equal(t, CidKeyVolumeNameForTarget("my-svc", "443"), CidKeyVolumeNameForTarget("my-svc", "443"))

	// Every generated name carries the CidKeyVolumeName prefix.
	assert.Contains(t, CidKeyVolumeNameForTarget("my-svc", "443"), CidKeyVolumeName+"-")

	// Distinct (service, port) pairs produce distinct names - no accidental collision between
	// different services, or between different ports on the same service.
	assert.NotEqual(t, CidKeyVolumeNameForTarget("svc-a", "443"), CidKeyVolumeNameForTarget("svc-b", "443"))
	assert.NotEqual(t, CidKeyVolumeNameForTarget("my-svc", "443"), CidKeyVolumeNameForTarget("my-svc", "8443"))

	// The generated name is a valid Kubernetes volume name (DNS-1123 label: lowercase alphanumeric
	// and '-' only, <= 63 chars) even though the inputs can contain characters a Service/port
	// string wouldn't otherwise constrain.
	name := CidKeyVolumeNameForTarget("my-svc", "443")
	assert.LessOrEqual(t, len(name), 63)
	assert.Regexp(t, "^[a-z0-9-]+$", name)
}
