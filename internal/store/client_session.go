package store

// ClientSession is the narrow, observation-only logical client session bound to
// one admitted request. It is never routing identity: the caller-supplied
// session HMAC remains the only key for bindings, and this value never changes
// admission, forwarding or attribution. OpenCode's native x-opencode-session-id
// is the real session id; its affinity aliases can be shared by a parent and a
// child, so they are not recorded here.
type ClientSession struct{ Client, ID string }

// validClientSessionID is the exact persisted contract for the logical id:
// 1..256 printable ASCII bytes without a comma. Only a single header value that
// already met this contract is ever passed inward, so a stored value can always
// be compared and displayed verbatim.
func validClientSessionID(s string) bool {
	if len(s) < 1 || len(s) > 256 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e || s[i] == ',' {
			return false
		}
	}
	return true
}

// ValidClientSessionID exposes the same predicate to the control projection so
// a malformed row is rejected before it is published, never repaired.
func ValidClientSessionID(s string) bool { return validClientSessionID(s) }

// validClientSession accepts absent (unknown) or the one observed client. A
// present pair must be complete: the SQL surface enforces the same pairing.
func validClientSession(c *ClientSession) bool {
	return c == nil || c.Client == "opencode" && validClientSessionID(c.ID)
}
