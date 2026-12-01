package session

// FormatIdentity identifies the configured-session binding contract: its HMAC
// domain and the durable binding row semantics.
func FormatIdentity() string {
	return "configured-session-bindings-v1"
}
