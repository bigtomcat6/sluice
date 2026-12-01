package configured

import "sluice/internal/outbound"

// CanonicalBaseURL validates the generic API base without credential I/O.
func CanonicalBaseURL(raw string) (string, error) {
	return checkedBaseURL(outbound.CanonicalBaseURL(raw))
}

// CanonicalModelBaseURL is the schema4 custom-provider policy. Unlike the
// generic graph policy, local model servers may use localhost or omit port 80.
func CanonicalModelBaseURL(raw string) (string, error) {
	return checkedBaseURL(outbound.CanonicalModelBaseURL(raw))
}

func checkedBaseURL(base string, ok bool) (string, error) {
	if !ok {
		return "", failure("route_url_invalid")
	}
	return base, nil
}
