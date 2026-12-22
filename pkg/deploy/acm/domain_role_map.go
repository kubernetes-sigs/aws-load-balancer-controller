package acm

import (
	"slices"
	"strings"

	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/config"
)

// lookupDomainRole returns the entry of m whose domain is the longest label-wise suffix of host.
// Like findHostedZoneID, it splits host and domain on "." and compares whole labels, so
// "notamazon.com" does not match "amazon.com". The entry with the most labels wins.
// A leading "*." on host is stripped.
// Matching is case-sensitive. Surrounding whitespace and one trailing dot are ignored on host and domain.
// Entries with an empty domain never match. Duplicate domains are rejected by
// IngressConfig.Validate at startup; if present anyway, the first one wins.
// It makes no AWS call.
func lookupDomainRole(m config.CrossAccountDNSValidationsMap, host string) (config.CrossAccountDNSValidation, bool) {
	host = normalizeDomain(strings.TrimPrefix(host, "*."))
	if host == "" {
		return config.CrossAccountDNSValidation{}, false
	}
	hostParts := strings.Split(host, ".")
	var best config.CrossAccountDNSValidation
	bestLen := 0
	for _, entry := range m {
		domain := normalizeDomain(entry.Domain)
		if domain == "" {
			continue
		}
		domainParts := strings.Split(domain, ".")
		if len(domainParts) <= bestLen || len(domainParts) > len(hostParts) {
			continue
		}
		if slices.Equal(hostParts[len(hostParts)-len(domainParts):], domainParts) {
			best, bestLen = entry, len(domainParts)
		}
	}
	return best, bestLen > 0
}

func normalizeDomain(s string) string {
	return strings.TrimSuffix(strings.TrimSpace(s), ".")
}
