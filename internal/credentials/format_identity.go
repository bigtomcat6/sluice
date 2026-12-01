package credentials

// FormatIdentity is the compatibility identity of the router.json document
// contract. It is independent of the account document identity below. The
// key-enc suffix marks the auth reference change from a plaintext auth.key to
// an encrypted auth.key_enc without changing the accepted document version.
func FormatIdentity() string {
	return "router-json-v7+system-one-v1+key-enc-v1+routing-ext-v1"
}

// AccountsFormatIdentity covers the accounts document version together with
// the router authentication reference shape it embeds.
func AccountsFormatIdentity() string {
	return "accounts-v1+router-auth-v1"
}
