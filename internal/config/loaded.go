package config

import (
	"bytes"
	"encoding/json"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
	"sluice/internal/catalog"
	"sluice/internal/configured"
)

// DeclarationLimit is the fixed public advertisement of the single catalog model
// (P7): the minimum default context/output across the frozen four templates. It
// is independent of the active accounts; adding or removing accounts never
// changes it.
var DeclarationLimit = configured.Limit{Context: 1_000_000, Output: 384_000}

var legacyPrefixRE = regexp.MustCompile(`^/[a-z][a-z0-9_-]{0,31}$`)

type Loaded struct {
	SchemaVersion    int
	Server           Server
	Graph            *configured.Graph
	OpenCodeAuthFile string
	// QuotaSampleInterval is the effective strict server cadence; absent uses
	// DefaultQuotaSampleInterval.
	QuotaSampleInterval time.Duration
	// LegacyPathPrefixes exists only for explicit schema-3 migration validation.
	LegacyPathPrefixes map[string]string
}

// The only file shape accepted by ParseLoaded; no decoder fallback. Schema 3 has
// no providers/models sections: providers and accounts come from the frozen
// catalog and the private accounts document, never from this file.
type loadedFile struct {
	OpenCodeAuthFile string                    `toml:"opencode_auth_file"`
	SchemaVersion    int                       `toml:"schema_version"`
	Server           Server                    `toml:"server"`
	Endpoints        map[string]loadedEndpoint `toml:"endpoints"`
}
type loadedEndpoint struct {
	Model      string         `toml:"model"`
	PathPrefix string         `toml:"path_prefix"`
	Body       map[string]any `toml:"body"`
}

func fieldError(path, reason string) error {
	return &Error{Code: CodeInvalidSchema, Detail: path + ": " + reason}
}
func loadedFieldPath(parent, key string) string {
	part := key
	if key == "" || strings.Trim(key, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-") != "" {
		part = strconv.QuoteToASCII(key)
	}
	if parent == "" {
		return part
	}
	return parent + "." + part
}

// ParseLoaded is offline and strict at both the TOML tree and typed boundary. It
// accepts only schema 3 and carries no credential or account data.
func ParseSchema3(raw []byte) (Loaded, error) {
	if len(raw) > 1<<20 {
		return Loaded{}, safeError("config_capacity")
	}
	var tree map[string]any
	if err := toml.Unmarshal(raw, &tree); err != nil {
		return Loaded{}, safeError(CodeInvalidSyntax)
	}
	if err := checkLoadedTree(tree); err != nil {
		return Loaded{}, err
	}
	var source loadedFile
	if err := toml.NewDecoder(bytes.NewReader(raw)).DisallowUnknownFields().Decode(&source); err != nil {
		return Loaded{}, safeError(CodeInvalidSyntax)
	}
	in := configured.GraphInput{DataAddr: source.Server.DataAddr, ControlAddr: source.Server.ControlAddr, DefaultLimit: DeclarationLimit}
	legacyPaths := map[string]string{}
	seenPaths := map[string]bool{}
	for _, id := range slices.Sorted(maps.Keys(source.Endpoints)) {
		ep := source.Endpoints[id]
		path := loadedFieldPath("endpoints", id)
		prefix := ep.PathPrefix
		if prefix == "" {
			prefix = "/" + id
		}
		if !legacyPrefixRE.MatchString(prefix) || prefix == "/v1" || prefix == "/healthz" || prefix == "/api" || prefix == "/control" || seenPaths[prefix] {
			return Loaded{}, fieldError(path+".path_prefix", "must be a unique nonreserved legacy path prefix")
		}
		seenPaths[prefix], legacyPaths[id] = true, prefix
		if ep.Model != catalog.PublicModel {
			return Loaded{}, fieldError(path+".model", "unknown model; only "+catalog.PublicModel+" is supported")
		}
		body, err := loadedBody(ep.Body, path+".body")
		if err != nil {
			return Loaded{}, err
		}
		endpoint := configured.EndpointSpec{ID: id, Model: ep.Model, Body: body}
		in.Endpoints = append(in.Endpoints, endpoint)
	}
	g, err := configured.CompileGraph(in)
	if err != nil {
		if ce, ok := err.(*configured.Error); ok && ce != nil && ce.Path != "" {
			return Loaded{}, fieldError(ce.Path, ce.Reason)
		}
		return Loaded{}, safeError(CodeInvalidSchema)
	}
	return Loaded{SchemaVersion: source.SchemaVersion, Server: source.Server, Graph: g, OpenCodeAuthFile: source.OpenCodeAuthFile, LegacyPathPrefixes: legacyPaths}, nil
}

