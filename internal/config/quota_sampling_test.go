package config_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"sluice/internal/config"
)

const schema4Server = `schema_version = 4
[server]
data_addr = "127.0.0.1:8787"
control_addr = "127.0.0.1:8788"
`

func TestQuotaSampleIntervalStrictServerField(t *testing.T) {
	loaded, err := config.ParseLoaded([]byte(schema4Server))
	if err != nil {
		t.Fatal(err)
	}
	if loaded.QuotaSampleInterval != config.DefaultQuotaSampleInterval {
		t.Fatalf("default interval = %v", loaded.QuotaSampleInterval)
	}
	// Keep the documented default explicit even if the package constant moves.
	if (10 * time.Minute) != config.DefaultQuotaSampleInterval {
		t.Fatalf("documented default = %v, constant = %v", 10*time.Minute, config.DefaultQuotaSampleInterval)
	}
	loaded, err = config.ParseLoaded([]byte(schema4Server + "quota_sample_interval = \"17m\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if loaded.QuotaSampleInterval != 17*time.Minute {
		t.Fatalf("configured interval = %v", loaded.QuotaSampleInterval)
	}

	for _, raw := range []string{
		schema4Server + "quota_sample_interval = 600\n",
		schema4Server + "quota_sample_interval = \"0s\"\n",
		schema4Server + "quota_sample_interval = \"-1m\"\n",
		schema4Server + "quota_sample_interval = \"25h\"\n",
		schema4Server + "quota_sample_interval = \"not-a-duration\"\n",
	} {
		_, err := config.ParseLoaded([]byte(raw))
		var ce *config.Error
		if !errors.As(err, &ce) || !strings.Contains(err.Error(), "quota_sample_interval") || !strings.HasPrefix(ce.Detail, "server.quota_sample_interval: ") {
			t.Fatalf("invalid interval accepted or unsafe error: %v", err)
		}
	}
}

// The historical schema-3 migration input stays closed: the new server field is
// accepted only by the startup schema.
func TestQuotaSampleIntervalRejectedInSchema3(t *testing.T) {
	const schema3 = `schema_version = 3
[server]
data_addr = "127.0.0.1:8787"
control_addr = "127.0.0.1:8788"
[endpoints.main]
model = "deepseek-v4.1-flash"
`
	raw := strings.Replace(schema3, "[server]", "[server]\nquota_sample_interval = \"10m\"", 1)
	_, err := config.ParseSchema3([]byte(raw))
	if err == nil || !strings.Contains(err.Error(), "quota_sample_interval") {
		t.Fatalf("schema-3 accepted a schema-4 server field: %v", err)
	}
}
