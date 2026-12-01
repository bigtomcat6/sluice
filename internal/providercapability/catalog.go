// Package providercapability owns the strictly validated, offline source
// capability catalog shipped with the router. It describes inventory metadata
// only: no entry grants a callable adapter, reads credentials, or proves that an
// upstream provider is currently available.
package providercapability

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"regexp"
	"unicode"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
)

// Catalog is the versioned top-level descriptor.
type Catalog struct {
	SchemaVersion  int     `json:"schema_version"`
	SourceRevision string  `json:"source_revision"`
	Entries        []Entry `json:"entries"`
}

// Entry is one logical source entry. RuntimePreset is explicitly present and
// empty unless the baseline already has a matching frozen runtime template.
type Entry struct {
	ID            string                `json:"id"`
	Group         string                `json:"group"`
	Name          string                `json:"name"`
	RuntimePreset string                `json:"runtime_preset"`
	RelatedIDs    []string              `json:"related_ids"`
	Capabilities  map[string]Capability `json:"capabilities"`
}

// Capability is one assessment cell. Status is a review claim, not a live
// probe result; Evidence must not be treated as proof of upstream availability.
type Capability struct {
	Status   string `json:"status"`
	Evidence string `json:"evidence"`
}

const (
	maxCatalogBytes    = 1 << 20
	maxCatalogEntries  = 128
	maxEntryNameBytes  = 128
	maxEvidenceBytes   = 512
	maxRelatedIDs      = 8
	notAssessedInModel = "not_assessed_in_modelrouter"
)

// errInvalidCatalog is the only error Decode returns. Its text is fixed so no
// input path, evidence body, or malformed fragment can leak through an error.
var errInvalidCatalog = errors.New("invalid capability catalog")

var (
	catalogFields    = [...]string{"schema_version", "source_revision", "entries"}
	entryFields      = [...]string{"id", "group", "name", "runtime_preset", "related_ids", "capabilities"}
	capabilityFields = [...]string{"status", "evidence"}
	capabilityKeys   = [...]string{
		"authentication",
		"refresh",
		"model_discovery",
		"model_metadata",
		"model_selection",
		"request_protocol",
		"streaming",
		"tools",
		"reasoning",
		"usage",
		"decision",
		"quota",
		"balance",
		"checkin",
		"pricing",
		"promotions",
		"availability",
	}
	validGroups = map[string]struct{}{
		"api_vendor":           {},
		"relay":                {},
		"native_auth":          {},
		"decision_only":        {},
		"partner_snapshot":     {},
		"retired_subscription": {},
	}
	validCapabilityStatuses = map[string]struct{}{
		"supported":      {},
		"unsupported":    {},
		"not_applicable": {},
		"unverified":     {},
	}
	validRuntimePresets = map[string]struct{}{
		"opencode-go": {},
		"commandcode": {},
		"deepseek":    {},
		"openrouter":  {},
	}
	entryIDPattern        = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	sourceRevisionPattern = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
)

// catalogJSON is the embedded source snapshot. Load reparses it per call so
// callers never share returned entries, slices, or capability maps.
//
//go:embed catalog.json
var catalogJSON []byte

// Load returns the strictly validated embedded source inventory. It reads no
// file, network resource, environment variable, or user credential.
func Load() (Catalog, error) {
	return Decode(catalogJSON)
}

// Decode strictly parses one capability catalog. It never reads a file, network
// resource, environment variable, or user credential. Every failure returns the
// same fixed error and a zero Catalog.
func Decode(raw []byte) (Catalog, error) {
	if len(raw) > maxCatalogBytes || !utf8.Valid(raw) {
		return Catalog{}, errInvalidCatalog
	}
	// Reject duplicate object keys at every depth before any typed decode can
	// silently keep the last value.
	if err := jsonstrict.CheckNoDuplicateKeys(raw); err != nil {
		return Catalog{}, errInvalidCatalog
	}
	fields, ok := decodeCatalogObject(raw, catalogFields[:])
	if !ok {
		return Catalog{}, errInvalidCatalog
	}
	schemaVersion, ok := decodeCatalogInt(fields["schema_version"])
	if !ok || schemaVersion != 1 {
		return Catalog{}, errInvalidCatalog
	}
	sourceRevision, ok := decodeCatalogString(fields["source_revision"])
	if !ok || !sourceRevisionPattern.MatchString(sourceRevision) {
		return Catalog{}, errInvalidCatalog
	}
	rawEntries, ok := decodeCatalogRawList(fields["entries"])
	if !ok || len(rawEntries) == 0 || len(rawEntries) > maxCatalogEntries {
		return Catalog{}, errInvalidCatalog
	}
	entries := make([]Entry, 0, len(rawEntries))
	for _, rawEntry := range rawEntries {
		entry, ok := decodeCatalogEntry(rawEntry)
		if !ok {
			return Catalog{}, errInvalidCatalog
		}
		entries = append(entries, entry)
	}
	if !validateCatalogIdentities(entries) {
		return Catalog{}, errInvalidCatalog
	}
	return Catalog{
		SchemaVersion:  schemaVersion,
		SourceRevision: sourceRevision,
		Entries:        entries,
	}, nil
}

