package config

// FormatIdentity is the compatibility identity of the accepted TOML document
// contract. It changes whenever the persisted/semantic format changes.
func FormatIdentity() string {
	return "toml-v5"
}
