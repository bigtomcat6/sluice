package coreruntime

import (
	"bytes"
	"encoding/json"
	"strconv"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
	"sluice/internal/lifecycle"
)

// Stable compatibility failure categories. They are safe to display and never
// contain source paths, digests or caller JSON.
const (
	CodeManifestInvalid   = "manifest_invalid"
	CodeFormatUnknown     = "format_unknown"
	CodeFormatMismatch    = "format_mismatch"
	CodeMigrationRequired = "migration_required"
	CodePairUnverified    = "pair_unverified"
	CodeCapabilityMissing = "capability_missing"
	CodeNotEligible       = "not_eligible"
)

const (
	manifestSchemaVersion    = 1
	appContractSchemaVersion = 1
)

// CompatibilityError is a stable, redacted update/recovery eligibility failure.
type CompatibilityError struct{ Code string }

func (e *CompatibilityError) Error() string { return e.Code }

func compatibilityError(code string) error { return &CompatibilityError{Code: code} }

// Manifest is the private version-directory runtime manifest. It intentionally
// carries the final signed-file digest and build ID, unlike the App resource
// contract which is frozen before signing.
type Manifest struct {
	SchemaVersion   int                       `json:"schema_version"`
	Build           lifecycle.Build           `json:"build"`
	OS              string                    `json:"os"`
	Arch            string                    `json:"arch"`
	MinSystem       string                    `json:"min_system"`
	ManagerIPC      lifecycle.ManagerIPC      `json:"manager_ipc"`
	Capabilities    []string                  `json:"capabilities"`
	ControlContract lifecycle.ControlContract `json:"control_contract"`
	Formats         lifecycle.FormatSet       `json:"formats"`
	AutoEligible    bool                      `json:"auto_eligible"`
	Pairing         lifecycle.Pairing         `json:"pairing"`
}

// AppRuntimeContract is the signed-App resource projection. It never contains a
// final raw binary digest or build ID; staging fills those after verifying the
// signed App.
type AppRuntimeContract struct {
	SchemaVersion   int                       `json:"schema_version"`
	Version         string                    `json:"version"`
	Commit          string                    `json:"commit"`
	CodeSHA256      string                    `json:"code_sha256"`
	OS              string                    `json:"os"`
	Arch            string                    `json:"arch"`
	MinSystem       string                    `json:"min_system"`
	ManagerIPC      lifecycle.ManagerIPC      `json:"manager_ipc"`
	Capabilities    []string                  `json:"capabilities"`
	ControlContract lifecycle.ControlContract `json:"control_contract"`
	Formats         lifecycle.FormatSet       `json:"formats"`
	Pairing         lifecycle.Pairing         `json:"pairing"`
}

// Validate checks the manifest's structural identity and its fixed platform and
// control-contract values. Capability sufficiency is a compatibility decision.
func (m Manifest) Validate() error {
	if m.SchemaVersion != manifestSchemaVersion || m.Build.Validate() != nil ||
		m.OS != "darwin" || m.Arch != "arm64" || m.MinSystem != "26.0" {
		return compatibilityError(CodeManifestInvalid)
	}
	if m.ManagerIPC.Validate() != nil || m.ManagerIPC.Major != 1 ||
		m.ControlContract.Validate() != nil || m.Formats.Validate() != nil ||
		m.Pairing.Validate() != nil || len(m.Capabilities) == 0 || !validTokens(m.Capabilities) {
		return compatibilityError(CodeManifestInvalid)
	}
	if !m.Build.Official() && m.AutoEligible {
		return compatibilityError(CodeManifestInvalid)
	}
	return nil
}

func (c AppRuntimeContract) Validate() error {
	if c.SchemaVersion != appContractSchemaVersion || !boundedText(c.Version, 128) ||
		!hex40(c.Commit) || !hex64(c.CodeSHA256) ||
		c.OS != "darwin" || c.Arch != "arm64" || c.MinSystem != "26.0" {
		return compatibilityError(CodeManifestInvalid)
	}
	if c.ManagerIPC.Validate() != nil || c.ManagerIPC.Major != 1 ||
		c.ControlContract.Validate() != nil || c.Formats.Validate() != nil ||
		c.Pairing.Validate() != nil || len(c.Capabilities) == 0 || !validTokens(c.Capabilities) {
		return compatibilityError(CodeManifestInvalid)
	}
	return nil
}

