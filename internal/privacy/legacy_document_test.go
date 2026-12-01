package privacy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A settings document written by a build whose success response budget was
// MaxUpdateRequestBytes can be larger than that raw request bound: the response
// projection adds categories, both model statuses and the warning. Such a file
// is still a valid on-disk document and must remain readable, and re-saving its
// exact settings must fit the widened document response cap.
func TestLegacyNearLimitDocumentGetAndResave(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "state")
	repo := mustOpenPrivacy(t, dir)
	svc, err := NewService(ctx, repo, ServiceDeps{})
	if err != nil {
		t.Fatal(err)
	}
	settings := defaultSettings()
	for i := range 200 {
		settings.Words = append(settings.Words, fmt.Sprintf("%03d%s", i, strings.Repeat("x", 253)))
	}
	// 808 providers produce a document over 256 KiB but under the 264192-byte
	// response cap; the re-save request itself stays under 262144 bytes.
	for i := range 808 {
		settings.UnmaskedProviders = append(settings.UnmaskedProviders, fmt.Sprintf("p%03d%s", i, strings.Repeat("x", 252)))
	}
	compiled, _, err := compileSettings(settings)
	if err != nil {
		t.Fatal(err)
	}
	if size, err := settingsRequestSize(UpdateRequest{BaseRevision: strings.Repeat("a", 32), Settings: compiled}); err != nil || size > MaxUpdateRequestBytes {
		t.Fatalf("legacy re-save request: size=%d err=%v", size, err)
	}
	disk, err := marshalPrivacyDocument(compiled, strings.Repeat("a", 32))
	if err != nil || len(disk) > maxSettingsFileBytes {
		t.Fatalf("legacy disk document: bytes=%d err=%v", len(disk), err)
	}
	if err := os.WriteFile(filepath.Join(dir, privateSettingsName), disk, 0o600); err != nil {
		t.Fatal("legacy document fixture")
	}
	_ = svc.Close(ctx)
	_ = repo.Close()

	legacy := mustOpenPrivacy(t, dir)
	if !legacy.Inspect().Available {
		t.Fatal("legacy document was unreadable")
	}
	legacyService, err := NewService(ctx, legacy, ServiceDeps{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = legacyService.Close(ctx)
		_ = legacy.Close()
	})
	document := legacyService.Inspect()
	encoded, err := json.Marshal(document)
	if err != nil || len(encoded) <= MaxUpdateRequestBytes || len(encoded) > MaxDocumentResponseBytes {
		t.Fatalf("legacy GET document: bytes=%d err=%v", len(encoded), err)
	}
	saved, err := legacyService.Update(ctx, UpdateRequest{BaseRevision: document.Revision, Settings: compiled})
	if err != nil {
		t.Fatalf("legacy re-save: %v", err)
	}
	after, err := json.Marshal(saved)
	if err != nil || len(after) > MaxDocumentResponseBytes {
		t.Fatalf("re-saved document: bytes=%d err=%v", len(after), err)
	}
	if !bytes.Contains(disk, []byte(`"unmasked_providers"`)) {
		t.Fatal("fixture did not exercise the large field")
	}
}
