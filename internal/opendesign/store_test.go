package opendesign

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"

	"sluice/internal/platform"
)

const (
	quotaTestBase     = "https://amr-link.open-design.ai/v1"
	quotaTestRevision = "0123456789abcdef0123456789abcdef"
)

func newQuotaTestDir(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	if runtime.GOOS == "windows" {
		dir := filepath.Join(base, "state")
		if err := platform.EnsurePrivateDir(dir); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	if err := os.Chmod(base, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := platform.EnsurePrivateDir(base); err != nil {
		t.Fatal(err)
	}
	return base
}

func newQuotaTestPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(newQuotaTestDir(t), "quota-accounts.json")
}

func quotaTestDigest(seed byte) [32]byte {
	var digest [32]byte
	for i := range digest {
		digest[i] = seed
	}
	return digest
}

func quotaTestBinding(provider string, seed byte) Binding {
	return Binding{
		Identity: Identity{
			Provider:        provider,
			BaseURL:         quotaTestBase,
			ConfigRevision:  "cfg-" + provider,
			InferenceDigest: quotaTestDigest(seed),
		},
		ControlKey: "ctl-synthetic-" + provider,
		Workspace: Workspace{
			UserID:         "user-" + provider,
			WorkspaceID:    "ws-" + provider,
			MemberID:       "member-" + provider,
			AccountLabel:   "A***",
			WorkspaceLabel: "Workspace " + provider,
		},
		Revision: quotaTestRevision,
	}
}

func sampleQuotaBindings() []Binding {
	second := quotaTestBinding("design-alt", 0xcd)
	second.Workspace.UserID = ""
	second.Workspace.AccountLabel = ""
	second.Workspace.WorkspaceLabel = "Personal"
	second.Revision = "fedcba9876543210fedcba9876543210"
	return []Binding{quotaTestBinding("opendesign", 0xab), second}
}

func writeQuotaRaw(t *testing.T, path, raw string) {
	t.Helper()
	if err := platform.WritePrivateFile(path, []byte(raw)); err != nil {
		t.Fatal(err)
	}
}

func mustWriteQuotaBindings(t *testing.T, path string, bindings []Binding) CommitResult {
	t.Helper()
	result, err := WriteBindings(context.Background(), path, bindings)
	if err != nil || !result.Committed {
		t.Fatalf("WriteBindings = %+v, %v", result, err)
	}
	return result
}

func readQuotaRaw(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func assertNoQuotaTemp(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".quota-accounts-") {
			t.Fatalf("leftover temporary file %q", entry.Name())
		}
	}
}

func assertFixedStoreError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
	var protocolErr *Error
	if !errors.As(err, &protocolErr) || protocolErr.Code == "" {
		t.Fatalf("error is not a fixed protocol code: %T %v", err, err)
	}
}

