package config_test

import (
	"testing"

	"sluice/internal/config"
)

func TestFormatIdentity(t *testing.T) {
	if got := config.FormatIdentity(); got != "toml-v5" {
		t.Fatalf("config format identity = %q", got)
	}
}
