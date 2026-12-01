package session

import (
	"net/http"
	"strings"

	"sluice/internal/store"
)

// ClientSessionHeader is OpenCode's native logical session id header. It is
// deliberately not one of sessionAliases: the aliases are affinity values that a
// parent and child session may share, while this single value is the real
// session.id. It is observation-only and never participates in IdentifyEndpoint.
const ClientSessionHeader = "x-opencode-session-id"

// ClientSessionFromHeader returns the observed logical session and true only for
// exactly one, exactly single-valued, valid header. Duplicate keys in any casing,
// repeated values, a missing header or any invalid byte contract are unknown
// (nil, false); none of them is an error, so admission and forwarding are
// unchanged.
func ClientSessionFromHeader(h http.Header) (*store.ClientSession, bool) {
	keys := 0
	var values []string
	for name, found := range h {
		if strings.EqualFold(name, ClientSessionHeader) {
			keys++
			values = append(values, found...)
		}
	}
	if keys != 1 || len(values) != 1 {
		return nil, false
	}
	if validateSessionValue(values[0]) != nil {
		return nil, false
	}
	// The header name identifies the only client it can belong to.
	return &store.ClientSession{Client: "opencode", ID: values[0]}, true
}
