//go:build routertest

package catalog

import (
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"net/url"
	"os"

	"sluice/internal/configured"
	"sluice/internal/jsonstrict"
)

// The routertest overlay admits only literal loopback upstreams, so a synthetic
// test can never reach the public catalog. All failures use fixed errors with no
// input-derived text (no template key, no URL).
var (
	errOverrideRequired        = errors.New("routertest catalog override is required")
	errOverrideInvalid         = errors.New("routertest catalog override is invalid")
	errOverrideUnknownTemplate = errors.New("routertest catalog override names an unknown template")
	errOverrideNotLoopback     = errors.New("routertest catalog override must use a literal 127.0.0.1 or [::1] upstream")
	errOverrideNotRegular      = errors.New("routertest catalog override must be a regular file")
)

// maxOverrideReadBytes bounds the override file; the document is a flat map of
// short template-ID keys to loopback URLs.
const maxOverrideReadBytes = 1 << 16

// load applies the ROUTER_TEST_CATALOG override: a flat JSON object mapping an
// existing template ID to a literal loopback base URL. Only mapped templates are
// kept (uncovered ones are removed), and only the base URL can change; an
// override can never introduce a model, header, body or new template.
func load() ([]Template, error) {
	path := os.Getenv("ROUTER_TEST_CATALOG")
	if path == "" {
		return nil, errOverrideRequired
	}
	// Open once and inspect the opened descriptor. Stat-ing the path first would
	// trust stale metadata: the path can be replaced with a device or grown
	// between the check and the read. Here the descriptor's mode must be a regular
	// file, and the read is bounded at one byte past the limit so the actual
	// number of bytes is what decides acceptance.
	f, err := os.Open(path)
	if err != nil {
		return nil, errOverrideInvalid
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, errOverrideInvalid
	}
	if !info.Mode().IsRegular() {
		return nil, errOverrideNotRegular
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxOverrideReadBytes+1))
	if err != nil {
		return nil, errOverrideInvalid
	}
	if len(raw) > maxOverrideReadBytes {
		return nil, errOverrideInvalid
	}
	if err := jsonstrict.CheckNoDuplicateKeys(raw); err != nil {
		return nil, errOverrideInvalid
	}
	var override map[string]string
	if err := json.Unmarshal(raw, &override); err != nil || override == nil {
		return nil, errOverrideInvalid
	}

	known := make(map[string]bool, len(builtinTemplates))
	for _, tpl := range builtinTemplates {
		known[tpl.ID] = true
	}
	canonical := make(map[string]string, len(override))
	for id, rawURL := range override {
		if !known[id] {
			return nil, errOverrideUnknownTemplate
		}
		base, err := configured.CanonicalBaseURL(rawURL)
		if err != nil || !literalLoopback(base) {
			return nil, errOverrideNotLoopback
		}
		canonical[id] = base
	}

	out := make([]Template, 0, len(canonical))
	for _, tpl := range builtinTemplates {
		base, ok := canonical[tpl.ID]
		if !ok {
			continue
		}
		clone := cloneTemplate(tpl)
		clone.BaseURL = base
		out = append(out, clone)
	}
	return out, nil
}

// literalLoopback reports whether a canonical URL's host is the literal address
// 127.0.0.1 or ::1. CanonicalBaseURL already rejects userinfo and non-loopback
// HTTP, but an HTTPS hostname would pass, so the host is checked again here.
func literalLoopback(base string) bool {
	u, err := url.Parse(base)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if host != "127.0.0.1" && host != "::1" {
		return false
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && (addr == netip.MustParseAddr("127.0.0.1") || addr == netip.MustParseAddr("::1"))
}
