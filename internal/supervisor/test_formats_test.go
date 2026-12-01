package supervisor

import (
	"strings"

	"sluice/internal/config"
	"sluice/internal/credentials"
	"sluice/internal/lifecycle"
	"sluice/internal/session"
	"sluice/internal/store"
)

func actualFormats() lifecycle.FormatSet {
	return lifecycle.FormatSet{
		ConfigTOML:            config.FormatIdentity(),
		RouterJSON:            credentials.FormatIdentity(),
		Credentials:           credentials.AccountsFormatIdentity(),
		SessionBinding:        session.FormatIdentity(),
		MigrationLedgerSHA256: store.MigrationLedgerSHA256(),
	}
}

func testFormats() lifecycle.FormatSet {
	return lifecycle.FormatSet{
		ConfigTOML:            "toml-v4",
		RouterJSON:            "router-json-v1",
		Credentials:           "accounts-v1+router-auth-v1",
		SessionBinding:        "configured-session-bindings-v1",
		MigrationLedgerSHA256: strings.Repeat("e", 64),
	}
}
