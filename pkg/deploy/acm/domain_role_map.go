package acm

import (
	"strings"

	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/config"
)

// lookupDomainRole returns the entry of m whose domain is the longest dot-boundary suffix of host.
// A host matches a domain when it equals the domain or ends in "." + domain, so
// "notamazon.com" does not match "amazon.com". A leading "*." on host is stripped.
// Matching is case-insensitive and ignores surrounding whitespace and one trailing dot on host and domain.
// Entries with an empty domain never match. Duplicate domains are rejected by
// IngressConfig.Validate at startup; if present anyway, the first one wins.
// It makes no AWS call.
func lookupDomainRole(m config.CrossAccountDNSValidationsMap, host string) (config.CrossAccountDNSValidation, bool) {
	host = normalizeDomain(strings.TrimPrefix(host, "*."))
	if host == "" {
		return config.CrossAccountDNSValidation{}, false
	}
	var best config.CrossAccountDNSValidation
	bestLen := 0
	for _, entry := range m {
		domain := normalizeDomain(entry.Domain)
		if domain == "" || len(domain) <= bestLen {
			continue
		}
		if host == domain || strings.HasSuffix(host, "."+domain) {
			best, bestLen = entry, len(domain)
		}
	}
	return best, bestLen > 0
}

func normalizeDomain(s string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), "."))
}
