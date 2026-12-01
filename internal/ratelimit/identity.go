package ratelimit

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"io"
	"net/http"
	"strings"
)

const (
	chatEndpoint      = "/v1/chat/completions"
	responsesEndpoint = "/v1/responses"
)

// finalIdentity validates the official destination and returns its normalized
// endpoint plus a keyed digest of the final request identity. The raw identity
// never leaves this function.
func finalIdentity(secret []byte, req *http.Request) (endpoint, digest string, ok bool) {
	if req == nil || req.URL == nil {
		return "", "", false
	}
	u := req.URL
	if !strings.EqualFold(u.Scheme, "https") || u.Opaque != "" || u.User != nil ||
		u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Host == "" ||
		strings.Contains(u.Host, "%") || strings.HasSuffix(u.Host, ":") {
		return "", "", false
	}
	if host, port, ok := officialHostPort(u.Host); !ok || host != "api.openai.com" || port != "" && port != "443" {
		return "", "", false
	}
	if req.Host != "" {
		host, port, ok := officialHostPort(req.Host)
		if !ok || host != "api.openai.com" || port != "" && port != "443" {
			return "", "", false
		}
	}
	switch u.Path {
	case chatEndpoint, responsesEndpoint:
		endpoint = u.Path
	default:
		return "", "", false
	}
	authorization, present, valid := oneIdentityHeader(req.Header, "Authorization")
	if !present || !valid || len(authorization) <= len("Bearer ") || !strings.EqualFold(authorization[:len("Bearer ")], "Bearer ") {
		return "", "", false
	}
	key := authorization[len("Bearer "):]
	if key == "" || strings.TrimSpace(key) != key || strings.ContainsAny(key, " \t\r\n,") {
		return "", "", false
	}
	organization, organizationPresent, organizationValid := oneIdentityHeader(req.Header, "OpenAI-Organization")
	project, projectPresent, projectValid := oneIdentityHeader(req.Header, "OpenAI-Project")
	if !organizationValid || !projectValid {
		return "", "", false
	}
	mac := hmac.New(sha256.New, secret)
	writeIdentityField(mac, authorization, true)
	writeIdentityField(mac, organization, organizationPresent)
	writeIdentityField(mac, project, projectPresent)
	return endpoint, string(mac.Sum(nil)), true
}

func officialHostPort(raw string) (host, port string, ok bool) {
	if strings.ContainsAny(raw, "/?#@") {
		return "", "", false
	}
	host, port = raw, ""
	if i := strings.LastIndexByte(raw, ':'); i >= 0 {
		host, port = raw[:i], raw[i+1:]
		if port == "" {
			return "", "", false
		}
	}
	if host == "" {
		return "", "", false
	}
	return strings.ToLower(host), port, true
}

// oneIdentityHeader reports presence separately from validity so an omitted
// optional header stays distinct from a malformed one.
func oneIdentityHeader(header http.Header, name string) (value string, present, valid bool) {
	var values []string
	keys := 0
	for key, field := range header {
		if strings.EqualFold(key, name) {
			keys++
			values = append(values, field...)
		}
	}
	if keys == 0 {
		return "", false, true
	}
	if keys != 1 || len(values) != 1 || values[0] == "" || strings.ContainsAny(values[0], "\x00\r\n") {
		return "", true, false
	}
	return values[0], true, true
}

func writeIdentityField(w io.Writer, value string, present bool) {
	var marker [1]byte
	if present {
		marker[0] = 1
	}
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(value)))
	_, _ = w.Write(marker[:])
	_, _ = w.Write(size[:])
	_, _ = io.WriteString(w, value)
}
