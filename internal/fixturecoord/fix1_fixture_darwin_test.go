//go:build lifecyclefixture && darwin && cgo

package fixturecoord

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixClient() *Client {
	return &Client{nonce: strings.Repeat("a", 32), sender: strings.Repeat("b", 32)}
}

func TestNativeCreatorJoinReportsOnceWithoutWaitingInHost(t *testing.T) {
	c := fixClient()
	entered := make(chan Frame, 1)
	release := make(chan struct{})
	done := make(chan struct{})
	c.exchange = func(_ context.Context, f Frame) (Reply, error) {
		entered <- f
		<-release
		defer close(done)
		return Reply{SchemaVersion: 1, Nonce: f.Nonce, LaunchID: f.LaunchID, Status: "joined"}, nil
	}
	original := Identity{PID: 42, Birth: [2]int64{10, 20}, PPID: os.Getpid()}
	a := &Attempt{client: c, id: strings.Repeat("c", 32), original: &original}
	a.Joined(0)
	a.Joined(0)
	select {
	case frame := <-entered:
		if frame.Kind != "creator_joined" || frame.LaunchID != a.id {
			t.Fatal("wrong join binding")
		}
	case <-time.After(time.Second):
		close(release)
		t.Fatal("join report not queued")
	}
	close(release)
	<-done
	select {
	case <-entered:
		t.Fatal("replayed join")
	default:
	}
}

func TestNativeCreatorJoinWithoutOriginalACKAbortsBeforeTransport(t *testing.T) {
	c := fixClient()
	c.exchange = func(context.Context, Frame) (Reply, error) { t.Fatal("unacknowledged join"); return Reply{}, nil }
	(&Attempt{client: c, id: strings.Repeat("c", 32)}).Joined(0)
	if c.admission() != ErrAbort {
		t.Fatal("missing original did not latch abort")
	}
}
func installFixClient(t *testing.T, c *Client, cfg configuration) {
	t.Helper()
	processState.Lock()
	old, oldCfg, retained := processState.c, processState.cfg, processState.retained
	processState.c = c
	processState.cfg = cfg
	processState.retained = nil
	processState.Unlock()
	t.Cleanup(func() {
		processState.Lock()
		processState.c = old
		processState.cfg = oldCfg
		processState.retained = retained
		processState.Unlock()
	})
}
func TestFix1PreAbortedInspectHasNoSnapshotOrTransportEffect(t *testing.T) {
	c := fixClient()
	c.aborted = true
	setup, wire := 0, 0
	cfg := configuration{Root: t.TempDir(), Nonce: c.nonce, LaunchID: c.sender}
	c.snapshot = func(root string, raw []byte) (*os.File, error) { setup++; return createInspectionSnapshot(root, raw) }
	c.inspectWire = func(context.Context, Frame, *os.File) (Reply, *os.File, error) { wire++; return Reply{}, nil, ErrAbort }
	installFixClient(t, c, cfg)
	_, closeFile, err := Inspect(bytes.NewReader(bytes.Repeat([]byte{'x'}, 32)))
	closeFile()
	if !errors.Is(err, ErrAbort) || setup != 0 || wire != 0 {
		t.Fatalf("pre-aborted effects: setup=%d wire=%d err=%v", setup, wire, err)
	}
	entries, _ := os.ReadDir(cfg.Root)
	if len(entries) != 0 {
		t.Fatal("aborted inspection created evidence")
	}
}
func TestFix1LocalInspectionSetupFailureLatchesSameClient(t *testing.T) {
	c := fixClient()
	calls := 0
	c.snapshot = func(string, []byte) (*os.File, error) { return nil, errors.New("local snapshot setup failed") }
	c.exchange = func(context.Context, Frame) (Reply, error) { calls++; return Reply{}, ErrAbort }
	installFixClient(t, c, configuration{Root: t.TempDir()})
	_, closeFile, _ := Inspect(bytes.NewReader(bytes.Repeat([]byte{'x'}, 32)))
	closeFile()
	if !c.aborted {
		t.Error("local setup didn't latch shared abort")
	}
	_, _ = c.prearm(context.Background(), Plan{Role: "core", OperationID: strings.Repeat("a", 32), Revision: 1, Ordinal: 1})
	if calls != 0 {
		t.Fatal("setup failure allowed another prearm exchange")
	}
}
func TestFix1LocalStartedTrackingFailureLatchesBeforeAnyRetry(t *testing.T) {
	for _, wrongParent := range []bool{false, true} {
		t.Run(map[bool]string{false: "identity", true: "parent"}[wrongParent], func(t *testing.T) {
			c := fixClient()
			calls := 0
			c.observe = func(int, string) (Identity, error) {
				if wrongParent {
					return Identity{PPID: os.Getpid() + 1}, nil
				}
				return Identity{}, ErrAbort
			}
			c.exchange = func(context.Context, Frame) (Reply, error) { calls++; return Reply{}, ErrAbort }
			installFixClient(t, c, configuration{})
			err := (&Attempt{client: c, id: strings.Repeat("c", 32)}).Started(context.Background(), &os.Process{Pid: 42}, "/fixed/router")
			if !errors.Is(err, ErrStartedUntracked) || !c.aborted {
				t.Errorf("local tracking outcome=%v aborted=%v", err, c.aborted)
			}
			_, _ = c.prearm(context.Background(), Plan{Role: "core", OperationID: strings.Repeat("a", 32), Revision: 1, Ordinal: 1})
			if calls != 0 {
				t.Fatal("local tracking failure allowed another exchange")
			}
		})
	}
}
func fakeIdentityBoundary(path func(int) (string, error)) identityBoundary {
	id := Identity{PID: 42, Birth: [2]int64{10, 20}, UID: os.Getuid(), PPID: os.Getpid(), PGID: 42}
	return identityBoundary{kernel: func(int) (Identity, bool, error) { return id, false, nil }, path: path, raw: func(string) (string, error) { return strings.Repeat("a", 64), nil }}
}
func TestFix1GuardianPeerRequiresActualObservedExecutable(t *testing.T) {
	b := fakeIdentityBoundary(func(int) (string, error) { return "/actual/other", nil })
	expected := Identity{PID: 42, Birth: [2]int64{10, 20}, UID: os.Getuid(), PPID: os.Getpid(), PGID: 42, Executable: "/fixed/guardian", RawSHA256: strings.Repeat("a", 64)}
	cfg := configuration{Guardian: expected, UID: os.Getuid()}
	if authenticatePeer(42, os.Getuid(), cfg, func(pid int, path string) (Identity, error) { return observeIdentity(pid, path, b) }) {
		t.Fatal("expected path substituted for actual peer executable")
	}
}
func TestFix1ChildRegistrationRefusesSameBirthDifferentExecutable(t *testing.T) {
	c := fixClient()
	calls := 0
	b := fakeIdentityBoundary(func(int) (string, error) { return "/actual/other", nil })
	c.observe = func(pid int, path string) (Identity, error) { return observeIdentity(pid, path, b) }
	c.exchange = func(_ context.Context, f Frame) (Reply, error) {
		calls++
		return Reply{SchemaVersion: 1, Nonce: f.Nonce, LaunchID: f.LaunchID, Status: "ack"}, nil
	}
	installFixClient(t, c, configuration{})
	err := (&Attempt{client: c, id: strings.Repeat("c", 32)}).Started(context.Background(), &os.Process{Pid: 42}, "/fixed/router")
	if !errors.Is(err, ErrStartedUntracked) || calls != 0 {
		t.Fatalf("changed executable registered: err=%v calls=%d", err, calls)
	}
}
func TestFix1IdentityMustBeStableAcrossBothExecutableObservations(t *testing.T) {
	for _, mode := range []string{"changed_path", "missing_path", "zombie_after"} {
		t.Run(mode, func(t *testing.T) {
			paths := 0
			b := fakeIdentityBoundary(func(int) (string, error) {
				paths++
				if mode == "missing_path" {
					return "", ErrAbort
				}
				if mode == "changed_path" && paths == 2 {
					return "/changed", nil
				}
				return "/fixed/router", nil
			})
			kernel := b.kernel
			reads := 0
			b.kernel = func(pid int) (Identity, bool, error) {
				reads++
				id, z, e := kernel(pid)
				return id, z || mode == "zombie_after" && reads == 2, e
			}
			if _, err := observeIdentity(42, "/fixed/router", b); err == nil {
				t.Fatal("incomplete or changed actual executable accepted")
			}
		})
	}
	b := fakeIdentityBoundary(func(int) (string, error) { return "/fixed/router", nil })
	if _, err := observeIdentity(42, "/fixed/router", b); err != nil {
		t.Fatal("stable injected actual identity refused", err)
	}
}

