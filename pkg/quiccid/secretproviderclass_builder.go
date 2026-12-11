package quiccid

import (
	"fmt"
	"strconv"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	secretsstorev1 "sigs.k8s.io/secrets-store-csi-driver/apis/v1"
	"sigs.k8s.io/yaml"
)

const (
	// spcKind is the Kind of the Secrets Store CSI SecretProviderClass.
	spcKind = "SecretProviderClass"

	// spcProviderAWS is the AWS provider (ASCP) that fetches the secret from Secrets Manager.
	spcProviderAWS = "aws"

	// secretsManagerObjectType is the ASCP objectType for a Secrets Manager secret.
	secretsManagerObjectType = "secretsmanager"

	// The NLB-managed QUIC CID secret value is a JSON object {"keyMaterial","slotIndex","versionId"}.
	// Each field is extracted (via jmesPath) into its own file under these alias names in the pod's
	// CSI mount. A QUIC server (e.g. Envoy quic_lb) reads them from these files.
	QUICKeyObjectAlias   = "quic_lb_key"
	QUICSlotObjectAlias  = "quic_lb_slot"
	QUICKeyIDObjectAlias = "quic_lb_key_id"

	// jmesPath expressions selecting each field of the NLB-managed QUIC CID secret value. ASCP
	// type-asserts every jmesPath result to a Go string and rejects anything else ("Only string is
	// allowed"), so slotIndex - a JSON number - is wrapped in to_string(...); keyMaterial and
	// versionId are already strings.
	secretPathKeyMaterial = "keyMaterial"
	secretPathSlotIndex   = "to_string(slotIndex)"
	secretPathVersionID   = "versionId"

	// ASCP spec.parameters keys.
	spcParamObjects        = "objects"
	spcParamRegion         = "region"
	spcParamUsePodIdentity = "usePodIdentity"
)

// ascpSecretObject models one entry of the AWS provider "objects" parameter (a YAML string). It is
// marshaled to YAML rather than string-formatted so the extraction config is structured/testable.
type ascpSecretObject struct {
	ObjectName string              `json:"objectName"`
	ObjectType string              `json:"objectType"`
	JMESPath   []ascpJMESPathEntry `json:"jmesPath,omitempty"`
}

// ascpJMESPathEntry extracts one JSON field of the secret value into its own mounted file. ASCP
// requires the extracted value to be a string.
type ascpJMESPathEntry struct {
	Path        string `json:"path"`
	ObjectAlias string `json:"objectAlias"`
}

// SecretProviderClassName returns the name of the SecretProviderClass that delivers the QUIC CID
// encryption key for a given Service and port. It is deterministic and customer-computable.
func SecretProviderClassName(serviceName, port string) string {
	return serviceName + "-" + port + "-quic-cid"
}

// BuildSecretProviderClass constructs the SecretProviderClass that delivers the NLB-managed QUIC
// CID encryption key identified by secretArn to target pods via the AWS provider. The secret value
// is a JSON object ({keyMaterial, slotIndex, versionId}); jmesPath splits each field into its own
// mounted file. AWSCURRENT (ASCP's default stage) holds the single current key, which is all a QUIC
// server needs to stamp connection IDs; the NLB independently holds every slot key to decrypt.
//
// region is set explicitly (the controller knows the cluster region) so ASCP skips the per-mount
// node-label region lookup. usePodIdentity selects the pod's authentication mode: false = IAM Roles
// for Service Accounts (IRSA, the default), true = EKS Pod Identity.
func BuildSecretProviderClass(namespace, name, secretArn, region string, usePodIdentity bool) (*secretsstorev1.SecretProviderClass, error) {
	objects := []ascpSecretObject{
		{
			ObjectName: secretArn,
			ObjectType: secretsManagerObjectType,
			JMESPath: []ascpJMESPathEntry{
				{Path: secretPathKeyMaterial, ObjectAlias: QUICKeyObjectAlias},
				{Path: secretPathSlotIndex, ObjectAlias: QUICSlotObjectAlias},
				{Path: secretPathVersionID, ObjectAlias: QUICKeyIDObjectAlias},
			},
		},
	}
	objectsYAML, err := yaml.Marshal(objects)
	if err != nil {
		return nil, fmt.Errorf("marshaling SecretProviderClass objects: %w", err)
	}

	parameters := map[string]string{
		spcParamObjects:        string(objectsYAML),
		spcParamUsePodIdentity: strconv.FormatBool(usePodIdentity),
	}
	if region != "" {
		parameters[spcParamRegion] = region
	}

	return &secretsstorev1.SecretProviderClass{
		TypeMeta: metav1.TypeMeta{
			APIVersion: secretsstorev1.SchemeGroupVersion.String(),
			Kind:       spcKind,
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
		},
		Spec: secretsstorev1.SecretProviderClassSpec{
			Provider:   secretsstorev1.Provider(spcProviderAWS),
			Parameters: parameters,
		},
	}, nil
}