// DecodeManifest strictly decodes one private runtime manifest.
func DecodeManifest(raw []byte) (Manifest, error) {
	object, err := decodeObject(raw)
	if err != nil {
		return Manifest{}, err
	}
	if exact(object, "schema_version", "build", "os", "arch", "min_system", "manager_ipc", "capabilities", "control_contract", "formats", "auto_eligible", "pairing") != nil {
		return Manifest{}, compatibilityError(CodeManifestInvalid)
	}
	schema, err := integerField(object, "schema_version")
	if err != nil {
		return Manifest{}, err
	}
	build, err := decodeBuild(object["build"])
	if err != nil {
		return Manifest{}, err
	}
	osValue, err := textField(object, "os")
	if err != nil {
		return Manifest{}, err
	}
	arch, err := textField(object, "arch")
	if err != nil {
		return Manifest{}, err
	}
	minSystem, err := textField(object, "min_system")
	if err != nil {
		return Manifest{}, err
	}
	ipc, err := decodeManagerIPC(object["manager_ipc"])
	if err != nil {
		return Manifest{}, err
	}
	capabilities, err := textArray(object["capabilities"])
	if err != nil {
		return Manifest{}, err
	}
	contract, err := decodeControlContract(object["control_contract"])
	if err != nil {
		return Manifest{}, err
	}
	formats, err := decodeFormatSet(object["formats"])
	if err != nil {
		return Manifest{}, err
	}
	autoEligible, err := booleanField(object, "auto_eligible")
	if err != nil {
		return Manifest{}, err
	}
	pairing, err := decodePairing(object["pairing"])
	if err != nil {
		return Manifest{}, err
	}
	manifest := Manifest{
		SchemaVersion:   int(schema),
		Build:           build,
		OS:              osValue,
		Arch:            arch,
		MinSystem:       minSystem,
		ManagerIPC:      ipc,
		Capabilities:    capabilities,
		ControlContract: contract,
		Formats:         formats,
		AutoEligible:    autoEligible,
		Pairing:         pairing,
	}
	if manifest.Validate() != nil {
		return Manifest{}, compatibilityError(CodeManifestInvalid)
	}
	return manifest, nil
}

// DecodeAppContract strictly decodes the signed-App resource projection.
func DecodeAppContract(raw []byte) (AppRuntimeContract, error) {
	object, err := decodeObject(raw)
	if err != nil {
		return AppRuntimeContract{}, err
	}
	if exact(object, "schema_version", "version", "commit", "code_sha256", "os", "arch", "min_system", "manager_ipc", "capabilities", "control_contract", "formats", "pairing") != nil {
		return AppRuntimeContract{}, compatibilityError(CodeManifestInvalid)
	}
	schema, err := integerField(object, "schema_version")
	if err != nil {
		return AppRuntimeContract{}, err
	}
	version, err := textField(object, "version")
	if err != nil {
		return AppRuntimeContract{}, err
	}
	commit, err := textField(object, "commit")
	if err != nil {
		return AppRuntimeContract{}, err
	}
	code, err := textField(object, "code_sha256")
	if err != nil {
		return AppRuntimeContract{}, err
	}
	osValue, err := textField(object, "os")
	if err != nil {
		return AppRuntimeContract{}, err
	}
	arch, err := textField(object, "arch")
	if err != nil {
		return AppRuntimeContract{}, err
	}
	minSystem, err := textField(object, "min_system")
	if err != nil {
		return AppRuntimeContract{}, err
	}
	ipc, err := decodeManagerIPC(object["manager_ipc"])
	if err != nil {
		return AppRuntimeContract{}, err
	}
	capabilities, err := textArray(object["capabilities"])
	if err != nil {
		return AppRuntimeContract{}, err
	}
	contract, err := decodeControlContract(object["control_contract"])
	if err != nil {
		return AppRuntimeContract{}, err
	}
	formats, err := decodeFormatSet(object["formats"])
	if err != nil {
		return AppRuntimeContract{}, err
	}
	pairing, err := decodePairing(object["pairing"])
	if err != nil {
		return AppRuntimeContract{}, err
	}
	out := AppRuntimeContract{
		SchemaVersion:   int(schema),
		Version:         version,
		Commit:          commit,
		CodeSHA256:      code,
		OS:              osValue,
		Arch:            arch,
		MinSystem:       minSystem,
		ManagerIPC:      ipc,
		Capabilities:    capabilities,
		ControlContract: contract,
		Formats:         formats,
		Pairing:         pairing,
	}
	if out.Validate() != nil {
		return AppRuntimeContract{}, compatibilityError(CodeManifestInvalid)
	}
	return out, nil
}

