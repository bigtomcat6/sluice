//go:build darwin

package coreruntime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

// customSettingsFile writes one private captured settings snapshot that points
// at the given router path. StageCustom's own validation stays in force.
func customSettingsFile(t *testing.T, path, routerPath string, revision lifecycle.Revision) string {
	t.Helper()
	raw, err := json.Marshal(struct {
		SchemaVersion int                `json:"schema_version"`
		Revision      lifecycle.Revision `json:"revision"`
		RouterPath    string             `json:"router_path"`
	}{SchemaVersion: 1, Revision: revision, RouterPath: routerPath})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func customCancelSettings(t *testing.T, paths platform.RuntimePaths, routerPath string) string {
	t.Helper()
	dir := filepath.Join(paths.Root, "custom-settings")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return customSettingsFile(t, filepath.Join(dir, "settings.json"), routerPath, 1)
}

// assertStageSourceChangedToken proves the failure still presents the closed,
// redacted staging token, without the distinguishing cause in its text.
func assertStageSourceChangedToken(t *testing.T, err error) {
	t.Helper()
	var stage *StageError
	if !errors.As(err, &stage) || stage.Code != CodeSourceChanged {
		t.Fatalf("stage failure = %v, want redacted %q", err, CodeSourceChanged)
	}
	if err.Error() != CodeSourceChanged {
		t.Fatalf("stage failure text = %q, want exactly %q", err.Error(), CodeSourceChanged)
	}
}

// TestStageCustomCancellationKeepsRedactedCause drives the real StageCustom
// copy/publish path. A cancelled budget must remain distinguishable from a
// genuine source change while the reported token stays redacted.
func TestStageCustomCancellationKeepsRedactedCause(t *testing.T) {
	payload := sourceBytes(t)
	defaultCopy := stageCopy
	t.Cleanup(func() { stageCopy = defaultCopy })

	t.Run("cancel during copy", func(t *testing.T) {
		paths := failureRuntimePaths(t)
		source, _, _ := failureSource(t, payload)
		defer source.Close()
		settings := customCancelSettings(t, paths, source.Name())

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stageCopy = func(dst io.Writer, src io.Reader) (int64, error) {
			cancel()
			return io.Copy(dst, src)
		}
		t.Cleanup(func() { stageCopy = defaultCopy })

		if _, err := StageCustom(ctx, settings, paths); err == nil {
			t.Fatal("cancelled StageCustom unexpectedly succeeded")
		} else {
			assertStageSourceChangedToken(t, err)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation cause lost: %v", err)
			}
			if errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("cancellation misreported as deadline: %v", err)
			}
		}
		assertNoPublishedVersion(t, paths)
	})

	t.Run("expired deadline", func(t *testing.T) {
		paths := failureRuntimePaths(t)
		source, _, _ := failureSource(t, payload)
		defer source.Close()
		settings := customCancelSettings(t, paths, source.Name())

		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()

		if _, err := StageCustom(ctx, settings, paths); err == nil {
			t.Fatal("expired StageCustom unexpectedly succeeded")
		} else {
			assertStageSourceChangedToken(t, err)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("deadline cause lost: %v", err)
			}
			if errors.Is(err, context.Canceled) {
				t.Fatalf("deadline misreported as cancellation: %v", err)
			}
		}
		assertNoPublishedVersion(t, paths)
	})

	t.Run("genuine source change keeps the plain token", func(t *testing.T) {
		paths := failureRuntimePaths(t)
		source, _, _ := failureSource(t, payload)
		defer source.Close()
		settings := customCancelSettings(t, paths, source.Name())

		stageCopy = func(dst io.Writer, src io.Reader) (int64, error) {
			n, err := io.Copy(dst, src)
			if err != nil {
				return n, err
			}
			replacement := filepath.Join(t.TempDir(), "router")
			if err := os.WriteFile(replacement, payload, 0o700); err != nil {
				return n, err
			}
			if err := os.Chmod(replacement, 0o700); err != nil {
				return n, err
			}
			return n, os.Rename(replacement, source.Name())
		}
		t.Cleanup(func() { stageCopy = defaultCopy })

		if _, err := StageCustom(context.Background(), settings, paths); err == nil {
			t.Fatal("source replacement unexpectedly staged")
		} else {
			assertStageSourceChangedToken(t, err)
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("genuine source change exposed a cancellation cause: %v", err)
			}
		}
		assertNoPublishedVersion(t, paths)
	})
}
