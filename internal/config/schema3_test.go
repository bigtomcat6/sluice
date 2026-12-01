package config

import (
	"strings"
	"testing"
)

const task6Schema3 = "schema_version=3\n[server]\ndata_addr='127.0.0.1:8787'\ncontrol_addr='127.0.0.1:8788'\n[endpoints.main]\nmodel='deepseek-v4.1-flash'\n"

func TestSchema3MinimalAndMultipleEndpoints(t *testing.T) {
	for _, raw := range []string{task6Schema3, task6Schema3 + "[endpoints.code]\nmodel='deepseek-v4.1-flash'\npath_prefix='/code-custom'\n"} {
		cfg, err := ParseSchema3([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.SchemaVersion != 3 || len(cfg.Graph.Providers()) != 0 {
			t.Fatal("declarations contain accounts")
		}
		for _, ep := range cfg.Graph.Endpoints() {
			if ep.Limit.Context != 1000000 || ep.Limit.Output != 384000 || ep.Default != "" || len(ep.Upstreams) != 0 {
				t.Fatal(ep)
			}
		}
		ep, _ := cfg.Graph.Endpoint("main")
		if cfg.LegacyPathPrefixes["main"] != "/main" || ep.Model != "deepseek-v4.1-flash" {
			t.Fatal(ep)
		}
	}
	for _, suffix := range []string{"[providers.custom]\n", "[models.custom]\n", "[unknown]\n", "[server.unknown]\n", "enabled=true\n", "default='b'\n", "upstreams=[]\n", "model='deepseek-v4.1-flash'\n"} {
		if _, err := ParseSchema3([]byte(task6Schema3 + suffix)); err == nil {
			t.Fatal("removed/unknown/duplicate field accepted", suffix)
		}
	}
	if _, err := ParseSchema3([]byte(strings.Replace(task6Schema3, "deepseek-v4.1-flash", "deepseek-flash", 1))); err == nil {
		t.Fatal("wire model accepted as public model")
	}
}

func TestSchema2RejectedWithUpgradeHint(t *testing.T) {
	_, err := ParseSchema3([]byte(strings.Replace(task6Schema3, "schema_version=3", "schema_version=2", 1)))
	if err == nil || !strings.Contains(err.Error(), "schema 3") {
		t.Fatal("missing schema upgrade hint", err)
	}
}

func TestSchema3EndpointBodyStrictBoundary(t *testing.T) {
	for _, value := range []string{"nan", "inf", "2026-10-13", "12:00:00", "2026-10-13T12:00:00Z"} {
		if _, err := ParseSchema3([]byte(task6Schema3 + "body={free=[{nested=" + value + "}]}\n")); err == nil {
			t.Fatal(value)
		}
	}
	for _, key := range []string{"model", "messages", "stream"} {
		if _, err := ParseSchema3([]byte(task6Schema3 + "body={" + key + "=true}\n")); err == nil {
			t.Fatal("protected field accepted", key)
		}
	}
	for _, n := range []string{"0", "2", "1.0", "'1'", "true", "[1]"} {
		if _, err := ParseSchema3([]byte(task6Schema3 + "body={n=" + n + "}\n")); err == nil {
			t.Fatal("non integer-one n", n)
		}
	}
	cfg, err := ParseSchema3([]byte(task6Schema3 + "body={n=1,big=9223372036854775807,free={model='nested',messages=[],stream=true}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	ep, _ := cfg.Graph.Endpoint("main")
	if string(ep.Body["big"]) != "9223372036854775807" || string(ep.Body["n"]) != "1" {
		t.Fatal(ep.Body)
	}
}