// Compatible reports whether target may replace source on the live data formats
// without a migration. Same version or API major does not substitute for the
// exact format set and a verified A/B pairing.
func Compatible(source, target Manifest, live lifecycle.FormatSet) error {
	if live.Validate() != nil || source.Formats.Validate() != nil || target.Formats.Validate() != nil {
		return compatibilityError(CodeFormatUnknown)
	}
	if source.Validate() != nil || target.Validate() != nil {
		return compatibilityError(CodeManifestInvalid)
	}
	if !source.AutoEligible || !source.Build.Official() || !target.AutoEligible || !target.Build.Official() {
		return compatibilityError(CodeNotEligible)
	}
	if source.Formats.MigrationLedgerSHA256 != target.Formats.MigrationLedgerSHA256 ||
		target.Formats.MigrationLedgerSHA256 != live.MigrationLedgerSHA256 {
		return compatibilityError(CodeMigrationRequired)
	}
	if source.Formats != target.Formats || target.Formats != live {
		return compatibilityError(CodeFormatMismatch)
	}
	if !target.Pairing.Verified() || target.Pairing.SourceBuildID != source.Build.BuildID {
		return compatibilityError(CodePairUnverified)
	}
	if !hasCapability(source.Capabilities, lifecycle.CapabilityIdleStop) ||
		!hasCapability(target.Capabilities, lifecycle.CapabilityIdleStop) ||
		!hasCapability(target.Capabilities, lifecycle.CapabilityActivate) {
		return compatibilityError(CodeCapabilityMissing)
	}
	return nil
}

func hasCapability(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func decodeObject(raw []byte) (map[string]json.RawMessage, error) {
	if len(raw) == 0 || len(raw) > lifecycle.MaxFrameBytes || !utf8.Valid(raw) {
		return nil, compatibilityError(CodeManifestInvalid)
	}
	if jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return nil, compatibilityError(CodeManifestInvalid)
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return nil, compatibilityError(CodeManifestInvalid)
	}
	return object, nil
}

func isNull(raw []byte) bool { return bytes.Equal(bytes.TrimSpace(raw), []byte("null")) }

func exact(object map[string]json.RawMessage, allowed ...string) error {
	permitted := make(map[string]struct{}, len(allowed))
	for _, key := range allowed {
		permitted[key] = struct{}{}
	}
	for key := range object {
		if _, ok := permitted[key]; !ok {
			return compatibilityError(CodeManifestInvalid)
		}
	}
	return nil
}

func text(raw []byte) (string, error) {
	value := bytes.TrimSpace(raw)
	if len(value) < 2 || value[0] != '"' || !validJSONUnicode(value) {
		return "", compatibilityError(CodeManifestInvalid)
	}
	var decoded string
	if json.Unmarshal(value, &decoded) != nil {
		return "", compatibilityError(CodeManifestInvalid)
	}
	return decoded, nil
}

func textField(object map[string]json.RawMessage, key string) (string, error) {
	raw, ok := object[key]
	if !ok || isNull(raw) {
		return "", compatibilityError(CodeManifestInvalid)
	}
	return text(raw)
}

