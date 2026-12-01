package jsonstrict_test

import (
	"sluice/internal/config"
	"sluice/internal/jsonstrict"
	"testing"
)

func TestConfigScannerLimitsRemainShared(t *testing.T) {
	if config.MaxJSONDepth != jsonstrict.MaxDepth {
		t.Fatal("shared JSON depth contract changed")
	}
	// The request size bound is the 512 MiB decoded hard cap; the structural
	// scan budgets remain the exact values sized for the original 8 MiB body.
	if config.MaxRequestBodyBytes != 512<<20 {
		t.Fatal("request hard cap changed")
	}
	if jsonstrict.MaxDepth != 64 || jsonstrict.MaxBytes != 8<<20 {
		t.Fatal("fixed JSON structural bounds changed")
	}
}
