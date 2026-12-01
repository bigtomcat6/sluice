package opendesign

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
	"sluice/internal/platform"
)

const (
	// quotaAccountsVersion is the only supported private binding document
	// version.
	quotaAccountsVersion = 1

	// maxQuotaAccountsFileBytes bounds the document on both read and write. The
	// writer rejects before staging so it can never commit a document its reader
	// would refuse.
	maxQuotaAccountsFileBytes = 128 << 10

	// maxQuotaBindings bounds the number of provider bindings in one document.
	maxQuotaBindings = 256
)

var (
	quotaProviderIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	quotaDigestRE     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	quotaRevisionRE   = regexp.MustCompile(`^[0-9a-f]{32}$`)

	quotaTopFields = map[string]struct{}{
		"version": {}, "bindings": {},
	}
	quotaBindingFields = map[string]struct{}{
		"provider": {}, "base_url": {}, "inference_digest": {}, "control_key": {},
		"workspace_id": {}, "member_id": {}, "user_id": {},
		"account_label": {}, "workspace_label": {}, "binding_revision": {},
	}
)

// CommitResult reports whether the rename commit point was reached and any
// post-commit warning. Committed is true after a successful rename even if the
// following directory fsync failed; such a failure is never reported as an
// unchanged old file.
type CommitResult struct {
	Committed bool
	Warnings  []string
}

// quotaBindingDocument is the versioned private binding document. Identity
// ConfigRevision is deliberately absent: it is ephemeral routing state, not a
// persistent binding identity condition.
type quotaBindingDocument struct {
	Version  int                  `json:"version"`
	Bindings []quotaBindingRecord `json:"bindings"`
}

type quotaBindingRecord struct {
	Provider        string `json:"provider"`
	BaseURL         string `json:"base_url"`
	InferenceDigest string `json:"inference_digest"`
	ControlKey      string `json:"control_key"`
	WorkspaceID     string `json:"workspace_id"`
	MemberID        string `json:"member_id"`
	UserID          string `json:"user_id"`
	AccountLabel    string `json:"account_label"`
	WorkspaceLabel  string `json:"workspace_label"`
	BindingRevision string `json:"binding_revision"`
}

// quotaStoreError projects every local storage failure onto one fixed code so
// paths, parsed field values, and secret material never reach a caller.
func quotaStoreError() error { return &Error{Code: CodeInvalidRequest} }

func quotaCheckExactFields(object map[string]json.RawMessage, allowed map[string]struct{}) error {
	for key := range object {
		if _, ok := allowed[key]; !ok {
			return quotaStoreError()
		}
	}
	return nil
}

func quotaStringField(object map[string]json.RawMessage, name string, max int, allowEmpty bool) (string, error) {
	raw, ok := object[name]
	if !ok {
		return "", quotaStoreError()
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", quotaStoreError()
	}
	var value string
	if json.Unmarshal(trimmed, &value) != nil {
		return "", quotaStoreError()
	}
	valid := validText(value, max)
	if allowEmpty {
		valid = validTextAllowEmpty(value, max)
	}
	if !valid {
		return "", quotaStoreError()
	}
	return value, nil
}

// ReadBindings strictly reads the private binding file. A missing file is an
// empty slice; any other read, permission, type, or parse failure is rejected
// without modifying or repairing the source.
func ReadBindings(path string) ([]Binding, error) {
	if path == "" {
		return nil, quotaStoreError()
	}
	raw, err := platform.ReadPrivateFile(path, maxQuotaAccountsFileBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []Binding{}, nil
		}
		return nil, quotaStoreError()
	}
	return parseQuotaBindings(raw)
}

// WriteBindings validates, serializes, and atomically replaces the private
// binding file. Validation and the serialized size bound happen before the
// destination or staging area is touched.
func WriteBindings(ctx context.Context, path string, bindings []Binding) (CommitResult, error) {
	if path == "" {
		return CommitResult{}, quotaStoreError()
	}
	raw, err := encodeQuotaBindings(bindings)
	if err != nil {
		return CommitResult{}, err
	}
	return writeQuotaBindingsAtomic(ctx, path, raw)
}

func encodeQuotaBindings(bindings []Binding) ([]byte, error) {
	if len(bindings) > maxQuotaBindings {
		return nil, quotaStoreError()
	}
	document := quotaBindingDocument{
		Version:  quotaAccountsVersion,
		Bindings: make([]quotaBindingRecord, 0, len(bindings)),
	}
	providers := make(map[string]struct{}, len(bindings))
	for _, binding := range bindings {
		record, err := quotaRecordFromBinding(binding)
		if err != nil {
			return nil, err
		}
		if _, duplicate := providers[record.Provider]; duplicate {
			return nil, quotaStoreError()
		}
		providers[record.Provider] = struct{}{}
		document.Bindings = append(document.Bindings, record)
	}
	raw, err := json.Marshal(document)
	if err != nil {
		return nil, quotaStoreError()
	}
	if len(raw) > maxQuotaAccountsFileBytes {
		return nil, quotaStoreError()
	}
	return raw, nil
}