func quotaJSONString(value string) string {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

type quotaRawBinding struct {
	Provider       string
	BaseURL        string
	Digest         string
	ControlKey     string
	UserID         string
	WorkspaceID    string
	MemberID       string
	AccountLabel   string
	WorkspaceLabel string
	Revision       string
}

func quotaBindingJSON(b quotaRawBinding) string {
	return fmt.Sprintf(`{"provider":%s,"base_url":%s,"inference_digest":%s,"control_key":%s,"workspace_id":%s,"member_id":%s,"user_id":%s,"account_label":%s,"workspace_label":%s,"binding_revision":%s}`,
		quotaJSONString(b.Provider),
		quotaJSONString(b.BaseURL),
		quotaJSONString(b.Digest),
		quotaJSONString(b.ControlKey),
		quotaJSONString(b.WorkspaceID),
		quotaJSONString(b.MemberID),
		quotaJSONString(b.UserID),
		quotaJSONString(b.AccountLabel),
		quotaJSONString(b.WorkspaceLabel),
		quotaJSONString(b.Revision),
	)
}

func rawQuotaBinding(index int) string {
	return quotaBindingJSON(quotaRawBinding{
		Provider:       fmt.Sprintf("provider-%03d", index),
		BaseURL:        quotaTestBase,
		Digest:         strings.Repeat("ab", 32),
		ControlKey:     fmt.Sprintf("ctl-%03d", index),
		UserID:         "",
		WorkspaceID:    fmt.Sprintf("ws-%03d", index),
		MemberID:       fmt.Sprintf("member-%03d", index),
		AccountLabel:   "A***",
		WorkspaceLabel: "Workspace",
		Revision:       strings.Repeat("1", 32),
	})
}

func quotaDocumentJSON(entries ...string) string {
	return `{"version":1,"bindings":[` + strings.Join(entries, ",") + `]}`
}

func TestStoreRoundTrip(t *testing.T) {
	t.Run("missing file is an empty non-nil binding list", func(t *testing.T) {
		path := newQuotaTestPath(t)
		bindings, err := ReadBindings(path)
		if err != nil {
			t.Fatal(err)
		}
		if bindings == nil || len(bindings) != 0 {
			t.Fatalf("missing file = %#v", bindings)
		}
	})

	t.Run("all private fields round trip and runtime key is absent", func(t *testing.T) {
		path := newQuotaTestPath(t)
		input := sampleQuotaBindings()
		mustWriteQuotaBindings(t, path, input)

		got, err := ReadBindings(path)
		if err != nil {
			t.Fatal(err)
		}
		want := append([]Binding(nil), input...)
		for i := range want {
			want[i].Identity.ConfigRevision = ""
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("round trip = %#v, want %#v", got, want)
		}

		raw := readQuotaRaw(t, path)
		var top map[string]json.RawMessage
		if err := json.Unmarshal(raw, &top); err != nil {
			t.Fatal(err)
		}
		if keys := sortedKeys(top); !reflect.DeepEqual(keys, []string{"bindings", "version"}) {
			t.Fatalf("top-level fields = %v", keys)
		}
		if string(top["version"]) != "1" {
			t.Fatalf("version = %s", top["version"])
		}

		var entries []map[string]json.RawMessage
		if err := json.Unmarshal(top["bindings"], &entries); err != nil {
			t.Fatal(err)
		}
		if len(entries) != len(input) {
			t.Fatalf("entries = %d", len(entries))
		}
		wantFields := []string{
			"account_label", "base_url", "binding_revision", "control_key",
			"inference_digest", "member_id", "provider", "user_id",
			"workspace_id", "workspace_label",
		}
		for _, entry := range entries {
			if keys := sortedKeys(entry); !reflect.DeepEqual(keys, wantFields) {
				t.Fatalf("binding fields = %v", keys)
			}
			if _, ok := entry["config_revision"]; ok {
				t.Fatal("ConfigRevision persisted")
			}
			if _, ok := entry["runtime_key"]; ok {
				t.Fatal("runtime key persisted")
			}
			if _, ok := entry["runtimeKey"]; ok {
				t.Fatal("runtime key persisted")
			}
			var digest string
			if err := json.Unmarshal(entry["inference_digest"], &digest); err != nil {
				t.Fatal(err)
			}
			if len(digest) != 64 || strings.ToLower(digest) != digest {
				t.Fatalf("digest = %q", digest)
			}
			if decoded, err := hex.DecodeString(digest); err != nil || len(decoded) != 32 {
				t.Fatalf("digest is not 32 bytes: %q, %v", digest, err)
			}
			var revision string
			if err := json.Unmarshal(entry["binding_revision"], &revision); err != nil {
				t.Fatal(err)
			}
			if len(revision) != 32 || strings.ToLower(revision) != revision {
				t.Fatalf("revision = %q", revision)
			}
		}

		// The platform policy is authoritative: Unix requires owner and exact
		// 0600, while Windows verifies the private DACL rather than POSIX bits.
		if err := platform.VerifyPrivateFile(path); err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("mode = %#v", info.Mode().Perm())
			}
		}
		assertNoQuotaTemp(t, filepath.Dir(path))
	})

	t.Run("empty document uses an array not null", func(t *testing.T) {
		path := newQuotaTestPath(t)
		mustWriteQuotaBindings(t, path, nil)
		raw := readQuotaRaw(t, path)
		if string(raw) != `{"version":1,"bindings":[]}` {
			t.Fatalf("empty document = %s", raw)
		}
		got, err := ReadBindings(path)
		if err != nil || got == nil || len(got) != 0 {
			t.Fatalf("empty read = %#v, %v", got, err)
		}
	})
}