func textArray(raw []byte) ([]string, error) {
	if isNull(raw) {
		return nil, compatibilityError(CodeManifestInvalid)
	}
	var rows []json.RawMessage
	if json.Unmarshal(raw, &rows) != nil || rows == nil {
		return nil, compatibilityError(CodeManifestInvalid)
	}
	values := make([]string, 0, len(rows))
	for _, row := range rows {
		value, err := text(row)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, nil
}

func booleanField(object map[string]json.RawMessage, key string) (bool, error) {
	raw, ok := object[key]
	if !ok || isNull(raw) {
		return false, compatibilityError(CodeManifestInvalid)
	}
	value := bytes.TrimSpace(raw)
	if bytes.Equal(value, []byte("true")) {
		return true, nil
	}
	if bytes.Equal(value, []byte("false")) {
		return false, nil
	}
	return false, compatibilityError(CodeManifestInvalid)
}

func integerField(object map[string]json.RawMessage, key string) (int64, error) {
	raw, ok := object[key]
	if !ok || isNull(raw) {
		return 0, compatibilityError(CodeManifestInvalid)
	}
	value := string(bytes.TrimSpace(raw))
	if value == "" {
		return 0, compatibilityError(CodeManifestInvalid)
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return 0, compatibilityError(CodeManifestInvalid)
		}
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, compatibilityError(CodeManifestInvalid)
	}
	return parsed, nil
}

func decodeBuild(raw []byte) (lifecycle.Build, error) {
	object, err := decodeObject(raw)
	if err != nil {
		return lifecycle.Build{}, err
	}
	if exact(object, "version", "commit", "code_sha256", "binary_sha256", "build_id") != nil {
		return lifecycle.Build{}, compatibilityError(CodeManifestInvalid)
	}
	version, err := textField(object, "version")
	if err != nil {
		return lifecycle.Build{}, err
	}
	commit, err := textField(object, "commit")
	if err != nil {
		return lifecycle.Build{}, err
	}
	code, err := textField(object, "code_sha256")
	if err != nil {
		return lifecycle.Build{}, err
	}
	binary, err := textField(object, "binary_sha256")
	if err != nil {
		return lifecycle.Build{}, err
	}
	buildID, err := textField(object, "build_id")
	if err != nil {
		return lifecycle.Build{}, err
	}
	build := lifecycle.Build{Version: version, Commit: commit, CodeSHA256: code, BinarySHA256: binary, BuildID: buildID}
	if build.Validate() != nil {
		return lifecycle.Build{}, compatibilityError(CodeManifestInvalid)
	}
	return build, nil
}

func decodeManagerIPC(raw []byte) (lifecycle.ManagerIPC, error) {
	object, err := decodeObject(raw)
	if err != nil {
		return lifecycle.ManagerIPC{}, err
	}
	if exact(object, "major", "minor") != nil {
		return lifecycle.ManagerIPC{}, compatibilityError(CodeManifestInvalid)
	}
	major, err := integerField(object, "major")
	if err != nil {
		return lifecycle.ManagerIPC{}, err
	}
	minor, err := integerField(object, "minor")
	if err != nil {
		return lifecycle.ManagerIPC{}, err
	}
	if major > 0xffffffff || minor > 0xffffffff {
		return lifecycle.ManagerIPC{}, compatibilityError(CodeManifestInvalid)
	}
	ipc := lifecycle.ManagerIPC{Major: uint32(major), Minor: uint32(minor)}
	if ipc.Validate() != nil {
		return lifecycle.ManagerIPC{}, compatibilityError(CodeManifestInvalid)
	}
	return ipc, nil
}

func decodeControlContract(raw []byte) (lifecycle.ControlContract, error) {
	object, err := decodeObject(raw)
	if err != nil {
		return lifecycle.ControlContract{}, err
	}
	if exact(object, "snapshot", "configuration") != nil {
		return lifecycle.ControlContract{}, compatibilityError(CodeManifestInvalid)
	}
	snapshot, err := textField(object, "snapshot")
	if err != nil {
		return lifecycle.ControlContract{}, err
	}
	configuration, err := textField(object, "configuration")
	if err != nil {
		return lifecycle.ControlContract{}, err
	}
	contract := lifecycle.ControlContract{Snapshot: snapshot, Configuration: configuration}
	if contract.Validate() != nil {
		return lifecycle.ControlContract{}, compatibilityError(CodeManifestInvalid)
	}
	return contract, nil
}

