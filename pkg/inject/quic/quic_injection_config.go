package quic

import (
	"crypto/sha256"
	"fmt"

	"github.com/spf13/pflag"
)

const (
	flagQUICEnvironmentVariableName = "quic-environment-variable-name"
	defaultEnvironmentVariableName  = "AWS_LBC_QUIC_SERVER_ID"
	flagQUICCidKeyDirEnvVar         = "quic-cid-key-dir-environment-variable-name"
	flagQUICCidKeyMountPath         = "quic-cid-key-mount-path"
	defaultCidKeyDirEnvVar          = "AWS_LBC_QUIC_CID_KEY_DIR"
	defaultCidKeyMountPath          = "/etc/aws-lbc/quic-cid"
	CidKeyVolumeName                = "aws-lbc-quic-cid"
)

// ServerIDInjectionConfig configuration for handling Server ID injection.
type ServerIDInjectionConfig struct {
	EnvironmentVariableName string
}

func (cfg *ServerIDInjectionConfig) BindFlags(fs *pflag.FlagSet) {
	fs.StringVar(&cfg.EnvironmentVariableName, flagQUICEnvironmentVariableName, defaultEnvironmentVariableName,
		`The environment variable to find the generated QUIC Server ID.`)
}

// CidKeyMountInjectionConfig configures the QUIC CID encryption key-mount injection
// performed by the pod webhook: where the Secrets Store CSI volume is mounted in each QUIC
// container and the environment variable that points the QUIC server at that directory.
type CidKeyMountInjectionConfig struct {
	KeyDirEnvVar string
	KeyMountPath string
}

func (cfg *CidKeyMountInjectionConfig) BindFlags(fs *pflag.FlagSet) {
	fs.StringVar(&cfg.KeyDirEnvVar, flagQUICCidKeyDirEnvVar, defaultCidKeyDirEnvVar,
		`The environment variable, injected into QUIC containers, holding the directory the QUIC CID encryption key is mounted at.`)
	fs.StringVar(&cfg.KeyMountPath, flagQUICCidKeyMountPath, defaultCidKeyMountPath,
		`The directory the QUIC CID encryption key is mounted at in QUIC containers.`)
}

// CidKeyVolumeNameForTarget derives the per-(service,port) CSI volume name a pod's container should
// mount for that target.
func CidKeyVolumeNameForTarget(service, port string) string {
	sum := sha256.Sum256([]byte(service + ":" + port))
	return fmt.Sprintf("%s-%x", CidKeyVolumeName, sum[:6])
}
