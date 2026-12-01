package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/control"
	"sluice/internal/platform"
)

func TestC8StopNoCoreIgnoresStaleJSON(t *testing.T) {
	task6PrivateHome(t)
	t.Setenv("ROUTER_TEST_INSTANCE", "")
	dir, err := platform.UserInstanceDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "instance.json"), []byte(`{"pid":123,"control_addr":"127.0.0.1:1"}`), 0600); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	code := Run(context.Background(), []string{"stop"}, &out, &stderr)
	if code != 0 || strings.TrimSpace(out.String()) != "没有在运行的 Core" {
		t.Fatalf("stale identity treated as running: %d %s %s", code, out.String(), stderr.String())
	}
}
func TestC8StatusIdentityFirstLine(t *testing.T) {
	var s control.Snapshot
	if err := json.Unmarshal([]byte(`{"core":{"pid":123,"started_at":123456,"version":"v1","commit":"abc","test":true,"state":"running"}}`), &s); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	printStatus(&out, s)
	if !strings.HasPrefix(out.String(), "core: pid=123 version=v1 started=123456 (test)\n") {
		t.Fatal("missing status identity", out.String())
	}
}
func TestC8CoreLogRotationTailTruncationAndWarningOnce(t *testing.T) {
	state := t.TempDir()
	var stderr bytes.Buffer
	l := newCoreLog(state, &stderr)
	for n := 0; n < 5; n++ {
		if _, err := l.Write([]byte(strings.Repeat("x", coreLogLimit-1) + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := l.Write([]byte("one\n" + strings.Repeat("z", 5000) + "\nthree\n")); err != nil {
		t.Fatal(err)
	}
	l.Close()
	for _, name := range []string{"core.log", "core.log.1", "core.log.2", "core.log.3"} {
		s, err := os.Stat(filepath.Join(state, "logs", name))
		if err != nil || s.Mode().Perm() != 0600 {
			t.Fatalf("rotation/private %s %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(state, "logs", "core.log.4")); !os.IsNotExist(err) {
		t.Fatal("unbounded rotation")
	}
	tail := tailCoreLog(state, 2)
	if !tail.Available || len(tail.Lines) != 2 || len(tail.Lines[0]) != 4096 || tail.Lines[1] != "three" {
		t.Fatal("wrong bounded tail")
	}
	if err := os.Remove(filepath.Join(state, "logs", "core.log")); err != nil {
		t.Fatal(err)
	}
	if got := tailCoreLog(state, 200); got.Available || len(got.Lines) != 0 {
		t.Fatal("missing log not unavailable")
	}
	bad := t.TempDir()
	if err := os.WriteFile(filepath.Join(bad, "logs"), []byte("blocked"), 0600); err != nil {
		t.Fatal(err)
	}
	stderr.Reset()
	broken := newCoreLog(bad, &stderr)
	for n := 0; n < 3; n++ {
		fmt.Fprintln(broken, "still serving")
	}
	broken.Close()
	if strings.Count(stderr.String(), "sluice: core log unavailable") != 1 || strings.Count(stderr.String(), "still serving") != 3 {
		t.Fatal("best effort logging altered stderr")
	}
}

func TestC8CoreLogSingleLargeWriteStaysBounded(t *testing.T) {
	state := t.TempDir()
	var stderr bytes.Buffer
	l := newCoreLog(state, &stderr)
	defer l.Close()
	raw := []byte(strings.Repeat("x", coreLogLimit+5000) + "\nlast\n")
	if n, err := l.Write(raw); err != nil || n != len(raw) {
		t.Fatalf("stderr changed: %d %v", n, err)
	}
	if !bytes.Equal(stderr.Bytes(), raw) {
		t.Fatal("stderr was truncated")
	}
	for _, name := range []string{"core.log", "core.log.1"} {
		st, err := os.Stat(filepath.Join(state, "logs", name))
		if err != nil {
			t.Fatal(err)
		}
		if st.Size() > coreLogLimit {
			t.Fatalf("%s exceeds rotation limit: %d", name, st.Size())
		}
	}
	if got := tailCoreLog(state, 1); !got.Available || len(got.Lines) != 1 || got.Lines[0] != "last" {
		t.Fatalf("large write lost latest line: %+v", got)
	}
}
