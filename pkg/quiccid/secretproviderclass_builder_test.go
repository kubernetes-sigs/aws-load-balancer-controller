package quiccid

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	secretsstorev1 "sigs.k8s.io/secrets-store-csi-driver/apis/v1"
	"sigs.k8s.io/yaml"
)

func TestBuildSecretProviderClass(t *testing.T) {
	const secretArn = "arn:aws:secretsmanager:us-east-1:123456789012:secret:elasticloadbalancing-nlb!q57cfe718223e1c9f-rML3rD"

	// The objects block is derived solely from secretArn, so it is identical across cases. It is
	// asserted structurally (round-tripped through yaml) rather than by string match.
	wantObjects := []ascpSecretObject{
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

	tests := []struct {
		name           string
		namespace      string
		spcName        string
		region         string
		usePodIdentity bool
		// wantParams is the expected spec.parameters WITHOUT the "objects" key (asserted separately).
		wantParams map[string]string
	}{
		{
			name:           "IRSA with region",
			namespace:      "app-ns",
			spcName:        "my-tgb-quic-cid",
			region:         "us-east-1",
			usePodIdentity: false,
			wantParams: map[string]string{
				spcParamRegion:         "us-east-1",
				spcParamUsePodIdentity: "false",
			},
		},
		{
			name:           "Pod Identity with region",
			namespace:      "other-ns",
			spcName:        "tgb2-quic-cid",
			region:         "us-west-2",
			usePodIdentity: true,
			wantParams: map[string]string{
				spcParamRegion:         "us-west-2",
				spcParamUsePodIdentity: "true",
			},
		},
		{
			name:           "empty region omits the region parameter",
			namespace:      "app-ns",
			spcName:        "my-tgb-quic-cid",
			region:         "",
			usePodIdentity: false,
			wantParams: map[string]string{
				spcParamUsePodIdentity: "false",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spc, err := BuildSecretProviderClass(tt.namespace, tt.spcName, secretArn, tt.region, tt.usePodIdentity)
			require.NoError(t, err)
			require.NotNil(t, spc)

			// GVK + object metadata.
			assert.Equal(t, spcKind, spc.Kind)
			assert.Equal(t, secretsstorev1.SchemeGroupVersion.String(), spc.APIVersion)
			assert.Equal(t, tt.namespace, spc.Namespace)
			assert.Equal(t, tt.spcName, spc.Name)

			// Provider.
			assert.EqualValues(t, spcProviderAWS, spc.Spec.Provider)

			// Non-objects parameters compared exactly (region absent when empty).
			gotParams := map[string]string{}
			for k, v := range spc.Spec.Parameters {
				if k != spcParamObjects {
					gotParams[k] = v
				}
			}
			assert.Equal(t, tt.wantParams, gotParams)

			// objects is a marshaled YAML document; compare it structurally.
			require.Contains(t, spc.Spec.Parameters, spcParamObjects)
			var gotObjects []ascpSecretObject
			require.NoError(t, yaml.Unmarshal([]byte(spc.Spec.Parameters[spcParamObjects]), &gotObjects))
			assert.Equal(t, wantObjects, gotObjects)

			// Guard the exact jmesPath expressions. slotIndex is a JSON number in the NLB-managed
			// secret, so it MUST be to_string-wrapped: ASCP type-asserts every result to string and
			// rejects a bare number with "Only string is allowed".
			require.Len(t, gotObjects, 1)
			require.Len(t, gotObjects[0].JMESPath, 3)
			assert.Equal(t, "keyMaterial", gotObjects[0].JMESPath[0].Path)
			assert.Equal(t, "to_string(slotIndex)", gotObjects[0].JMESPath[1].Path)
			assert.Equal(t, "versionId", gotObjects[0].JMESPath[2].Path)
		})
	}
}