func TestFix1ActualLocalSnapshotSetupFailureIsSticky(t *testing.T) {
	c := fixClient()
	calls := 0
	c.exchange = func(context.Context, Frame) (Reply, error) { calls++; return Reply{}, ErrAbort }
	c.inspectWire = func(context.Context, Frame, *os.File) (Reply, *os.File, error) {
		calls++
		return Reply{}, nil, ErrAbort
	}
	installFixClient(t, c, configuration{Root: t.TempDir() + "/not-created"})
	_, closeFile, err := Inspect(bytes.NewReader(bytes.Repeat([]byte{'x'}, 32)))
	closeFile()
	if !errors.Is(err, ErrAbort) || !c.aborted {
		t.Fatalf("local file setup: %v aborted=%v", err, c.aborted)
	}
	_, _ = c.prearm(context.Background(), Plan{Role: "core", OperationID: strings.Repeat("a", 32), Revision: 1, Ordinal: 1})
	if calls != 0 {
		t.Fatal("local file setup failure entered exchange")
	}
}

func TestPrivateReadAcceptsFreshFileWhoseAtimeAdvances(t *testing.T) {
	path := filepath.Join(t.TempDir(), "context.json")
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	raw, err := privateRead(path, Limit)
	if err != nil || string(raw) != "{}" {
		t.Fatalf("privateRead = %q, %v", raw, err)
	}
}

func TestObserveAfterExecRetriesOnlyWithinBudget(t *testing.T) {
	calls := 0
	settled, e := observeAfterExec(context.Background(), func(pid int, path string) (Identity, error) {
		if calls++; calls < 3 {
			return Identity{}, ErrAbort
		}
		return Identity{PID: pid, Executable: path}, nil
	}, 7, "/router")
	if e != nil || settled.PID != 7 || calls != 3 {
		t.Fatalf("settled=%+v calls=%d err=%v", settled, calls, e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, e := observeAfterExec(ctx, func(int, string) (Identity, error) { return Identity{}, ErrAbort }, 7, "/router"); !errors.Is(e, ErrAbort) {
		t.Fatalf("never settled must fail, got %v", e)
	}
}