func sortedKeys(object map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func TestStoreBounds(t *testing.T) {
	valid := quotaBindingJSON(quotaRawBinding{
		Provider:       "opendesign",
		BaseURL:        quotaTestBase,
		Digest:         strings.Repeat("ab", 32),
		ControlKey:     "ctl-synthetic",
		UserID:         "",
		WorkspaceID:    "ws-1",
		MemberID:       "member-1",
		AccountLabel:   "A***",
		WorkspaceLabel: "Workspace",
		Revision:       quotaTestRevision,
	})
	many := make([]string, 257)
	for i := range many {
		many[i] = rawQuotaBinding(i)
	}
	oversized := `{"version":1,"bindings":[],"padding":"` + strings.Repeat("x", maxQuotaAccountsFileBytes) + `"}`

	readCases := []struct {
		name string
		raw  string
	}{
		{"257 bindings", quotaDocumentJSON(many...)},
		{"oversized document", oversized},
		{"duplicate provider", quotaDocumentJSON(valid, strings.Replace(valid, "ctl-synthetic", "ctl-second", 1))},
		{"unknown top field", `{"version":1,"bindings":[],"extra":true}`},
		{"unknown binding field", quotaDocumentJSON(strings.Replace(valid, `"binding_revision"`, `"extra":true,"binding_revision"`, 1))},
		{"duplicate top key", `{"version":1,"version":1,"bindings":[]}`},
		{"duplicate binding key", quotaDocumentJSON(strings.Replace(valid, `"provider":"opendesign"`, `"provider":"opendesign","provider":"other"`, 1))},
		{"unsupported version two", `{"version":2,"bindings":[]}`},
		{"unsupported version zero", `{"version":0,"bindings":[]}`},
		{"missing version", `{"bindings":[]}`},
		{"null version", `{"version":null,"bindings":[]}`},
		{"missing bindings", `{"version":1}`},
		{"null bindings", `{"version":1,"bindings":null}`},
		{"bindings not array", `{"version":1,"bindings":{}}`},
		{"trailing data", quotaDocumentJSON() + ` {}`},
		{"invalid utf8", "\xff"},
		{"uppercase digest", quotaDocumentJSON(strings.Replace(valid, strings.Repeat("ab", 32), strings.Repeat("AB", 32), 1))},
		{"short digest", quotaDocumentJSON(strings.Replace(valid, strings.Repeat("ab", 32), "ab", 1))},
		{"uppercase revision", quotaDocumentJSON(strings.Replace(valid, quotaTestRevision, strings.ToUpper(quotaTestRevision), 1))},
		{"short revision", quotaDocumentJSON(strings.Replace(valid, quotaTestRevision, "abcd", 1))},
		{"noncanonical base", quotaDocumentJSON(strings.Replace(valid, quotaTestBase, quotaTestBase+"/", 1))},
		{"foreign base", quotaDocumentJSON(strings.Replace(valid, quotaTestBase, "https://example.invalid/v1", 1))},
		{"invalid provider", quotaDocumentJSON(strings.Replace(valid, `"provider":"opendesign"`, `"provider":"OpenDesign"`, 1))},
		{"missing control key", quotaDocumentJSON(strings.Replace(valid, `"control_key":"ctl-synthetic",`, "", 1))},
		{"null control key", quotaDocumentJSON(strings.Replace(valid, `"control_key":"ctl-synthetic"`, `"control_key":null`, 1))},
		{"missing workspace id", quotaDocumentJSON(strings.Replace(valid, `"workspace_id":"ws-1",`, "", 1))},
		{"missing member id", quotaDocumentJSON(strings.Replace(valid, `"member_id":"member-1",`, "", 1))},
		{"null user id", quotaDocumentJSON(strings.Replace(valid, `"user_id":""`, `"user_id":null`, 1))},
		{"control character label", quotaDocumentJSON(strings.Replace(valid, `"account_label":"A***"`, `"account_label":"A\u0001"`, 1))},
	}
	for _, tc := range readCases {
		t.Run("read "+tc.name, func(t *testing.T) {
			path := newQuotaTestPath(t)
			writeQuotaRaw(t, path, tc.raw)
			before := readQuotaRaw(t, path)
			if _, err := ReadBindings(path); err == nil {
				t.Fatal("invalid binding document accepted")
			} else {
				assertFixedStoreError(t, err)
			}
			if after := readQuotaRaw(t, path); !bytes.Equal(before, after) {
				t.Fatal("reader modified the source")
			}
		})
	}

	tooMany := make([]Binding, 257)
	for i := range tooMany {
		tooMany[i] = quotaTestBinding(fmt.Sprintf("provider-%03d", i), byte(i))
		tooMany[i].Revision = fmt.Sprintf("%032x", i)
	}
	oversizedBindings := make([]Binding, 17)
	for i := range oversizedBindings {
		oversizedBindings[i] = quotaTestBinding(fmt.Sprintf("provider-%03d", i), byte(i))
		oversizedBindings[i].ControlKey = strings.Repeat("k", 8192)
		oversizedBindings[i].Revision = fmt.Sprintf("%032x", i)
	}
	duplicateProvider := []Binding{
		quotaTestBinding("opendesign", 1),
		quotaTestBinding("opendesign", 2),
	}
	invalidBase := []Binding{quotaTestBinding("opendesign", 1)}
	invalidBase[0].Identity.BaseURL = quotaTestBase + "/"
	invalidRevision := []Binding{quotaTestBinding("opendesign", 1)}
	invalidRevision[0].Revision = strings.ToUpper(quotaTestRevision)
	invalidProvider := []Binding{quotaTestBinding("OpenDesign", 1)}
	invalidControlKey := []Binding{quotaTestBinding("opendesign", 1)}
	invalidControlKey[0].ControlKey = ""
	invalidWorkspace := []Binding{quotaTestBinding("opendesign", 1)}
	invalidWorkspace[0].Workspace.WorkspaceID = ""
	invalidMember := []Binding{quotaTestBinding("opendesign", 1)}
	invalidMember[0].Workspace.MemberID = ""

	writeCases := []struct {
		name     string
		bindings []Binding
	}{
		{"257 bindings", tooMany},
		{"oversized serialized document", oversizedBindings},
		{"duplicate provider", duplicateProvider},
		{"noncanonical base", invalidBase},
		{"invalid revision", invalidRevision},
		{"invalid provider", invalidProvider},
		{"empty control key", invalidControlKey},
		{"missing workspace id", invalidWorkspace},
		{"missing member id", invalidMember},
	}
	for _, tc := range writeCases {
		t.Run("write "+tc.name, func(t *testing.T) {
			path := newQuotaTestPath(t)
			mustWriteQuotaBindings(t, path, sampleQuotaBindings()[:1])
			before := readQuotaRaw(t, path)
			result, err := WriteBindings(context.Background(), path, tc.bindings)
			if err == nil || result.Committed {
				t.Fatalf("invalid bindings committed: %+v, %v", result, err)
			}
			assertFixedStoreError(t, err)
			if after := readQuotaRaw(t, path); !bytes.Equal(before, after) {
				t.Fatal("old bytes changed on a rejected write")
			}
			assertNoQuotaTemp(t, filepath.Dir(path))
		})
	}
}

func TestStorePrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mode validation is covered by the Windows reparse/DACL tests")
	}
	path := newQuotaTestPath(t)
	mustWriteQuotaBindings(t, path, sampleQuotaBindings()[:1])
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	before := readQuotaRaw(t, path)

	if _, err := ReadBindings(path); err == nil {
		t.Fatal("insecure source permissions accepted")
	} else {
		assertFixedStoreError(t, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("reader repaired source mode to %#o", info.Mode().Perm())
	}
	if after := readQuotaRaw(t, path); !bytes.Equal(before, after) {
		t.Fatal("reader modified the insecure source")
	}

	result, err := WriteBindings(context.Background(), path, sampleQuotaBindings()[1:])
	if err == nil || result.Committed {
		t.Fatalf("write repaired an insecure target: %+v, %v", result, err)
	}
	assertFixedStoreError(t, err)
	info, err = os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("writer repaired the target mode to %#o", info.Mode().Perm())
	}
	if after := readQuotaRaw(t, path); !bytes.Equal(before, after) {
		t.Fatal("writer overwrote the insecure target")
	}
	assertNoQuotaTemp(t, filepath.Dir(path))
}