// ParseLoaded accepts the startup schema only. Legacy declarations are read
// exclusively by the explicit, stopped-Core migration path.
func ParseLoaded(raw []byte) (Loaded, error) {
	if len(raw) > 1<<20 {
		return Loaded{}, safeError("config_capacity")
	}
	var tree map[string]any
	if toml.Unmarshal(raw, &tree) != nil {
		return Loaded{}, safeError(CodeInvalidSyntax)
	}
	if tree["schema_version"] == int64(3) {
		return Loaded{}, fieldError("schema_version", "schema 3 requires migration; run sluice migrate")
	}
	if err := loadedTable(tree, "", map[string]byte{"schema_version": 'i', "server": 't', "opencode_auth_file": 's'}, "schema_version", "server"); err != nil {
		return Loaded{}, err
	}
	if tree["schema_version"] != int64(4) {
		return Loaded{}, fieldError("schema_version", "only schema 4 is supported")
	}
	if err := loadedTable(tree["server"].(map[string]any), "server", map[string]byte{"data_addr": 's', "control_addr": 's', "quota_sample_interval": 's'}, "data_addr", "control_addr"); err != nil {
		return Loaded{}, err
	}
	var source struct {
		SchemaVersion    int    `toml:"schema_version"`
		Server           Server `toml:"server"`
		OpenCodeAuthFile string `toml:"opencode_auth_file"`
	}
	if toml.NewDecoder(bytes.NewReader(raw)).DisallowUnknownFields().Decode(&source) != nil {
		return Loaded{}, safeError(CodeInvalidSyntax)
	}
	interval := DefaultQuotaSampleInterval
	if value := strings.TrimSpace(source.Server.QuotaSampleInterval); value != "" {
		parsed, parseErr := time.ParseDuration(value)
		if parseErr != nil || parsed <= 0 || parsed > maxQuotaSampleInterval {
			return Loaded{}, fieldError("server.quota_sample_interval", "must be a positive duration of at most 24h")
		}
		interval = parsed
	}
	g, err := configured.CompileGraph(configured.GraphInput{DataAddr: source.Server.DataAddr, ControlAddr: source.Server.ControlAddr, Schema4: true})
	if err != nil {
		return Loaded{}, fieldError("server", "invalid loopback listeners")
	}
	return Loaded{SchemaVersion: 4, Server: source.Server, Graph: g, OpenCodeAuthFile: source.OpenCodeAuthFile, QuotaSampleInterval: interval}, nil
}

// The tree check covers empty unknown tables, required presence and exact
// scalar types (the typed decoder can coerce). Body subtrees are not whitelisted.
func loadedTable(m map[string]any, path string, shape map[string]byte, required ...string) error {
	for _, key := range slices.Sorted(maps.Keys(m)) {
		kind, ok := shape[key]
		fp := loadedFieldPath(path, key)
		if !ok {
			return fieldError(fp, "unknown field")
		}
		valid := false
		switch kind {
		case 's':
			_, valid = m[key].(string)
		case 'i':
			_, valid = m[key].(int64)
		case 't':
			_, valid = m[key].(map[string]any)
		case 'a':
			_, valid = m[key].([]any)
		}
		if !valid {
			return fieldError(fp, "invalid field type")
		}
	}
	for _, key := range required {
		if _, ok := m[key]; !ok {
			return fieldError(loadedFieldPath(path, key), "required field")
		}
	}
	return nil
}
func checkLoadedTree(tree map[string]any) error {
	if err := loadedTable(tree, "", map[string]byte{"schema_version": 'i', "server": 't', "endpoints": 't', "opencode_auth_file": 's'}, "schema_version", "server", "endpoints"); err != nil {
		return err
	}
	if tree["schema_version"].(int64) != 3 {
		return fieldError("schema_version", "only schema 3 is supported; migrate this file to schema 3 (no providers/models sections)")
	}
	if err := loadedTable(tree["server"].(map[string]any), "server", map[string]byte{"data_addr": 's', "control_addr": 's'}, "data_addr", "control_addr"); err != nil {
		return err
	}
	endpoints := tree["endpoints"].(map[string]any)
	for _, id := range slices.Sorted(maps.Keys(endpoints)) {
		path := loadedFieldPath("endpoints", id)
		ep, ok := endpoints[id].(map[string]any)
		if !ok {
			return fieldError(path, "must be an endpoint table")
		}
		if err := loadedTable(ep, path, map[string]byte{"model": 's', "path_prefix": 's', "body": 't'}, "model"); err != nil {
			return err
		}
	}
	return nil
}

func loadedBody(body map[string]any, path string) (map[string]json.RawMessage, error) {
	if body == nil {
		return nil, nil
	}
	out := make(map[string]json.RawMessage, len(body))
	for _, key := range slices.Sorted(maps.Keys(body)) {
		fp := loadedFieldPath(path, key)
		if key == "model" || key == "messages" || key == "stream" {
			return nil, fieldError(fp, "is managed by the router")
		}
		if err := checkJSONValue(body[key], fp); err != nil {
			return nil, err
		}
		// TOML 1.0 would marshal to the JSON integer 1; only the integer is accepted.
		if n, ok := body[key].(int64); key == "n" && (!ok || n != 1) {
			return nil, fieldError(fp, "may only be the integer 1")
		}
		raw, err := json.Marshal(body[key])
		if err != nil {
			return nil, fieldError(fp, "must be representable as JSON")
		}
		out[key] = raw
	}
	return out, nil
}

func checkJSONValue(value any, path string) error {
	switch v := value.(type) {
	case string, bool, int64:
		return nil
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			return nil
		}
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			if err := checkJSONValue(v[key], loadedFieldPath(path, key)); err != nil {
				return err
			}
		}
		return nil
	case []any:
		for idx, item := range v {
			if err := checkJSONValue(item, path+"["+strconv.Itoa(idx)+"]"); err != nil {
				return err
			}
		}
		return nil
	}
	// Includes all TOML local/offset date and time types, even though some have
	// JSON marshalers. JSON conversion is a schema constraint, not a fallback.
	return fieldError(path, "must be a JSON value; dates, times and nonfinite numbers are not supported")
}