func quotaRecordFromBinding(binding Binding) (quotaBindingRecord, error) {
	if !quotaProviderIDRE.MatchString(binding.Identity.Provider) {
		return quotaBindingRecord{}, quotaStoreError()
	}
	if canonical, ok := CanonicalBase(binding.Identity.BaseURL); !ok || canonical != binding.Identity.BaseURL {
		return quotaBindingRecord{}, quotaStoreError()
	}
	if !validText(binding.ControlKey, 8192) {
		return quotaBindingRecord{}, quotaStoreError()
	}
	if !validTextAllowEmpty(binding.Workspace.UserID, 512) ||
		!validText(binding.Workspace.WorkspaceID, 512) ||
		!validText(binding.Workspace.MemberID, 512) ||
		!validTextAllowEmpty(binding.Workspace.AccountLabel, 256) ||
		!validTextAllowEmpty(binding.Workspace.WorkspaceLabel, 128) {
		return quotaBindingRecord{}, quotaStoreError()
	}
	if !quotaRevisionRE.MatchString(binding.Revision) {
		return quotaBindingRecord{}, quotaStoreError()
	}
	return quotaBindingRecord{
		Provider:        binding.Identity.Provider,
		BaseURL:         binding.Identity.BaseURL,
		InferenceDigest: hex.EncodeToString(binding.Identity.InferenceDigest[:]),
		ControlKey:      binding.ControlKey,
		WorkspaceID:     binding.Workspace.WorkspaceID,
		MemberID:        binding.Workspace.MemberID,
		UserID:          binding.Workspace.UserID,
		AccountLabel:    binding.Workspace.AccountLabel,
		WorkspaceLabel:  binding.Workspace.WorkspaceLabel,
		BindingRevision: binding.Revision,
	}, nil
}

func parseQuotaBindings(raw []byte) ([]Binding, error) {
	if len(raw) > maxQuotaAccountsFileBytes || !utf8.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return nil, quotaStoreError()
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil || top == nil {
		return nil, quotaStoreError()
	}
	if err := quotaCheckExactFields(top, quotaTopFields); err != nil {
		return nil, err
	}
	versionRaw, ok := top["version"]
	if !ok || bytes.Equal(bytes.TrimSpace(versionRaw), []byte("null")) {
		return nil, quotaStoreError()
	}
	var version int
	if json.Unmarshal(versionRaw, &version) != nil || version != quotaAccountsVersion {
		return nil, quotaStoreError()
	}
	bindingsRaw, ok := top["bindings"]
	if !ok || bytes.Equal(bytes.TrimSpace(bindingsRaw), []byte("null")) {
		return nil, quotaStoreError()
	}
	var entries []json.RawMessage
	if json.Unmarshal(bindingsRaw, &entries) != nil {
		return nil, quotaStoreError()
	}
	if len(entries) > maxQuotaBindings {
		return nil, quotaStoreError()
	}

	bindings := make([]Binding, 0, len(entries))
	providers := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		binding, err := parseQuotaBinding(entry)
		if err != nil {
			return nil, err
		}
		if _, duplicate := providers[binding.Identity.Provider]; duplicate {
			return nil, quotaStoreError()
		}
		providers[binding.Identity.Provider] = struct{}{}
		bindings = append(bindings, binding)
	}
	return bindings, nil
}

func parseQuotaBinding(raw json.RawMessage) (Binding, error) {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return Binding{}, quotaStoreError()
	}
	if err := quotaCheckExactFields(object, quotaBindingFields); err != nil {
		return Binding{}, err
	}
	provider, err := quotaStringField(object, "provider", 64, false)
	if err != nil || !quotaProviderIDRE.MatchString(provider) {
		return Binding{}, quotaStoreError()
	}
	baseURL, err := quotaStringField(object, "base_url", 256, false)
	if err != nil {
		return Binding{}, err
	}
	if canonical, ok := CanonicalBase(baseURL); !ok || canonical != baseURL {
		return Binding{}, quotaStoreError()
	}
	digestText, err := quotaStringField(object, "inference_digest", 64, false)
	if err != nil || !quotaDigestRE.MatchString(digestText) {
		return Binding{}, quotaStoreError()
	}
	digestBytes, err := hex.DecodeString(digestText)
	if err != nil || len(digestBytes) != 32 {
		return Binding{}, quotaStoreError()
	}
	controlKey, err := quotaStringField(object, "control_key", 8192, false)
	if err != nil {
		return Binding{}, err
	}
	workspaceID, err := quotaStringField(object, "workspace_id", 512, false)
	if err != nil {
		return Binding{}, err
	}
	memberID, err := quotaStringField(object, "member_id", 512, false)
	if err != nil {
		return Binding{}, err
	}
	userID, err := quotaStringField(object, "user_id", 512, true)
	if err != nil {
		return Binding{}, err
	}
	accountLabel, err := quotaStringField(object, "account_label", 256, true)
	if err != nil {
		return Binding{}, err
	}
	workspaceLabel, err := quotaStringField(object, "workspace_label", 128, true)
	if err != nil {
		return Binding{}, err
	}
	revision, err := quotaStringField(object, "binding_revision", 32, false)
	if err != nil || !quotaRevisionRE.MatchString(revision) {
		return Binding{}, quotaStoreError()
	}

	binding := Binding{
		Identity: Identity{
			Provider: provider,
			BaseURL:  baseURL,
		},
		ControlKey: controlKey,
		Workspace: Workspace{
			UserID:         userID,
			WorkspaceID:    workspaceID,
			MemberID:       memberID,
			AccountLabel:   accountLabel,
			WorkspaceLabel: workspaceLabel,
		},
		Revision: revision,
	}
	copy(binding.Identity.InferenceDigest[:], digestBytes)
	return binding, nil
}
