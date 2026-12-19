package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func Test_IngressConfig_Validate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     IngressConfig
		wantErr bool
	}{
		{
			name: "default config is valid",
			cfg: IngressConfig{
				Route53ValidationRecordRoutingPolicy: defaultRoute53ValidationRecordRoutingPolicy,
				Route53ValidationRecordWeight:        defaultRoute53ValidationRecordWeight,
			},
			wantErr: false,
		},
		{
			name: "explicit simple policy is valid regardless of weight",
			cfg: IngressConfig{
				Route53ValidationRecordRoutingPolicy: Route53RoutingPolicySimple,
				Route53ValidationRecordWeight:        0,
			},
			wantErr: false,
		},
		{
			name: "weighted policy with positive weight is valid",
			cfg: IngressConfig{
				Route53ValidationRecordRoutingPolicy: Route53RoutingPolicyWeighted,
				Route53ValidationRecordWeight:        50,
			},
			wantErr: false,
		},
		{
			name: "weighted policy with zero weight is invalid",
			cfg: IngressConfig{
				Route53ValidationRecordRoutingPolicy: Route53RoutingPolicyWeighted,
				Route53ValidationRecordWeight:        0,
			},
			wantErr: true,
		},
		{
			name: "weighted policy with negative weight is invalid",
			cfg: IngressConfig{
				Route53ValidationRecordRoutingPolicy: Route53RoutingPolicyWeighted,
				Route53ValidationRecordWeight:        -1,
			},
			wantErr: true,
		},
		{
			name: "weighted policy with weight at upper bound 255 is valid",
			cfg: IngressConfig{
				Route53ValidationRecordRoutingPolicy: Route53RoutingPolicyWeighted,
				Route53ValidationRecordWeight:        255,
			},
			wantErr: false,
		},
		{
			name: "weighted policy with weight above 255 is invalid",
			cfg: IngressConfig{
				Route53ValidationRecordRoutingPolicy: Route53RoutingPolicyWeighted,
				Route53ValidationRecordWeight:        256,
			},
			wantErr: true,
		},
		{
			name: "role ARN with a role name is valid",
			cfg: IngressConfig{
				Route53ValidationRecordRoutingPolicy: Route53RoutingPolicySimple,
				CrossAccountDNSValidationsMap:        CrossAccountDNSValidationsMap{{Domain: "example.com", RoleArn: "arn:aws:iam::123456789012:role/dns"}},
			},
			wantErr: false,
		},
		{
			name: "role ARN with a path and a role name is valid",
			cfg: IngressConfig{
				Route53ValidationRecordRoutingPolicy: Route53RoutingPolicySimple,
				CrossAccountDNSValidationsMap:        CrossAccountDNSValidationsMap{{Domain: "example.com", RoleArn: "arn:aws:iam::123456789012:role/path/dns"}},
			},
			wantErr: false,
		},
		{
			name: "role ARN without a role name is invalid",
			cfg: IngressConfig{
				Route53ValidationRecordRoutingPolicy: Route53RoutingPolicySimple,
				CrossAccountDNSValidationsMap:        CrossAccountDNSValidationsMap{{Domain: "example.com", RoleArn: "arn:aws:iam::123456789012:role/"}},
			},
			wantErr: true,
		},
		{
			name: "default role is valid",
			cfg: IngressConfig{
				Route53ValidationRecordRoutingPolicy: Route53RoutingPolicySimple,
				DefaultCrossAccountDNSValidation:     CrossAccountDNSValidation{RoleArn: "arn:aws:iam::123456789012:role/dns", ExternalID: "ext"},
			},
			wantErr: false,
		},
		{
			name: "default role that is not an ARN is invalid",
			cfg: IngressConfig{
				Route53ValidationRecordRoutingPolicy: Route53RoutingPolicySimple,
				DefaultCrossAccountDNSValidation:     CrossAccountDNSValidation{RoleArn: "central-dns"},
			},
			wantErr: true,
		},
		{
			name: "default role that is not an IAM role ARN is invalid",
			cfg: IngressConfig{
				Route53ValidationRecordRoutingPolicy: Route53RoutingPolicySimple,
				DefaultCrossAccountDNSValidation:     CrossAccountDNSValidation{RoleArn: "arn:aws:iam::123456789012:user/dns"},
			},
			wantErr: true,
		},
		{
			name: "default external ID without a default role is invalid",
			cfg: IngressConfig{
				Route53ValidationRecordRoutingPolicy: Route53RoutingPolicySimple,
				DefaultCrossAccountDNSValidation:     CrossAccountDNSValidation{ExternalID: "ext"},
			},
			wantErr: true,
		},
		{
			name: "empty default role is off",
			cfg: IngressConfig{
				Route53ValidationRecordRoutingPolicy: Route53RoutingPolicySimple,
				DefaultCrossAccountDNSValidation:     CrossAccountDNSValidation{},
			},
			wantErr: false,
		},
		{
			name: "unknown routing policy is invalid",
			cfg: IngressConfig{
				Route53ValidationRecordRoutingPolicy: "bogus",
				Route53ValidationRecordWeight:        100,
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
