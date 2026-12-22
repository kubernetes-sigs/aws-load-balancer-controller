package acm

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/config"
)

func Test_lookupDomainRole(t *testing.T) {
	entry := func(domain, role string) config.CrossAccountDNSValidation {
		return config.CrossAccountDNSValidation{Domain: domain, RoleArn: role}
	}
	tests := []struct {
		name   string
		m      config.CrossAccountDNSValidationsMap
		host   string
		want   config.CrossAccountDNSValidation
		wantOK bool
	}{
		{name: "dot boundary: notamazon.com does not match amazon.com", m: config.CrossAccountDNSValidationsMap{entry("amazon.com", "r1")}, host: "notamazon.com"},
		{name: "subdomain picks the matching suffix over an unrelated entry", m: config.CrossAccountDNSValidationsMap{entry("other.org", "r0"), entry("example.com", "r1")}, host: "a.b.example.com", want: entry("example.com", "r1"), wantOK: true},
		{name: "more specific entry wins", m: config.CrossAccountDNSValidationsMap{entry("example.com", "r1"), entry("b.example.com", "r2")}, host: "a.b.example.com", want: entry("b.example.com", "r2"), wantOK: true},
		{name: "wildcard host resolves", m: config.CrossAccountDNSValidationsMap{entry("example.com", "r1")}, host: "*.example.com", want: entry("example.com", "r1"), wantOK: true},
		{name: "trailing dot on host", m: config.CrossAccountDNSValidationsMap{entry("example.com", "r1")}, host: "app.example.com.", want: entry("example.com", "r1"), wantOK: true},
		{name: "empty host returns zero and false", m: config.CrossAccountDNSValidationsMap{entry("example.com", "r1")}, host: ""},
		{name: "whitespace-padded map domain still matches", m: config.CrossAccountDNSValidationsMap{entry("  example.com ", "r1")}, host: "app.example.com", want: entry("  example.com ", "r1"), wantOK: true},
		{name: "mixed-case host misses its lowercase entry", m: config.CrossAccountDNSValidationsMap{entry("example.com", "r1")}, host: "App.Example.com"},
		{name: "mixed-case map domain misses a lowercase host", m: config.CrossAccountDNSValidationsMap{entry("Example.com", "r1")}, host: "app.example.com"},
		{name: "nested domains: more labels wins, either map order", m: config.CrossAccountDNSValidationsMap{entry("example.com", "r1"), entry("a.example.com", "r2")}, host: "x.a.example.com", want: entry("a.example.com", "r2"), wantOK: true},
		{name: "nested domains: more labels wins, longer entry first", m: config.CrossAccountDNSValidationsMap{entry("a.example.com", "r2"), entry("example.com", "r1")}, host: "x.a.example.com", want: entry("a.example.com", "r2"), wantOK: true},
		{name: "exact host equals domain", m: config.CrossAccountDNSValidationsMap{entry("example.com", "r1")}, host: "example.com", want: entry("example.com", "r1"), wantOK: true},
		{name: "domain with more labels than host does not match", m: config.CrossAccountDNSValidationsMap{entry("a.example.com", "r1")}, host: "example.com"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := lookupDomainRole(tt.m, tt.host)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}
