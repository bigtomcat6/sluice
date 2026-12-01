package configured

import (
	"net/url"
	"strings"

	"sluice/internal/capacity"
)

func (g *Graph) UpstreamAccountExclusive() bool {
	return g != nil && g.upstreamAccountExclusive
}

// UpstreamConfig includes disabled traffic so enabling sees all live accounts.
func (g *Graph) UpstreamConfig() capacity.UpstreamConfig {
	origins := make(map[string]string, len(g.providers))
	for id, provider := range g.providers {
		origins[id] = UpstreamOrigin(provider.BaseURL)
	}
	return capacity.UpstreamConfig{AccountExclusive: g.UpstreamAccountExclusive(), ProviderUpstreams: origins}
}

// UpstreamOrigin normalizes an already validated base without DNS or alias lookup.
func UpstreamOrigin(base string) string {
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" && !(scheme == "https" && port == "443") && !(scheme == "http" && port == "80") {
		host += ":" + port
	}
	return scheme + "://" + host
}
