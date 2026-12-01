package lifecycle

import (
	"crypto/sha256"
	"encoding/hex"
)

// LaunchFingerprint is the single deterministic startup identity used by the
// Core lifecycle projection and the manager's captured source/target records.
// It binds the actual running executable bytes, the approved build/format
// identity and the captured config/state paths. It deliberately hashes no
// business database content.
func LaunchFingerprint(binarySHA256 string, build Build, formats FormatSet, configPath, stateDir string) string {
	h := sha256.New()
	for _, value := range []string{
		"local-llm-router-core-lifecycle-v1",
		binarySHA256,
		build.Version,
		build.Commit,
		formats.ConfigTOML,
		formats.RouterJSON,
		formats.Credentials,
		formats.SessionBinding,
		formats.MigrationLedgerSHA256,
		configPath,
		stateDir,
	} {
		_, _ = h.Write([]byte(value))
		_, _ = h.Write([]byte{0})
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}
