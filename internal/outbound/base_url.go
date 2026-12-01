package outbound

import (
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var (
	dnsLabelRE    = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	numericHostRE = regexp.MustCompile(`^[0-9.]+$`)
	pathSegmentRE = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)
)

// CanonicalBaseURL validates the generic API base without credential I/O.
func CanonicalBaseURL(raw string) (string, bool) {
	return canonicalBaseURL(raw, false)
}

// CanonicalModelBaseURL is the schema4 custom-provider policy. Unlike the
// generic graph policy, local model servers may use localhost or omit port 80.
func CanonicalModelBaseURL(raw string) (string, bool) {
	return canonicalBaseURL(raw, true)
}

func canonicalBaseURL(raw string, localModels bool) (string, bool) {
	if len(raw) < 1 || len(raw) > 2048 || strings.ContainsAny(raw, "?#%\\") {
		return "", false
	}
	for _, c := range raw {
		if c < 0x21 || c > 0x7e {
			return "", false
		}
	}
	// url.Parse lowercases schemes, so inspect the raw spelling first.
	scheme, _, ok := strings.Cut(raw, "://")
	if !ok || (scheme != "https" && scheme != "http") {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != scheme || u.Host == "" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", false
	}
	host := u.Hostname()
	port := u.Port()
	bracketed := strings.HasPrefix(u.Host, "[")
	if host == "" {
		return "", false
	}
	if port != "" {
		n, e := strconv.Atoi(port)
		if e != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			return "", false
		}
	} else if strings.HasSuffix(u.Host, ":") {
		return "", false
	}
	literal := bracketed || strings.ContainsAny(host, ":[]") || numericHostRE.MatchString(host)
	local := false
	if literal {
		addr, e := netip.ParseAddr(host)
		if e != nil || addr.Zone() != "" || addr.Is4In6() || addr.String() != host || bracketed != addr.Is6() {
			return "", false
		}
		local = host == "127.0.0.1" || host == "::1"
	} else {
		if len(host) > 253 {
			return "", false
		}
		for _, label := range strings.Split(host, ".") {
			if !dnsLabelRE.MatchString(label) {
				return "", false
			}
		}
		host = strings.ToLower(host)
	}
	if scheme == "http" {
		if localModels {
			if host != "127.0.0.1" && host != "localhost" {
				return "", false
			}
		} else if !local || port == "" {
			return "", false
		}
	}
	path := strings.TrimSuffix(u.Path, "/")
	if path != "" {
		if !strings.HasPrefix(path, "/") {
			return "", false
		}
		for _, part := range strings.Split(path[1:], "/") {
			if part == "." || part == ".." || !pathSegmentRE.MatchString(part) {
				return "", false
			}
		}
	}
	if bracketed {
		host = "[" + host + "]"
	}
	if port != "" && !(scheme == "https" && port == "443") {
		host += ":" + port
	}
	return scheme + "://" + host + path, true
}