// decodeCatalogObject requires exactly the expected non-null fields. Decoding
// through a map keeps field names case-sensitive; a struct decode would also
// accept case variants such as "ID" for "id".
func decodeCatalogObject(raw []byte, expected []string) (map[string]json.RawMessage, bool) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, false
	}
	if len(object) != len(expected) {
		return nil, false
	}
	for _, field := range expected {
		value, ok := object[field]
		if !ok || isJSONNull(value) {
			return nil, false
		}
	}
	return object, true
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func decodeCatalogInt(raw json.RawMessage) (int, bool) {
	var value int
	if err := json.Unmarshal(raw, &value); err != nil {
		return 0, false
	}
	return value, true
}

func decodeCatalogString(raw json.RawMessage) (string, bool) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	return value, true
}

func decodeCatalogRawList(raw json.RawMessage) ([]json.RawMessage, bool) {
	var values []json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil || values == nil {
		return nil, false
	}
	return values, true
}

func decodeCatalogStrings(raw json.RawMessage) ([]string, bool) {
	var values []string
	if err := json.Unmarshal(raw, &values); err != nil || values == nil {
		return nil, false
	}
	return values, true
}

func decodeCatalogEntry(raw []byte) (Entry, bool) {
	fields, ok := decodeCatalogObject(raw, entryFields[:])
	if !ok {
		return Entry{}, false
	}
	id, ok := decodeCatalogString(fields["id"])
	if !ok || !entryIDPattern.MatchString(id) {
		return Entry{}, false
	}
	group, ok := decodeCatalogString(fields["group"])
	if !ok {
		return Entry{}, false
	}
	if _, ok := validGroups[group]; !ok {
		return Entry{}, false
	}
	name, ok := decodeCatalogString(fields["name"])
	if !ok || !validCatalogText(name, maxEntryNameBytes) {
		return Entry{}, false
	}
	runtimePreset, ok := decodeCatalogString(fields["runtime_preset"])
	if !ok {
		return Entry{}, false
	}
	if runtimePreset != "" {
		if runtimePreset != id {
			return Entry{}, false
		}
		if _, ok := validRuntimePresets[runtimePreset]; !ok {
			return Entry{}, false
		}
	}
	relatedIDs, ok := decodeCatalogStrings(fields["related_ids"])
	if !ok || len(relatedIDs) > maxRelatedIDs {
		return Entry{}, false
	}
	capabilities, ok := decodeCatalogCapabilities(fields["capabilities"])
	if !ok {
		return Entry{}, false
	}
	return Entry{
		ID:            id,
		Group:         group,
		Name:          name,
		RuntimePreset: runtimePreset,
		RelatedIDs:    relatedIDs,
		Capabilities:  capabilities,
	}, true
}

func decodeCatalogCapabilities(raw []byte) (map[string]Capability, bool) {
	rawCapabilities, ok := decodeCatalogRawMap(raw)
	if !ok || len(rawCapabilities) != len(capabilityKeys) {
		return nil, false
	}
	capabilities := make(map[string]Capability, len(capabilityKeys))
	for _, key := range capabilityKeys {
		rawCapability, ok := rawCapabilities[key]
		if !ok {
			return nil, false
		}
		fields, ok := decodeCatalogObject(rawCapability, capabilityFields[:])
		if !ok {
			return nil, false
		}
		status, ok := decodeCatalogString(fields["status"])
		if !ok {
			return nil, false
		}
		if _, ok := validCapabilityStatuses[status]; !ok {
			return nil, false
		}
		evidence, ok := decodeCatalogString(fields["evidence"])
		if !ok || !validCatalogText(evidence, maxEvidenceBytes) {
			return nil, false
		}
		if status != "unverified" && evidence == notAssessedInModel {
			return nil, false
		}
		capabilities[key] = Capability{Status: status, Evidence: evidence}
	}
	return capabilities, true
}

func decodeCatalogRawMap(raw []byte) (map[string]json.RawMessage, bool) {
	var values map[string]json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil || values == nil {
		return nil, false
	}
	return values, true
}

// validCatalogText enforces the shared nonempty, byte-bounded, UTF-8,
// control-free rule for human-readable strings.
func validCatalogText(value string, maxBytes int) bool {
	if value == "" || len(value) > maxBytes || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// validateCatalogIdentities is the second pass: every ID is globally unique,
// then every related ID is distinct, non-self, and already present in the
// complete catalog. Related IDs may point forward, so this cannot run while
// entries are still being decoded one at a time.
func validateCatalogIdentities(entries []Entry) bool {
	ids := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if _, duplicate := ids[entry.ID]; duplicate {
			return false
		}
		ids[entry.ID] = struct{}{}
	}
	for _, entry := range entries {
		seen := make(map[string]struct{}, len(entry.RelatedIDs))
		for _, relatedID := range entry.RelatedIDs {
			if relatedID == entry.ID {
				return false
			}
			if _, duplicate := seen[relatedID]; duplicate {
				return false
			}
			seen[relatedID] = struct{}{}
			if _, ok := ids[relatedID]; !ok {
				return false
			}
		}
	}
	return true
}
