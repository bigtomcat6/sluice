package store

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
)

// FormatIdentity identifies the current SQLite schema surface by its highest
// frozen migration version. The ledger digest below binds the exact chain.
func FormatIdentity() string {
	return "sqlite-schema-v" + strconv.FormatInt(latestVersion(), 10)
}

// MigrationLedgerSHA256 hashes the ordered frozen migration ledger as
// "<version>:<checksum>\n" records. It is not a hash of the live database.
func MigrationLedgerSHA256() string {
	digest := sha256.New()
	for _, migration := range migrations {
		digest.Write([]byte(strconv.FormatInt(migration.version, 10)))
		digest.Write([]byte{':'})
		digest.Write([]byte(migration.checksum))
		digest.Write([]byte{'\n'})
	}
	return hex.EncodeToString(digest.Sum(nil))
}