func decodeFormatSet(raw []byte) (lifecycle.FormatSet, error) {
	object, err := decodeObject(raw)
	if err != nil {
		return lifecycle.FormatSet{}, err
	}
	if exact(object, "config_toml", "router_json", "credentials", "session_binding", "migration_ledger_sha256") != nil {
		return lifecycle.FormatSet{}, compatibilityError(CodeManifestInvalid)
	}
	configTOML, err := textField(object, "config_toml")
	if err != nil {
		return lifecycle.FormatSet{}, err
	}
	routerJSON, err := textField(object, "router_json")
	if err != nil {
		return lifecycle.FormatSet{}, err
	}
	credentials, err := textField(object, "credentials")
	if err != nil {
		return lifecycle.FormatSet{}, err
	}
	sessionBinding, err := textField(object, "session_binding")
	if err != nil {
		return lifecycle.FormatSet{}, err
	}
	ledger, err := textField(object, "migration_ledger_sha256")
	if err != nil {
		return lifecycle.FormatSet{}, err
	}
	formats := lifecycle.FormatSet{ConfigTOML: configTOML, RouterJSON: routerJSON, Credentials: credentials, SessionBinding: sessionBinding, MigrationLedgerSHA256: ledger}
	if formats.Validate() != nil {
		return lifecycle.FormatSet{}, compatibilityError(CodeManifestInvalid)
	}
	return formats, nil
}

func decodePairing(raw []byte) (lifecycle.Pairing, error) {
	object, err := decodeObject(raw)
	if err != nil {
		return lifecycle.Pairing{}, err
	}
	if exact(object, "source_build_id", "evidence") != nil {
		return lifecycle.Pairing{}, compatibilityError(CodeManifestInvalid)
	}
	source, err := textField(object, "source_build_id")
	if err != nil {
		return lifecycle.Pairing{}, err
	}
	evidence, err := textField(object, "evidence")
	if err != nil {
		return lifecycle.Pairing{}, err
	}
	pairing := lifecycle.Pairing{SourceBuildID: source, Evidence: evidence}
	if pairing.Validate() != nil {
		return lifecycle.Pairing{}, compatibilityError(CodeManifestInvalid)
	}
	return pairing, nil
}

func boundedText(value string, max int) bool {
	if value == "" || len(value) > max {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] == 0x7f {
			return false
		}
	}
	return true
}

func validTokens(values []string) bool {
	for _, value := range values {
		if value == "" || len(value) > 64 {
			return false
		}
		for i := 0; i < len(value); i++ {
			c := value[i]
			if !(c >= 'a' && c <= 'z') && !(c >= '0' && c <= '9') && c != '_' {
				return false
			}
		}
	}
	return true
}

func hex40(value string) bool { return hexDigits(value, 40) }
func hex64(value string) bool { return hexDigits(value, 64) }

func hexDigits(value string, length int) bool {
	if len(value) != length {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// Reject unpaired UTF-16 escapes rather than accepting encoding/json replacement.
func validJSONUnicode(raw []byte) bool {
	v := bytes.TrimSpace(raw)
	for i := 1; i < len(v)-1; i++ {
		if v[i] != '\\' {
			continue
		}
		i++
		if i >= len(v)-1 {
			return false
		}
		if v[i] != 'u' {
			continue
		}
		if i+5 > len(v)-1 {
			return false
		}
		code, err := strconv.ParseUint(string(v[i+1:i+5]), 16, 16)
		if err != nil {
			return false
		}
		i += 4
		if code >= 0xdc00 && code <= 0xdfff {
			return false
		}
		if code >= 0xd800 && code <= 0xdbff {
			if i+7 > len(v)-1 || v[i+1] != '\\' || v[i+2] != 'u' {
				return false
			}
			low, err := strconv.ParseUint(string(v[i+3:i+7]), 16, 16)
			if err != nil || low < 0xdc00 || low > 0xdfff {
				return false
			}
			i += 6
		}
	}
	return true
}
