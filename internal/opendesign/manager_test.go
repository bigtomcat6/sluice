package opendesign

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const managerControlKey = "ctl-manager-synthetic"

func TestManagerBindingLockRespectsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &Manager{}
		m.mu.Lock()
		released := make(chan struct{})
		go func() {
			time.Sleep(6 * time.Second)
			m.mu.Unlock()
			close(released)
		}()
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := m.Binding(ctx, Identity{Provider: "od", BaseURL: "https://amr-link.open-design.ai/v1"})
		elapsed := time.Since(start)
		<-released
		if !errors.Is(err, context.DeadlineExceeded) || elapsed != 5*time.Second {
			t.Fatalf("binding lock waited %v, err = %v", elapsed, err)
		}
	})
}

const managerWorkspaceBody = `{"activeWorkspaceId":"ws-manager","workspaceId":"ws-manager","workspaceMemberId":"member-manager","workspaceName":"Manager workspace","userId":"user-manager"}`

var managerTestBaseTime = time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)

type managerClock struct {
	nanos atomic.Int64
}

func newManagerClock(at time.Time) *managerClock {
	c := &managerClock{}
	c.nanos.Store(at.UnixNano())
	return c
}

func (c *managerClock) Now() time.Time { return time.Unix(0, c.nanos.Load()).UTC() }

func (c *managerClock) Advance(d time.Duration) { c.nanos.Add(int64(d)) }

type fakeManagerResponse struct {
	status int
	body   string
	err    error
}

func (r fakeManagerResponse) respond() (*http.Response, error) {
	if r.err != nil {
		return nil, r.err
	}
	status := r.status
	if status == 0 {
		status = http.StatusOK
	}
	return response(status, r.body), nil
}

type fakeManagerUpstream struct {
	starts      atomic.Int32
	tokens      atomic.Int32
	directories atomic.Int32

	startResponses     []fakeManagerResponse
	tokenResponses     []fakeManagerResponse
	directoryResponses []fakeManagerResponse

	startGate         chan struct{}
	startStarted      chan struct{}
	startIgnoreCancel bool

	tokenGate        chan struct{}
	tokenStarted     chan struct{}
	tokenStartedOnce sync.Once

	directoryGate    chan struct{}
	directoryStarted chan struct{}
}

func newFakeManagerUpstream() *fakeManagerUpstream {
	return &fakeManagerUpstream{
		startResponses:     []fakeManagerResponse{managerDefaultStartResponse()},
		tokenResponses:     []fakeManagerResponse{{status: http.StatusOK, body: `{"status":"approved","controlKey":"` + managerControlKey + `"}`}},
		directoryResponses: []fakeManagerResponse{{status: http.StatusOK, body: managerWorkspaceBody}},
	}
}

func managerDefaultStartResponse() fakeManagerResponse {
	return fakeManagerResponse{status: http.StatusCreated, body: managerStartBody(managerTestBaseTime.Add(time.Hour), 3)}
}

func managerStartBody(expires time.Time, pollSeconds int) string {
	return fmt.Sprintf(
		`{"deviceId":"dev-manager","deviceSecret":"device-secret-synthetic","userCode":"CODE-1234","activationUrl":"https://open-design.ai/cloud/cli/activate?deviceId=dev-manager&userCode=CODE-1234","pollIntervalSeconds":%d,"expiresAt":%q}`,
		pollSeconds, expires.UTC().Format(time.RFC3339Nano),
	)
}

func (u *fakeManagerUpstream) client() *Client { return testClient(u.RoundTrip) }

func (u *fakeManagerUpstream) pick(list []fakeManagerResponse, index int) fakeManagerResponse {
	if len(list) == 0 {
		return fakeManagerResponse{err: errors.New("synthetic missing fake response")}
	}
	if index >= len(list) {
		index = len(list) - 1
	}
	return list[index]
}

func (u *fakeManagerUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/cli/device-authorizations":
		index := int(u.starts.Add(1)) - 1
		if u.startStarted != nil {
			u.startStarted <- struct{}{}
		}
		if gate := u.startGate; gate != nil {
			if u.startIgnoreCancel {
				<-gate
			} else {
				select {
				case <-gate:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			}
		}
		return u.pick(u.startResponses, index).respond()
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/token"):
		index := int(u.tokens.Add(1)) - 1
		if u.tokenStarted != nil {
			u.tokenStartedOnce.Do(func() { close(u.tokenStarted) })
		}
		if gate := u.tokenGate; gate != nil {
			select {
			case <-gate:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		return u.pick(u.tokenResponses, index).respond()
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/workspaces/current":
		index := int(u.directories.Add(1)) - 1
		if u.directoryStarted != nil {
			u.directoryStarted <- struct{}{}
		}
		if gate := u.directoryGate; gate != nil {
			select {
			case <-gate:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		return u.pick(u.directoryResponses, index).respond()
	default:
		return nil, fmt.Errorf("unexpected fake request %s %s", r.Method, r.URL.Path)
	}
}

type managerHarness struct {
	t        *testing.T
	clock    *managerClock
	upstream *fakeManagerUpstream
	manager  *Manager
	dir      string
	path     string

	invalidatedMu sync.Mutex
	invalidated   []string
}

func newManagerHarness(t *testing.T, clock *managerClock, upstream *fakeManagerUpstream, initial []Binding) *managerHarness {
	t.Helper()
	return newManagerHarnessAt(t, clock, upstream, newQuotaTestDir(t), initial)
}

func newManagerHarnessAt(t *testing.T, clock *managerClock, upstream *fakeManagerUpstream, dir string, initial []Binding) *managerHarness {
	t.Helper()
	path := filepath.Join(dir, "quota-accounts.json")
	if initial != nil {
		mustWriteQuotaBindings(t, path, initial)
	}
	h := &managerHarness{t: t, clock: clock, upstream: upstream, dir: dir, path: path}
	manager, err := NewManager(ManagerDeps{
		Client:     upstream.client(),
		StateDir:   dir,
		Now:        clock.Now,
		Invalidate: h.invalidate,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	h.manager = manager
	t.Cleanup(manager.Close)
	return h
}

func (h *managerHarness) invalidate(provider string) {
	h.invalidatedMu.Lock()
	h.invalidated = append(h.invalidated, provider)
	h.invalidatedMu.Unlock()
}

func (h *managerHarness) invalidations() []string {
	h.invalidatedMu.Lock()
	defer h.invalidatedMu.Unlock()
	return append([]string(nil), h.invalidated...)
}

func managerIdentity(provider string, seed byte, revision string) Identity {
	return Identity{
		Provider:        provider,
		BaseURL:         quotaTestBase,
		ConfigRevision:  revision,
		InferenceDigest: quotaTestDigest(seed),
	}
}

func managerTestID(n int) string { return fmt.Sprintf("%032x", n) }

func stubManagerRandomIDs(t *testing.T, ids ...string) {
	t.Helper()
	old := managerRandomID
	var mu sync.Mutex
	index := 0
	managerRandomID = func() (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if index >= len(ids) {
			return "", errors.New("synthetic random id exhaustion")
		}
		id := ids[index]
		index++
		return id, nil
	}
	t.Cleanup(func() { managerRandomID = old })
}

func stubManagerWrite(t *testing.T, fn func(context.Context, string, []Binding) (CommitResult, error)) {
	t.Helper()
	old := managerWriteBindings
	managerWriteBindings = fn
	t.Cleanup(func() { managerWriteBindings = old })
}

func requireAuthStatus(t *testing.T, state AuthState, want string) {
	t.Helper()
	if state.Status != want {
		t.Fatalf("auth status = %q, want %q (state=%+v)", state.Status, want, state)
	}
}

func requireAttemptID(t *testing.T, state AuthState) string {
	t.Helper()
	if state.Attempt == nil || state.Attempt.ID == "" {
		t.Fatalf("missing attempt projection: %+v", state)
	}
	return state.Attempt.ID
}

func waitManagerUpstream(t *testing.T, started <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func readManagerBindings(t *testing.T, path string) []Binding {
	t.Helper()
	bindings, err := ReadBindings(path)
	if err != nil {
		t.Fatalf("ReadBindings: %v", err)
	}
	return bindings
}

func requireNoBindingFile(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("binding file exists or stat failed unexpectedly: %v", err)
	}
}

func TestManagerFlow(t *testing.T) {
	clock := newManagerClock(managerTestBaseTime)
	upstream := newFakeManagerUpstream()
	upstream.tokenResponses = []fakeManagerResponse{
		{status: http.StatusOK, body: `{"status":"pending"}`},
		{status: http.StatusOK, body: `{"status":"approved","controlKey":"` + managerControlKey + `"}`},
	}
	stubManagerRandomIDs(t, managerTestID(1), managerTestID(2))
	h := newManagerHarness(t, clock, upstream, nil)
	id := managerIdentity("opendesign", 0xab, "cfg-1")

	state, err := h.manager.Start(context.Background(), id)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	requireAuthStatus(t, state, AuthStatusPending)
	attemptID := requireAttemptID(t, state)
	if attemptID != managerTestID(1) {
		t.Fatalf("attempt id = %q, want controlled id", attemptID)
	}
	requireNoBindingFile(t, h.path)

	state, err = h.manager.Poll(context.Background(), id, attemptID)
	if err != nil {
		t.Fatalf("Poll before interval: %v", err)
	}
	requireAuthStatus(t, state, AuthStatusPending)
	if got := upstream.tokens.Load(); got != 0 {
		t.Fatalf("tokens before poll interval = %d, want 0", got)
	}

	clock.Advance(3 * time.Second)
	state, err = h.manager.Poll(context.Background(), id, attemptID)
	if err != nil {
		t.Fatalf("Poll pending token: %v", err)
	}
	requireAuthStatus(t, state, AuthStatusPending)
	if got := upstream.tokens.Load(); got != 1 {
		t.Fatalf("token exchanges = %d, want 1", got)
	}

	clock.Advance(3 * time.Second)
	state, err = h.manager.Poll(context.Background(), id, attemptID)
	if err != nil {
		t.Fatalf("Poll approved token: %v", err)
	}
	requireAuthStatus(t, state, AuthStatusAwaitingBinding)
	if got := upstream.tokens.Load(); got != 2 {
		t.Fatalf("token exchanges = %d, want 2", got)
	}
	if got := upstream.directories.Load(); got != 1 {
		t.Fatalf("directory requests = %d, want 1", got)
	}
	if state.Attempt == nil || state.Attempt.WorkspaceLabel != "Manager workspace" {
		t.Fatalf("awaiting attempt labels = %+v", state.Attempt)
	}
	requireNoBindingFile(t, h.path)

	state, err = h.manager.Confirm(context.Background(), id, attemptID)
	if err != nil {
		t.Fatalf("Confirm: %v", err)
	}
	requireAuthStatus(t, state, AuthStatusBound)
	if state.BindingRevision != managerTestID(2) {
		t.Fatalf("binding revision = %q, want %q", state.BindingRevision, managerTestID(2))
	}
	if state.AccountLabel == "" || state.WorkspaceLabel != "Manager workspace" {
		t.Fatalf("bound labels = %+v", state)
	}
	if len(readManagerBindings(t, h.path)) != 1 {
		t.Fatalf("binding file does not contain exactly one binding")
	}

	binding, err := h.manager.Binding(context.Background(), id)
	if err != nil {
		t.Fatalf("Binding: %v", err)
	}
	if binding.Revision != managerTestID(2) || binding.ControlKey != managerControlKey ||
		binding.Workspace.WorkspaceID != "ws-manager" || binding.Workspace.MemberID != "member-manager" {
		t.Fatalf("persisted binding = %+v", binding)
	}

	state, err = h.manager.Status(context.Background(), id)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	requireAuthStatus(t, state, AuthStatusBound)
	if state.Attempt != nil {
		t.Fatalf("committed attempt leaked into status: %+v", state.Attempt)
	}
}

func TestManagerPollSingleflight(t *testing.T) {
	t.Run("eight concurrent polls share one token exchange", func(t *testing.T) {
		clock := newManagerClock(managerTestBaseTime)
		upstream := newFakeManagerUpstream()
		gate := make(chan struct{})
		upstream.tokenGate = gate
		upstream.tokenStarted = make(chan struct{})
		h := newManagerHarness(t, clock, upstream, nil)
		id := managerIdentity("opendesign", 0xab, "cfg-1")

		state, err := h.manager.Start(context.Background(), id)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		attemptID := requireAttemptID(t, state)
		clock.Advance(3 * time.Second)

		type pollResult struct {
			state AuthState
			err   error
		}
		results := make(chan pollResult, 8)
		for i := 0; i < 8; i++ {
			go func() {
				state, err := h.manager.Poll(context.Background(), id, attemptID)
				results <- pollResult{state: state, err: err}
			}()
		}
		<-upstream.tokenStarted
		if got := upstream.tokens.Load(); got != 1 {
			t.Fatalf("concurrent token exchanges = %d, want 1", got)
		}
		close(gate)
		for i := 0; i < 8; i++ {
			result := <-results
			if result.err != nil {
				t.Fatalf("concurrent Poll: %v", result.err)
			}
			requireAuthStatus(t, result.state, AuthStatusAwaitingBinding)
		}
		if got := upstream.tokens.Load(); got != 1 {
			t.Fatalf("final token exchanges = %d, want 1", got)
		}
		if got := upstream.directories.Load(); got != 1 {
			t.Fatalf("directory requests = %d, want 1", got)
		}
	})

	t.Run("directory retry does not exchange the token twice", func(t *testing.T) {
		clock := newManagerClock(managerTestBaseTime)
		upstream := newFakeManagerUpstream()
		upstream.directoryResponses = []fakeManagerResponse{
			{err: errors.New("synthetic directory network failure")},
			{status: http.StatusOK, body: managerWorkspaceBody},
		}
		h := newManagerHarness(t, clock, upstream, nil)
		id := managerIdentity("opendesign", 0xab, "cfg-1")

		state, err := h.manager.Start(context.Background(), id)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		attemptID := requireAttemptID(t, state)
		clock.Advance(3 * time.Second)

		state, err = h.manager.Poll(context.Background(), id, attemptID)
		if err != nil {
			t.Fatalf("Poll with directory failure: %v", err)
		}
		requireAuthStatus(t, state, AuthStatusPending)
		if state.ErrorCode != CodeNetworkError {
			t.Fatalf("directory failure code = %q, want %q", state.ErrorCode, CodeNetworkError)
		}
		if got := upstream.tokens.Load(); got != 1 {
			t.Fatalf("token exchanges after directory failure = %d, want 1", got)
		}

		clock.Advance(3 * time.Second)
		state, err = h.manager.Poll(context.Background(), id, attemptID)
		if err != nil {
			t.Fatalf("Poll directory retry: %v", err)
		}
		requireAuthStatus(t, state, AuthStatusAwaitingBinding)
		if got := upstream.tokens.Load(); got != 1 {
			t.Fatalf("token exchanges after directory retry = %d, want 1", got)
		}
		if got := upstream.directories.Load(); got != 2 {
			t.Fatalf("directory requests = %d, want 2", got)
		}
	})
}

func TestManagerLimits(t *testing.T) {
	clock := newManagerClock(managerTestBaseTime)
	upstream := newFakeManagerUpstream()
	upstream.startResponses = []fakeManagerResponse{
		{status: http.StatusCreated, body: managerStartBody(managerTestBaseTime.Add(time.Hour), 1)},
		{status: http.StatusCreated, body: managerStartBody(managerTestBaseTime.Add(5*time.Minute), 7)},
		{status: http.StatusCreated, body: managerStartBody(managerTestBaseTime.Add(time.Hour), 3)},
		{status: http.StatusCreated, body: managerStartBody(managerTestBaseTime.Add(time.Hour), 3)},
		{status: http.StatusCreated, body: managerStartBody(managerTestBaseTime.Add(time.Hour), 3)},
	}
	stubManagerRandomIDs(t, managerTestID(1), managerTestID(2), managerTestID(3), managerTestID(4), managerTestID(5))
	h := newManagerHarness(t, clock, upstream, nil)

	first, err := h.manager.Start(context.Background(), managerIdentity("provider-a", 0x01, "cfg"))
	if err != nil {
		t.Fatalf("Start provider-a: %v", err)
	}
	if first.Attempt == nil {
		t.Fatal("missing first attempt projection")
	}
	if first.Attempt.PollAfterSeconds != 2 {
		t.Fatalf("poll interval = %d, want local minimum 2", first.Attempt.PollAfterSeconds)
	}
	if want := managerTestBaseTime.Add(15 * time.Minute); !first.Attempt.ExpiresAt.Equal(want) {
		t.Fatalf("effective expiry = %s, want %s", first.Attempt.ExpiresAt, want)
	}

	second, err := h.manager.Start(context.Background(), managerIdentity("provider-b", 0x02, "cfg"))
	if err != nil {
		t.Fatalf("Start provider-b: %v", err)
	}
	if second.Attempt == nil || second.Attempt.PollAfterSeconds != 7 {
		t.Fatalf("server poll interval not honored: %+v", second.Attempt)
	}
	if want := managerTestBaseTime.Add(5 * time.Minute); !second.Attempt.ExpiresAt.Equal(want) {
		t.Fatalf("server expiry not honored: %s, want %s", second.Attempt.ExpiresAt, want)
	}
	if _, err := h.manager.Start(context.Background(), managerIdentity("provider-c", 0x03, "cfg")); err != nil {
		t.Fatalf("Start provider-c: %v", err)
	}
	if _, err := h.manager.Start(context.Background(), managerIdentity("provider-d", 0x04, "cfg")); err != nil {
		t.Fatalf("Start provider-d: %v", err)
	}
	if _, err := h.manager.Start(context.Background(), managerIdentity("provider-e", 0x05, "cfg")); err == nil {
		t.Fatal("fifth active provider was accepted")
	} else {
		requireErrorCode(t, err, CodeAuthorizationBusy)
	}

	replacement, err := h.manager.Start(context.Background(), managerIdentity("provider-a", 0x01, "cfg"))
	if err != nil {
		t.Fatalf("replace provider-a attempt: %v", err)
	}
	if replacement.Attempt == nil || replacement.Attempt.ID == first.Attempt.ID {
		t.Fatalf("same-provider Start did not replace the attempt: old=%+v new=%+v", first.Attempt, replacement.Attempt)
	}
	if _, err := h.manager.Poll(context.Background(), managerIdentity("provider-a", 0x01, "cfg"), first.Attempt.ID); err == nil {
		t.Fatal("old replaced attempt was accepted")
	} else {
		requireErrorCode(t, err, CodeAuthorizationExpired)
	}
	if _, err := h.manager.Start(context.Background(), managerIdentity("provider-e", 0x05, "cfg")); err == nil {
		t.Fatal("replacement incorrectly freed an active slot")
	} else {
		requireErrorCode(t, err, CodeAuthorizationBusy)
	}
}

func TestManagerLimitsTerminalReplacement(t *testing.T) {
	clock := newManagerClock(managerTestBaseTime)
	upstream := newFakeManagerUpstream()
	upstream.tokenResponses = []fakeManagerResponse{{status: http.StatusOK, body: `{"status":"denied"}`}}
	h := newManagerHarness(t, clock, upstream, nil)

	var firstID string
	for i := 0; i < 4; i++ {
		state, err := h.manager.Start(context.Background(), managerIdentity(fmt.Sprintf("provider-%d", i), byte(i+1), "cfg"))
		if err != nil {
			t.Fatalf("Start provider-%d: %v", i, err)
		}
		if i == 0 {
			firstID = requireAttemptID(t, state)
		}
	}
	clock.Advance(3 * time.Second)
	state, err := h.manager.Poll(context.Background(), managerIdentity("provider-0", 0x01, "cfg"), firstID)
	if err != nil {
		t.Fatalf("Poll provider-0: %v", err)
	}
	requireAuthStatus(t, state, AuthStatusError)

	if _, err := h.manager.Start(context.Background(), managerIdentity("provider-4", 0x05, "cfg")); err != nil {
		t.Fatalf("Start provider-4 after one terminal record: %v", err)
	}
	if _, err := h.manager.Start(context.Background(), managerIdentity("provider-0", 0x01, "cfg")); err == nil {
		t.Fatal("replacing a terminal record bypassed the active cap")
	} else {
		requireErrorCode(t, err, CodeAuthorizationBusy)
	}
}

func TestManagerStartOperationReservations(t *testing.T) {
	type startResult struct {
		state AuthState
		err   error
	}

	t.Run("replacement and cancel abort blocked starts", func(t *testing.T) {
		upstream := newFakeManagerUpstream()
		gate := make(chan struct{})
		upstream.startGate = gate
		upstream.startStarted = make(chan struct{}, 4)
		h := newManagerHarness(t, newManagerClock(managerTestBaseTime), upstream, nil)
		id := managerIdentity("opendesign", 0xab, "cfg")

		var closeOnce sync.Once
		closeGate := func() { closeOnce.Do(func() { close(gate) }) }
		t.Cleanup(closeGate)

		first := make(chan startResult, 1)
		go func() {
			state, err := h.manager.Start(context.Background(), id)
			first <- startResult{state: state, err: err}
		}()
		waitManagerUpstream(t, upstream.startStarted, "first Start")

		second := make(chan startResult, 1)
		go func() {
			state, err := h.manager.Start(context.Background(), id)
			second <- startResult{state: state, err: err}
		}()
		waitManagerUpstream(t, upstream.startStarted, "replacement Start")

		select {
		case result := <-first:
			requireErrorCode(t, result.err, CodeAuthorizationExpired)
		case <-time.After(2 * time.Second):
			closeGate()
			t.Fatal("replaced Start kept its external request running")
		}

		state, err := h.manager.Status(context.Background(), id)
		if err != nil {
			t.Fatalf("Status after replacement: %v", err)
		}
		attemptID := requireAttemptID(t, state)
		if _, err := h.manager.Cancel(context.Background(), id, attemptID); err != nil {
			t.Fatalf("Cancel replacement: %v", err)
		}
		select {
		case result := <-second:
			requireErrorCode(t, result.err, CodeAuthorizationExpired)
		case <-time.After(2 * time.Second):
			closeGate()
			t.Fatal("canceled Start kept its external request running")
		}
		if got := upstream.starts.Load(); got != 2 {
			t.Fatalf("Start requests = %d, want 2", got)
		}
		closeGate()
	})

	t.Run("replacement churn retains reservations until requests exit", func(t *testing.T) {
		upstream := newFakeManagerUpstream()
		gate := make(chan struct{})
		upstream.startGate = gate
		upstream.startIgnoreCancel = true
		upstream.startStarted = make(chan struct{}, 8)
		h := newManagerHarness(t, newManagerClock(managerTestBaseTime), upstream, nil)
		id := managerIdentity("opendesign", 0xab, "cfg")

		var closeOnce sync.Once
		closeGate := func() { closeOnce.Do(func() { close(gate) }) }
		t.Cleanup(closeGate)

		results := make([]chan startResult, maxActiveAttempts)
		for i := range results {
			results[i] = make(chan startResult, 1)
			go func(out chan<- startResult) {
				state, err := h.manager.Start(context.Background(), id)
				out <- startResult{state: state, err: err}
			}(results[i])
			waitManagerUpstream(t, upstream.startStarted, "churn Start")
		}

		fifth := make(chan startResult, 1)
		go func() {
			state, err := h.manager.Start(context.Background(), id)
			fifth <- startResult{state: state, err: err}
		}()
		select {
		case result := <-fifth:
			if result.err == nil {
				t.Fatal("fifth in-flight Start was accepted")
			}
			requireErrorCode(t, result.err, CodeAuthorizationBusy)
		case <-time.After(2 * time.Second):
			closeGate()
			t.Fatal("fifth in-flight Start was not limited")
		}
		if got := upstream.starts.Load(); got != maxActiveAttempts {
			t.Fatalf("Start requests = %d, want %d", got, maxActiveAttempts)
		}

		state, err := h.manager.Status(context.Background(), id)
		if err != nil {
			t.Fatalf("Status before cancel: %v", err)
		}
		if _, err := h.manager.Cancel(context.Background(), id, requireAttemptID(t, state)); err != nil {
			t.Fatalf("Cancel current Start: %v", err)
		}

		sixth := make(chan startResult, 1)
		go func() {
			state, err := h.manager.Start(context.Background(), id)
			sixth <- startResult{state: state, err: err}
		}()
		select {
		case result := <-sixth:
			if result.err == nil {
				t.Fatal("Start reused a canceled external reservation")
			}
			requireErrorCode(t, result.err, CodeAuthorizationBusy)
		case <-time.After(2 * time.Second):
			closeGate()
			t.Fatal("canceled Start released its reservation before the request exited")
		}

		closeGate()
		for _, result := range results {
			<-result
		}
		if state, err := h.manager.Start(context.Background(), id); err != nil {
			t.Fatalf("Start after reservations released: %v", err)
		} else {
			requireAuthStatus(t, state, AuthStatusPending)
		}
	})
}

func TestManagerRebindRevision(t *testing.T) {
	clock := newManagerClock(managerTestBaseTime)
	upstream := newFakeManagerUpstream()
	stubManagerRandomIDs(t, managerTestID(1), managerTestID(2), managerTestID(3), managerTestID(2), managerTestID(4))
	h := newManagerHarness(t, clock, upstream, nil)
	id := managerIdentity("opendesign", 0xab, "cfg")

	state, err := h.manager.Start(context.Background(), id)
	if err != nil {
		t.Fatalf("Start first binding: %v", err)
	}
	attemptID := requireAttemptID(t, state)
	clock.Advance(3 * time.Second)
	if _, err := h.manager.Poll(context.Background(), id, attemptID); err != nil {
		t.Fatalf("Poll first binding: %v", err)
	}
	state, err = h.manager.Confirm(context.Background(), id, attemptID)
	if err != nil {
		t.Fatalf("Confirm first binding: %v", err)
	}
	removedRevision := state.BindingRevision
	if _, err := h.manager.Remove(context.Background(), id, removedRevision); err != nil {
		t.Fatalf("Remove first binding: %v", err)
	}

	state, err = h.manager.Start(context.Background(), id)
	if err != nil {
		t.Fatalf("Start rebind: %v", err)
	}
	attemptID = requireAttemptID(t, state)
	clock.Advance(3 * time.Second)
	if _, err := h.manager.Poll(context.Background(), id, attemptID); err != nil {
		t.Fatalf("Poll rebind: %v", err)
	}
	state, err = h.manager.Confirm(context.Background(), id, attemptID)
	if err != nil {
		t.Fatalf("Confirm rebind: %v", err)
	}
	if state.BindingRevision == removedRevision || state.BindingRevision != managerTestID(4) {
		t.Fatalf("rebind reused a retired revision: %q (removed %q)", state.BindingRevision, removedRevision)
	}
}

func TestManagerTerminal(t *testing.T) {
	t.Run("denied stops polling", func(t *testing.T) {
		h := newManagerHarness(t, newManagerClock(managerTestBaseTime), newFakeManagerUpstream(), nil)
		h.upstream.tokenResponses = []fakeManagerResponse{{status: http.StatusOK, body: `{"status":"denied"}`}}
		id := managerIdentity("opendesign", 0xab, "cfg")
		state, err := h.manager.Start(context.Background(), id)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		attemptID := requireAttemptID(t, state)
		h.clock.Advance(3 * time.Second)
		state, err = h.manager.Poll(context.Background(), id, attemptID)
		if err != nil {
			t.Fatalf("Poll denied: %v", err)
		}
		requireAuthStatus(t, state, AuthStatusError)
		if state.ErrorCode != CodeAuthorizationDenied {
			t.Fatalf("denied code = %q", state.ErrorCode)
		}
		h.clock.Advance(time.Minute)
		state, err = h.manager.Poll(context.Background(), id, attemptID)
		if err != nil {
			t.Fatalf("Poll after denial: %v", err)
		}
		requireAuthStatus(t, state, AuthStatusError)
		if got := h.upstream.tokens.Load(); got != 1 {
			t.Fatalf("token exchanges after denial = %d, want 1", got)
		}
	})

	t.Run("server expired stops polling", func(t *testing.T) {
		h := newManagerHarness(t, newManagerClock(managerTestBaseTime), newFakeManagerUpstream(), nil)
		h.upstream.tokenResponses = []fakeManagerResponse{{status: http.StatusOK, body: `{"status":"expired"}`}}
		id := managerIdentity("opendesign", 0xab, "cfg")
		state, err := h.manager.Start(context.Background(), id)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		attemptID := requireAttemptID(t, state)
		h.clock.Advance(3 * time.Second)
		state, err = h.manager.Poll(context.Background(), id, attemptID)
		if err != nil {
			t.Fatalf("Poll expired: %v", err)
		}
		requireAuthStatus(t, state, AuthStatusExpired)
		h.clock.Advance(time.Minute)
		state, err = h.manager.Poll(context.Background(), id, attemptID)
		if err != nil {
			t.Fatalf("Poll after expiry: %v", err)
		}
		requireAuthStatus(t, state, AuthStatusExpired)
		if got := h.upstream.tokens.Load(); got != 1 {
			t.Fatalf("token exchanges after expiry = %d, want 1", got)
		}
	})

	for _, test := range []struct {
		name     string
		status   int
		wantCode string
	}{
		{"401 stops polling", http.StatusUnauthorized, CodeAuthRequired},
		{"403 stops polling", http.StatusForbidden, CodeForbidden},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			h := newManagerHarness(t, newManagerClock(managerTestBaseTime), newFakeManagerUpstream(), nil)
			h.upstream.tokenResponses = []fakeManagerResponse{{status: test.status}}
			id := managerIdentity("opendesign", 0xab, "cfg")
			state, err := h.manager.Start(context.Background(), id)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			attemptID := requireAttemptID(t, state)
			h.clock.Advance(3 * time.Second)
			state, err = h.manager.Poll(context.Background(), id, attemptID)
			if err != nil {
				t.Fatalf("Poll HTTP %d: %v", test.status, err)
			}
			requireAuthStatus(t, state, AuthStatusError)
			if state.ErrorCode != test.wantCode {
				t.Fatalf("error code = %q, want %q", state.ErrorCode, test.wantCode)
			}
			h.clock.Advance(time.Minute)
			state, err = h.manager.Poll(context.Background(), id, attemptID)
			if err != nil {
				t.Fatalf("Poll after terminal HTTP %d: %v", test.status, err)
			}
			requireAuthStatus(t, state, AuthStatusError)
			if got := h.upstream.tokens.Load(); got != 1 {
				t.Fatalf("token exchanges = %d, want 1", got)
			}
		})
	}

	t.Run("429 waits without extending expiry", func(t *testing.T) {
		clock := newManagerClock(managerTestBaseTime)
		upstream := newFakeManagerUpstream()
		upstream.startResponses = []fakeManagerResponse{{status: http.StatusCreated, body: managerStartBody(managerTestBaseTime.Add(10*time.Minute), 3)}}
		upstream.tokenResponses = []fakeManagerResponse{{status: http.StatusTooManyRequests}}
		h := newManagerHarness(t, clock, upstream, nil)
		id := managerIdentity("opendesign", 0xab, "cfg")
		state, err := h.manager.Start(context.Background(), id)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		attemptID := requireAttemptID(t, state)
		expires := state.Attempt.ExpiresAt
		clock.Advance(3 * time.Second)

		state, err = h.manager.Poll(context.Background(), id, attemptID)
		if err != nil {
			t.Fatalf("Poll 429: %v", err)
		}
		requireAuthStatus(t, state, AuthStatusPending)
		if state.ErrorCode != CodeRateLimited {
			t.Fatalf("429 code = %q", state.ErrorCode)
		}
		if state.Attempt == nil || !state.Attempt.ExpiresAt.Equal(expires) {
			t.Fatalf("429 changed expiry: %+v", state.Attempt)
		}
		if _, err := h.manager.Poll(context.Background(), id, attemptID); err != nil {
			t.Fatalf("immediate Poll after 429: %v", err)
		}
		if got := upstream.tokens.Load(); got != 1 {
			t.Fatalf("immediate 429 retry count = %d, want 1", got)
		}
		clock.Advance(3 * time.Second)
		state, err = h.manager.Poll(context.Background(), id, attemptID)
		if err != nil {
			t.Fatalf("delayed Poll after 429: %v", err)
		}
		requireAuthStatus(t, state, AuthStatusPending)
		if state.Attempt == nil || !state.Attempt.ExpiresAt.Equal(expires) {
			t.Fatalf("429 retry changed expiry: %+v", state.Attempt)
		}
		if got := upstream.tokens.Load(); got != 2 {
			t.Fatalf("delayed 429 retry count = %d, want 2", got)
		}
	})

	t.Run("network waits without extending expiry", func(t *testing.T) {
		clock := newManagerClock(managerTestBaseTime)
		upstream := newFakeManagerUpstream()
		upstream.startResponses = []fakeManagerResponse{{status: http.StatusCreated, body: managerStartBody(managerTestBaseTime.Add(10*time.Minute), 3)}}
		upstream.tokenResponses = []fakeManagerResponse{{err: errors.New("synthetic token network failure")}}
		h := newManagerHarness(t, clock, upstream, nil)
		id := managerIdentity("opendesign", 0xab, "cfg")
		state, err := h.manager.Start(context.Background(), id)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		attemptID := requireAttemptID(t, state)
		expires := state.Attempt.ExpiresAt
		clock.Advance(3 * time.Second)

		state, err = h.manager.Poll(context.Background(), id, attemptID)
		if err != nil {
			t.Fatalf("Poll network failure: %v", err)
		}
		requireAuthStatus(t, state, AuthStatusPending)
		if state.ErrorCode != CodeNetworkError {
			t.Fatalf("network code = %q", state.ErrorCode)
		}
		state, err = h.manager.Poll(context.Background(), id, attemptID)
		if err != nil {
			t.Fatalf("immediate Poll after network failure: %v", err)
		}
		if got := upstream.tokens.Load(); got != 1 {
			t.Fatalf("immediate network retry count = %d, want 1", got)
		}
		clock.Advance(3 * time.Second)
		state, err = h.manager.Poll(context.Background(), id, attemptID)
		if err != nil {
			t.Fatalf("delayed Poll after network failure: %v", err)
		}
		if state.Attempt == nil || !state.Attempt.ExpiresAt.Equal(expires) {
			t.Fatalf("network retry changed expiry: %+v", state.Attempt)
		}
		if got := upstream.tokens.Load(); got != 2 {
			t.Fatalf("delayed network retry count = %d, want 2", got)
		}
	})

	t.Run("fake clock expiry releases an active slot", func(t *testing.T) {
		clock := newManagerClock(managerTestBaseTime)
		upstream := newFakeManagerUpstream()
		upstream.startResponses = []fakeManagerResponse{{status: http.StatusCreated, body: managerStartBody(managerTestBaseTime.Add(5*time.Minute), 2)}}
		h := newManagerHarness(t, clock, upstream, nil)
		for i := 0; i < 4; i++ {
			if _, err := h.manager.Start(context.Background(), managerIdentity(fmt.Sprintf("provider-%d", i), byte(i+1), "cfg")); err != nil {
				t.Fatalf("Start provider-%d: %v", i, err)
			}
		}
		if _, err := h.manager.Start(context.Background(), managerIdentity("provider-x", 0x0f, "cfg")); err == nil {
			t.Fatal("fifth provider accepted before expiry")
		}
		clock.Advance(5 * time.Minute)
		if _, err := h.manager.Start(context.Background(), managerIdentity("provider-x", 0x0f, "cfg")); err != nil {
			t.Fatalf("Start after expiry did not release a slot: %v", err)
		}
	})
}

func TestManagerPollCallerCancelCooldown(t *testing.T) {
	t.Run("canceled token exchange keeps the poll interval", func(t *testing.T) {
		clock := newManagerClock(managerTestBaseTime)
		upstream := newFakeManagerUpstream()
		upstream.tokenGate = make(chan struct{})
		upstream.tokenStarted = make(chan struct{})
		h := newManagerHarness(t, clock, upstream, nil)
		id := managerIdentity("opendesign", 0xab, "cfg")

		state, err := h.manager.Start(context.Background(), id)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		attemptID := requireAttemptID(t, state)
		clock.Advance(3 * time.Second)

		callerCtx, cancel := context.WithCancel(context.Background())
		pollDone := make(chan error, 1)
		go func() {
			_, err := h.manager.Poll(callerCtx, id, attemptID)
			pollDone <- err
		}()
		<-upstream.tokenStarted
		cancel()
		select {
		case err := <-pollDone:
			requireErrorCode(t, err, CodeCanceled)
		case <-time.After(2 * time.Second):
			t.Fatal("canceled token Poll did not return")
		}
		close(upstream.tokenGate)

		state, err = h.manager.Poll(context.Background(), id, attemptID)
		if err != nil {
			t.Fatalf("immediate Poll after canceled token: %v", err)
		}
		requireAuthStatus(t, state, AuthStatusPending)
		if got := upstream.tokens.Load(); got != 1 {
			t.Fatalf("immediate token requests after caller cancel = %d, want 1", got)
		}

		clock.Advance(3 * time.Second)
		if _, err := h.manager.Poll(context.Background(), id, attemptID); err != nil {
			t.Fatalf("Poll after cooldown: %v", err)
		}
		if got := upstream.tokens.Load(); got != 2 {
			t.Fatalf("token requests after cooldown = %d, want 2", got)
		}
	})

	t.Run("canceled directory read keeps the poll interval", func(t *testing.T) {
		clock := newManagerClock(managerTestBaseTime)
		upstream := newFakeManagerUpstream()
		upstream.directoryGate = make(chan struct{})
		upstream.directoryStarted = make(chan struct{}, 1)
		h := newManagerHarness(t, clock, upstream, nil)
		id := managerIdentity("opendesign", 0xab, "cfg")

		state, err := h.manager.Start(context.Background(), id)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		attemptID := requireAttemptID(t, state)
		clock.Advance(3 * time.Second)

		callerCtx, cancel := context.WithCancel(context.Background())
		pollDone := make(chan error, 1)
		go func() {
			_, err := h.manager.Poll(callerCtx, id, attemptID)
			pollDone <- err
		}()
		waitManagerUpstream(t, upstream.directoryStarted, "directory read")
		cancel()
		select {
		case err := <-pollDone:
			requireErrorCode(t, err, CodeCanceled)
		case <-time.After(2 * time.Second):
			t.Fatal("canceled directory Poll did not return")
		}
		close(upstream.directoryGate)

		state, err = h.manager.Poll(context.Background(), id, attemptID)
		if err != nil {
			t.Fatalf("immediate Poll after canceled directory: %v", err)
		}
		requireAuthStatus(t, state, AuthStatusPending)
		if got := upstream.directories.Load(); got != 1 {
			t.Fatalf("immediate directory requests after caller cancel = %d, want 1", got)
		}
		if got := upstream.tokens.Load(); got != 1 {
			t.Fatalf("token requests after caller cancel = %d, want 1", got)
		}

		clock.Advance(3 * time.Second)
		if _, err := h.manager.Poll(context.Background(), id, attemptID); err != nil {
			t.Fatalf("Poll directory after cooldown: %v", err)
		}
		if got := upstream.directories.Load(); got != 2 {
			t.Fatalf("directory requests after cooldown = %d, want 2", got)
		}
		if got := upstream.tokens.Load(); got != 1 {
			t.Fatalf("directory retry exchanged the token again: %d", got)
		}
	})
}

func TestManagerCancelThenGrant(t *testing.T) {
	clock := newManagerClock(managerTestBaseTime)
	upstream := newFakeManagerUpstream()
	upstream.tokenGate = make(chan struct{})
	upstream.tokenStarted = make(chan struct{})
	h := newManagerHarness(t, clock, upstream, nil)
	id := managerIdentity("opendesign", 0xab, "cfg")

	var writes atomic.Int32
	originalWrite := managerWriteBindings
	stubManagerWrite(t, func(ctx context.Context, path string, bindings []Binding) (CommitResult, error) {
		writes.Add(1)
		return originalWrite(ctx, path, bindings)
	})

	state, err := h.manager.Start(context.Background(), id)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	attemptID := requireAttemptID(t, state)
	clock.Advance(3 * time.Second)

	pollDone := make(chan error, 1)
	go func() {
		_, err := h.manager.Poll(context.Background(), id, attemptID)
		pollDone <- err
	}()
	<-upstream.tokenStarted
	state, err = h.manager.Cancel(context.Background(), id, attemptID)
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	requireAuthStatus(t, state, AuthStatusNone)
	select {
	case err := <-pollDone:
		if err != nil {
			t.Fatalf("late Poll: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(upstream.tokenGate)
		t.Fatal("Cancel did not abort the in-flight token request")
	}
	close(upstream.tokenGate)
	if got := writes.Load(); got != 0 {
		t.Fatalf("writes after cancel = %d, want 0", got)
	}
	if got := upstream.directories.Load(); got != 0 {
		t.Fatalf("directory requests after cancel = %d, want 0", got)
	}
	requireNoBindingFile(t, h.path)
	if _, err := h.manager.Binding(context.Background(), id); err == nil {
		t.Fatal("late approved grant created a binding")
	}
	if _, err := h.manager.Confirm(context.Background(), id, attemptID); err == nil {
		t.Fatal("Confirm after cancel succeeded")
	} else {
		requireErrorCode(t, err, CodeAuthorizationExpired)
	}
}

func TestManagerCloseCancelsInFlightPoll(t *testing.T) {
	clock := newManagerClock(managerTestBaseTime)
	upstream := newFakeManagerUpstream()
	upstream.tokenGate = make(chan struct{})
	upstream.tokenStarted = make(chan struct{})
	h := newManagerHarness(t, clock, upstream, nil)
	id := managerIdentity("opendesign", 0xab, "cfg")

	var writes atomic.Int32
	originalWrite := managerWriteBindings
	stubManagerWrite(t, func(ctx context.Context, path string, bindings []Binding) (CommitResult, error) {
		writes.Add(1)
		return originalWrite(ctx, path, bindings)
	})

	state, err := h.manager.Start(context.Background(), id)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	attemptID := requireAttemptID(t, state)
	clock.Advance(3 * time.Second)

	pollDone := make(chan error, 1)
	go func() {
		_, err := h.manager.Poll(context.Background(), id, attemptID)
		pollDone <- err
	}()
	<-upstream.tokenStarted
	h.manager.Close()
	close(upstream.tokenGate)
	if err := <-pollDone; err != nil {
		t.Fatalf("Poll after Close: %v", err)
	}
	if got := writes.Load(); got != 0 {
		t.Fatalf("writes after Close = %d, want 0", got)
	}
	if got := upstream.directories.Load(); got != 0 {
		t.Fatalf("directory requests after Close = %d, want 0", got)
	}
	requireNoBindingFile(t, h.path)
	if _, err := h.manager.Status(context.Background(), id); err == nil {
		t.Fatal("Status succeeded after Close")
	}
}

func TestManagerReauthCancel(t *testing.T) {
	clock := newManagerClock(managerTestBaseTime)
	upstream := newFakeManagerUpstream()
	upstream.tokenGate = make(chan struct{})
	upstream.tokenStarted = make(chan struct{})
	initial := []Binding{quotaTestBinding("opendesign", 0xab)}
	h := newManagerHarness(t, clock, upstream, initial)
	id := managerIdentity("opendesign", 0xab, "cfg-reauth")
	before, err := os.ReadFile(h.path)
	if err != nil {
		t.Fatalf("read initial binding file: %v", err)
	}

	state, err := h.manager.Start(context.Background(), id)
	if err != nil {
		t.Fatalf("Start reauth: %v", err)
	}
	attemptID := requireAttemptID(t, state)
	clock.Advance(3 * time.Second)

	pollDone := make(chan error, 1)
	go func() {
		_, err := h.manager.Poll(context.Background(), id, attemptID)
		pollDone <- err
	}()
	<-upstream.tokenStarted
	state, err = h.manager.Cancel(context.Background(), id, attemptID)
	if err != nil {
		t.Fatalf("Cancel reauth: %v", err)
	}
	requireAuthStatus(t, state, AuthStatusBound)
	close(upstream.tokenGate)
	if err := <-pollDone; err != nil {
		t.Fatalf("late reauth Poll: %v", err)
	}

	binding, err := h.manager.Binding(context.Background(), id)
	if err != nil {
		t.Fatalf("Binding after cancel: %v", err)
	}
	if binding.Revision != quotaTestRevision || binding.ControlKey != "ctl-synthetic-opendesign" {
		t.Fatalf("old binding changed: %+v", binding)
	}
	after, err := os.ReadFile(h.path)
	if err != nil {
		t.Fatalf("read binding file after cancel: %v", err)
	}
	if string(before) != string(after) {
		t.Fatal("cancel wrote the binding file")
	}
	if _, err := h.manager.Confirm(context.Background(), id, attemptID); err == nil {
		t.Fatal("late reauth Confirm succeeded")
	} else {
		requireErrorCode(t, err, CodeAuthorizationExpired)
	}
}

func TestManagerStaleIdentity(t *testing.T) {
	t.Run("changed config revision cannot confirm", func(t *testing.T) {
		h := newManagerHarness(t, newManagerClock(managerTestBaseTime), newFakeManagerUpstream(), nil)
		id := managerIdentity("opendesign", 0xab, "cfg-1")
		state, err := h.manager.Start(context.Background(), id)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		attemptID := requireAttemptID(t, state)
		h.clock.Advance(3 * time.Second)
		if _, err := h.manager.Poll(context.Background(), id, attemptID); err != nil {
			t.Fatalf("Poll: %v", err)
		}
		stale := managerIdentity("opendesign", 0xab, "cfg-2")
		if _, err := h.manager.Confirm(context.Background(), stale, attemptID); err == nil {
			t.Fatal("stale config revision confirmed")
		} else {
			requireErrorCode(t, err, CodeConfigChanged)
		}
		requireNoBindingFile(t, h.path)
		if _, err := h.manager.Confirm(context.Background(), id, attemptID); err != nil {
			t.Fatalf("current config revision could not confirm: %v", err)
		}
	})

	t.Run("changed inference digest cannot confirm or poll", func(t *testing.T) {
		h := newManagerHarness(t, newManagerClock(managerTestBaseTime), newFakeManagerUpstream(), nil)
		id := managerIdentity("opendesign", 0x11, "cfg")
		state, err := h.manager.Start(context.Background(), id)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		attemptID := requireAttemptID(t, state)
		h.clock.Advance(3 * time.Second)
		if _, err := h.manager.Poll(context.Background(), id, attemptID); err != nil {
			t.Fatalf("Poll: %v", err)
		}
		changed := managerIdentity("opendesign", 0x12, "cfg")
		if _, err := h.manager.Poll(context.Background(), changed, attemptID); err == nil {
			t.Fatal("changed digest polled")
		} else {
			requireErrorCode(t, err, CodeConfigChanged)
		}
		if _, err := h.manager.Confirm(context.Background(), changed, attemptID); err == nil {
			t.Fatal("changed digest confirmed")
		} else {
			requireErrorCode(t, err, CodeConfigChanged)
		}
		requireNoBindingFile(t, h.path)
	})

	t.Run("old core attempt cannot confirm after replacement", func(t *testing.T) {
		h := newManagerHarness(t, newManagerClock(managerTestBaseTime), newFakeManagerUpstream(), nil)
		id := managerIdentity("opendesign", 0xab, "cfg")
		first, err := h.manager.Start(context.Background(), id)
		if err != nil {
			t.Fatalf("Start first: %v", err)
		}
		firstID := requireAttemptID(t, first)
		h.clock.Advance(3 * time.Second)
		if _, err := h.manager.Poll(context.Background(), id, firstID); err != nil {
			t.Fatalf("Poll first: %v", err)
		}
		second, err := h.manager.Start(context.Background(), id)
		if err != nil {
			t.Fatalf("Start second: %v", err)
		}
		secondID := requireAttemptID(t, second)
		if secondID == firstID {
			t.Fatal("replacement reused the old attempt id")
		}
		h.clock.Advance(3 * time.Second)
		if _, err := h.manager.Poll(context.Background(), id, secondID); err != nil {
			t.Fatalf("Poll second: %v", err)
		}
		if _, err := h.manager.Confirm(context.Background(), id, firstID); err == nil {
			t.Fatal("old attempt confirmed")
		} else {
			requireErrorCode(t, err, CodeAuthorizationExpired)
		}
		requireNoBindingFile(t, h.path)
		if _, err := h.manager.Confirm(context.Background(), id, secondID); err != nil {
			t.Fatalf("current attempt could not confirm: %v", err)
		}
	})
}

func TestManagerCommit(t *testing.T) {
	t.Run("pre-rename failure is not bound and can be retried", func(t *testing.T) {
		h := newManagerHarness(t, newManagerClock(managerTestBaseTime), newFakeManagerUpstream(), nil)
		id := managerIdentity("opendesign", 0xab, "cfg")
		state, err := h.manager.Start(context.Background(), id)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		attemptID := requireAttemptID(t, state)
		h.clock.Advance(3 * time.Second)
		if _, err := h.manager.Poll(context.Background(), id, attemptID); err != nil {
			t.Fatalf("Poll: %v", err)
		}

		originalWrite := managerWriteBindings
		stubManagerWrite(t, func(context.Context, string, []Binding) (CommitResult, error) {
			return CommitResult{Committed: false}, nil
		})
		if _, err := h.manager.Confirm(context.Background(), id, attemptID); err == nil {
			t.Fatal("pre-rename failure reported success")
		}
		state, err = h.manager.Status(context.Background(), id)
		if err != nil {
			t.Fatalf("Status after failed commit: %v", err)
		}
		requireAuthStatus(t, state, AuthStatusAwaitingBinding)
		requireNoBindingFile(t, h.path)

		managerWriteBindings = originalWrite
		state, err = h.manager.Confirm(context.Background(), id, attemptID)
		if err != nil {
			t.Fatalf("Confirm retry: %v", err)
		}
		requireAuthStatus(t, state, AuthStatusBound)
	})

	t.Run("committed with directory warning is bound", func(t *testing.T) {
		h := newManagerHarness(t, newManagerClock(managerTestBaseTime), newFakeManagerUpstream(), nil)
		id := managerIdentity("opendesign", 0xab, "cfg")
		state, err := h.manager.Start(context.Background(), id)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		attemptID := requireAttemptID(t, state)
		h.clock.Advance(3 * time.Second)
		if _, err := h.manager.Poll(context.Background(), id, attemptID); err != nil {
			t.Fatalf("Poll: %v", err)
		}

		previousSync := syncQuotaAccountsDir
		syncQuotaAccountsDir = func(string) error {
			return errors.New("synthetic directory sync failure")
		}
		t.Cleanup(func() { syncQuotaAccountsDir = previousSync })
		state, err = h.manager.Confirm(context.Background(), id, attemptID)
		if err != nil {
			t.Fatalf("Confirm with warning: %v", err)
		}
		requireAuthStatus(t, state, AuthStatusBound)
		if len(state.Warnings) != 1 || state.Warnings[0] != quotaAccountsDirSyncWarning {
			t.Fatalf("warnings = %v, want %q", state.Warnings, quotaAccountsDirSyncWarning)
		}
		if len(readManagerBindings(t, h.path)) != 1 {
			t.Fatal("committed binding not readable")
		}
	})

	t.Run("duplicate confirm is idempotent", func(t *testing.T) {
		h := newManagerHarness(t, newManagerClock(managerTestBaseTime), newFakeManagerUpstream(), nil)
		id := managerIdentity("opendesign", 0xab, "cfg")
		state, err := h.manager.Start(context.Background(), id)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		attemptID := requireAttemptID(t, state)
		h.clock.Advance(3 * time.Second)
		if _, err := h.manager.Poll(context.Background(), id, attemptID); err != nil {
			t.Fatalf("Poll: %v", err)
		}

		var writes atomic.Int32
		originalWrite := managerWriteBindings
		stubManagerWrite(t, func(ctx context.Context, path string, bindings []Binding) (CommitResult, error) {
			writes.Add(1)
			return originalWrite(ctx, path, bindings)
		})
		first, err := h.manager.Confirm(context.Background(), id, attemptID)
		if err != nil {
			t.Fatalf("Confirm first: %v", err)
		}
		second, err := h.manager.Confirm(context.Background(), id, attemptID)
		if err != nil {
			t.Fatalf("Confirm duplicate: %v", err)
		}
		if first.BindingRevision == "" || second.BindingRevision != first.BindingRevision {
			t.Fatalf("duplicate confirm revisions = %q / %q", first.BindingRevision, second.BindingRevision)
		}
		if got := writes.Load(); got != 1 {
			t.Fatalf("replacement writes = %d, want 1", got)
		}
		if bindings := readManagerBindings(t, h.path); len(bindings) != 1 || bindings[0].Revision != first.BindingRevision {
			t.Fatalf("persisted bindings = %+v", bindings)
		}
	})
}

// TestManagerLocalTeardownWithoutUsableIdentity proves that cancel and remove
// use only the provider plus the exact attempt/binding selector. A rotated or
// missing inference reference and an unrelated configuration revision must not
// strand a local record, while a stale selector must never delete a newer
// attempt or a newer binding.
func TestManagerLocalTeardownWithoutUsableIdentity(t *testing.T) {
	t.Run("cancel accepts a rotated reference and unrelated revision", func(t *testing.T) {
		clock := newManagerClock(managerTestBaseTime)
		upstream := newFakeManagerUpstream()
		upstream.tokenGate = make(chan struct{})
		upstream.tokenStarted = make(chan struct{})
		initial := []Binding{quotaTestBinding("opendesign", 0xab)}
		h := newManagerHarness(t, clock, upstream, initial)
		startIdentity := managerIdentity("opendesign", 0xab, "cfg-original")
		state, err := h.manager.Start(context.Background(), startIdentity)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		attemptID := requireAttemptID(t, state)
		clock.Advance(3 * time.Second)

		pollDone := make(chan error, 1)
		go func() {
			_, err := h.manager.Poll(context.Background(), startIdentity, attemptID)
			pollDone <- err
		}()
		<-upstream.tokenStarted

		// Same provider, rotated content and a published revision: the exact
		// attempt ID is still the only selector that matters.
		rotated := managerIdentity("opendesign", 0xcd, "cfg-published")
		canceled, err := h.manager.Cancel(context.Background(), rotated, attemptID)
		if err != nil {
			t.Fatalf("Cancel with a rotated reference: %v", err)
		}
		if canceled.Provider != "opendesign" {
			t.Fatalf("cancel state = %+v", canceled)
		}
		close(upstream.tokenGate)
		if err := <-pollDone; err != nil {
			t.Fatalf("late poll after cancel: %v", err)
		}
		// The old binding survives and the late approval was not stored.
		binding, err := h.manager.Binding(context.Background(), managerIdentity("opendesign", 0xab, "cfg-any"))
		if err != nil || binding.Revision != quotaTestRevision {
			t.Fatalf("binding after cancel = %+v, %v", binding, err)
		}
		requireNoAttempt(t, h.manager, startIdentity, attemptID)
	})

	t.Run("cancel never deletes a newer attempt", func(t *testing.T) {
		h := newManagerHarness(t, newManagerClock(managerTestBaseTime), newFakeManagerUpstream(), nil)
		id := managerIdentity("opendesign", 0xab, "cfg")
		first, err := h.manager.Start(context.Background(), id)
		if err != nil {
			t.Fatalf("Start first: %v", err)
		}
		firstID := requireAttemptID(t, first)
		second, err := h.manager.Start(context.Background(), id)
		if err != nil {
			t.Fatalf("Start second: %v", err)
		}
		secondID := requireAttemptID(t, second)
		if firstID == secondID {
			t.Fatal("replacement reused the old attempt id")
		}
		if _, err := h.manager.Cancel(context.Background(), id, firstID); err == nil {
			t.Fatal("stale attempt id canceled something")
		} else {
			requireErrorCode(t, err, CodeAuthorizationExpired)
		}
		state, err := h.manager.Status(context.Background(), id)
		if err != nil || state.Attempt == nil || state.Attempt.ID != secondID || state.Status != AuthStatusPending {
			t.Fatalf("newer attempt changed: %+v, %v", state, err)
		}
	})

	t.Run("remove accepts a rotated reference and unrelated revision", func(t *testing.T) {
		h := newManagerHarness(t, newManagerClock(managerTestBaseTime), newFakeManagerUpstream(), []Binding{quotaTestBinding("opendesign", 0xab)})
		rotated := managerIdentity("opendesign", 0xcd, "cfg-published")
		state, err := h.manager.Remove(context.Background(), rotated, quotaTestRevision)
		if err != nil {
			t.Fatalf("Remove with a rotated reference: %v", err)
		}
		if state.Provider != "opendesign" || state.ConfigRevision != rotated.ConfigRevision {
			t.Fatalf("remove state = %+v", state)
		}
		if bindings := readManagerBindings(t, h.path); len(bindings) != 0 {
			t.Fatalf("persisted bindings after remove = %+v", bindings)
		}
	})

	t.Run("remove accepts an empty inference digest", func(t *testing.T) {
		h := newManagerHarness(t, newManagerClock(managerTestBaseTime), newFakeManagerUpstream(), []Binding{quotaTestBinding("opendesign", 0xab)})
		id := Identity{Provider: "opendesign", BaseURL: quotaTestBase, ConfigRevision: "cfg-published"}
		if _, err := h.manager.Remove(context.Background(), id, quotaTestRevision); err != nil {
			t.Fatalf("Remove without a resolved credential: %v", err)
		}
	})

	t.Run("remove never deletes a newer binding", func(t *testing.T) {
		clock := newManagerClock(managerTestBaseTime)
		upstream := newFakeManagerUpstream()
		h := newManagerHarness(t, clock, upstream, []Binding{quotaTestBinding("opendesign", 0xab)})
		id := managerIdentity("opendesign", 0xab, "cfg")
		state, err := h.manager.Start(context.Background(), id)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		attemptID := requireAttemptID(t, state)
		clock.Advance(3 * time.Second)
		if _, err := h.manager.Poll(context.Background(), id, attemptID); err != nil {
			t.Fatalf("Poll: %v", err)
		}
		state, err = h.manager.Confirm(context.Background(), id, attemptID)
		if err != nil {
			t.Fatalf("Confirm: %v", err)
		}
		newer := state.BindingRevision
		if newer == quotaTestRevision {
			t.Fatal("confirm did not change the binding revision")
		}
		// A rotated reference plus the older revision must refuse the removal.
		if _, err := h.manager.Remove(context.Background(), managerIdentity("opendesign", 0xcd, "cfg-published"), quotaTestRevision); err == nil {
			t.Fatal("stale binding revision removed the newer binding")
		} else {
			requireErrorCode(t, err, CodeConfigChanged)
		}
		binding, err := h.manager.Binding(context.Background(), managerIdentity("opendesign", 0xab, "cfg"))
		if err != nil || binding.Revision != newer {
			t.Fatalf("newer binding = %+v, %v", binding, err)
		}
	})
}

// requireNoAttempt asserts the manager holds no attempt with this ID.
func requireNoAttempt(t *testing.T, manager *Manager, id Identity, attemptID string) {
	t.Helper()
	manager.mu.Lock()
	attempt := manager.attempts[id.Provider]
	manager.mu.Unlock()
	if attempt != nil && attempt.id == attemptID {
		t.Fatalf("attempt %s survived local teardown", attemptID)
	}
}

func TestManagerRemove(t *testing.T) {
	clock := newManagerClock(managerTestBaseTime)
	upstream := newFakeManagerUpstream()
	initial := []Binding{quotaTestBinding("opendesign", 0xab)}
	h := newManagerHarness(t, clock, upstream, initial)
	id := managerIdentity("opendesign", 0xab, "cfg")

	state, err := h.manager.Start(context.Background(), id)
	if err != nil {
		t.Fatalf("Start reauth: %v", err)
	}
	attemptID := requireAttemptID(t, state)
	clock.Advance(3 * time.Second)
	state, err = h.manager.Poll(context.Background(), id, attemptID)
	if err != nil {
		t.Fatalf("Poll reauth: %v", err)
	}
	requireAuthStatus(t, state, AuthStatusAwaitingBinding)
	state, err = h.manager.Confirm(context.Background(), id, attemptID)
	if err != nil {
		t.Fatalf("Confirm new binding: %v", err)
	}
	newRevision := state.BindingRevision
	if newRevision == "" || newRevision == quotaTestRevision {
		t.Fatalf("new binding revision = %q", newRevision)
	}
	afterConfirm := len(h.invalidations())
	if afterConfirm != 1 || h.invalidations()[0] != id.Provider {
		t.Fatalf("confirm invalidations = %v", h.invalidations())
	}

	if _, err := h.manager.Remove(context.Background(), id, quotaTestRevision); err == nil {
		t.Fatal("old binding revision removed the newer binding")
	} else {
		requireErrorCode(t, err, CodeConfigChanged)
	}
	binding, err := h.manager.Binding(context.Background(), id)
	if err != nil {
		t.Fatalf("Binding after stale remove: %v", err)
	}
	if binding.Revision != newRevision {
		t.Fatalf("new binding revision changed to %q", binding.Revision)
	}
	if got := len(h.invalidations()); got != afterConfirm {
		t.Fatalf("stale remove invalidated cache %d times, want %d", got, afterConfirm)
	}

	pending, err := h.manager.Start(context.Background(), id)
	if err != nil {
		t.Fatalf("Start pending before remove: %v", err)
	}
	pendingID := requireAttemptID(t, pending)
	state, err = h.manager.Remove(context.Background(), id, newRevision)
	if err != nil {
		t.Fatalf("Remove current binding: %v", err)
	}
	if state.Status != AuthStatusNone || state.BindingRevision != "" {
		t.Fatalf("remove state = %+v", state)
	}
	// The public projection declares warnings as an array, so a successful
	// removal without warnings must not carry a nil slice.
	if state.Warnings == nil || len(state.Warnings) != 0 {
		t.Fatalf("remove warnings = %#v, want empty non-nil", state.Warnings)
	}
	raw, marshalErr := json.Marshal(state)
	if marshalErr != nil || !strings.Contains(string(raw), `"warnings":[]`) {
		t.Fatalf("remove projection = %s err=%v", raw, marshalErr)
	}
	if got := h.invalidations(); len(got) != afterConfirm+1 || got[len(got)-1] != id.Provider {
		t.Fatalf("invalidations = %v", got)
	}
	if _, err := h.manager.Binding(context.Background(), id); err == nil {
		t.Fatal("Binding still present after remove")
	} else {
		requireErrorCode(t, err, CodeNotFound)
	}
	if bindings := readManagerBindings(t, h.path); len(bindings) != 0 {
		t.Fatalf("persisted bindings after remove = %+v", bindings)
	}
	if _, err := h.manager.Poll(context.Background(), id, pendingID); err == nil {
		t.Fatal("pending attempt survived remove")
	} else {
		requireErrorCode(t, err, CodeAuthorizationExpired)
	}
	if _, err := h.manager.Confirm(context.Background(), id, pendingID); err == nil {
		t.Fatal("removed pending attempt confirmed")
	} else {
		requireErrorCode(t, err, CodeAuthorizationExpired)
	}
}

func TestManagerInvalidateBindings(t *testing.T) {
	clock := newManagerClock(managerTestBaseTime)
	upstream := newFakeManagerUpstream()
	first := quotaTestBinding("provider-a", 0x11)
	second := quotaTestBinding("provider-b", 0x22)
	second.Revision = "fedcba9876543210fedcba9876543210"
	h := newManagerHarness(t, clock, upstream, []Binding{first, second})
	idA := managerIdentity("provider-a", 0x11, "cfg")
	idB := managerIdentity("provider-b", 0x22, "cfg")

	pending, err := h.manager.Start(context.Background(), idA)
	if err != nil {
		t.Fatalf("Start provider-a: %v", err)
	}
	pendingID := requireAttemptID(t, pending)

	result, err := h.manager.InvalidateBindings(context.Background(), []string{"provider-a", "missing-provider"})
	if err != nil {
		t.Fatalf("InvalidateBindings: %v", err)
	}
	if !result.Committed {
		t.Fatal("InvalidateBindings did not report a committed removal")
	}
	if _, err := h.manager.Binding(context.Background(), idA); err == nil {
		t.Fatal("invalidated binding survived")
	} else {
		requireErrorCode(t, err, CodeNotFound)
	}
	if binding, err := h.manager.Binding(context.Background(), idB); err != nil || binding.Revision != second.Revision {
		t.Fatalf("unrelated binding changed: %+v, %v", binding, err)
	}
	if bindings := readManagerBindings(t, h.path); len(bindings) != 1 || bindings[0].Identity.Provider != "provider-b" {
		t.Fatalf("persisted bindings = %+v", bindings)
	}
	if _, err := h.manager.Poll(context.Background(), idA, pendingID); err == nil {
		t.Fatal("pending attempt survived invalidation")
	} else {
		requireErrorCode(t, err, CodeAuthorizationExpired)
	}
	got := h.invalidations()
	if len(got) != 2 || got[0] != "provider-a" || got[1] != "missing-provider" {
		t.Fatalf("invalidations = %v", got)
	}

	result, err = h.manager.InvalidateBindings(context.Background(), []string{"provider-a"})
	if err != nil || !result.Committed {
		t.Fatalf("no-op InvalidateBindings = %+v, %v", result, err)
	}
	if got := h.invalidations(); len(got) != 3 || got[2] != "provider-a" {
		t.Fatalf("no-op invalidations = %v", got)
	}
}

func TestManagerRestart(t *testing.T) {
	t.Run("committed binding survives", func(t *testing.T) {
		clock := newManagerClock(managerTestBaseTime)
		upstream := newFakeManagerUpstream()
		h := newManagerHarness(t, clock, upstream, nil)
		id := managerIdentity("opendesign", 0xab, "cfg")
		state, err := h.manager.Start(context.Background(), id)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		attemptID := requireAttemptID(t, state)
		clock.Advance(3 * time.Second)
		if _, err := h.manager.Poll(context.Background(), id, attemptID); err != nil {
			t.Fatalf("Poll: %v", err)
		}
		state, err = h.manager.Confirm(context.Background(), id, attemptID)
		if err != nil {
			t.Fatalf("Confirm: %v", err)
		}
		revision := state.BindingRevision
		h.manager.Close()

		restarted := newManagerHarnessAt(t, clock, upstream, h.dir, nil)
		binding, err := restarted.manager.Binding(context.Background(), id)
		if err != nil {
			t.Fatalf("Binding after restart: %v", err)
		}
		if binding.Revision != revision || binding.ControlKey != managerControlKey {
			t.Fatalf("restarted binding = %+v", binding)
		}
	})

	t.Run("pending grant does not survive", func(t *testing.T) {
		clock := newManagerClock(managerTestBaseTime)
		upstream := newFakeManagerUpstream()
		h := newManagerHarness(t, clock, upstream, nil)
		id := managerIdentity("opendesign", 0xab, "cfg")
		state, err := h.manager.Start(context.Background(), id)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		attemptID := requireAttemptID(t, state)
		h.manager.Close()

		restarted := newManagerHarnessAt(t, clock, upstream, h.dir, nil)
		state, err = restarted.manager.Status(context.Background(), id)
		if err != nil {
			t.Fatalf("Status after restart: %v", err)
		}
		requireAuthStatus(t, state, AuthStatusNone)
		if _, err := restarted.manager.Poll(context.Background(), id, attemptID); err == nil {
			t.Fatal("pending attempt survived restart")
		} else {
			requireErrorCode(t, err, CodeAuthorizationExpired)
		}
		requireNoBindingFile(t, restarted.path)
	})

	t.Run("revoked local binding is not restored from pending memory", func(t *testing.T) {
		clock := newManagerClock(managerTestBaseTime)
		upstream := newFakeManagerUpstream()
		h := newManagerHarness(t, clock, upstream, nil)
		id := managerIdentity("opendesign", 0xab, "cfg")
		state, err := h.manager.Start(context.Background(), id)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		attemptID := requireAttemptID(t, state)
		clock.Advance(3 * time.Second)
		if _, err := h.manager.Poll(context.Background(), id, attemptID); err != nil {
			t.Fatalf("Poll: %v", err)
		}
		state, err = h.manager.Confirm(context.Background(), id, attemptID)
		if err != nil {
			t.Fatalf("Confirm: %v", err)
		}
		revision := state.BindingRevision

		pending, err := h.manager.Start(context.Background(), id)
		if err != nil {
			t.Fatalf("Start pending: %v", err)
		}
		pendingID := requireAttemptID(t, pending)
		if _, err := h.manager.Remove(context.Background(), id, revision); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		h.manager.Close()

		restarted := newManagerHarnessAt(t, clock, upstream, h.dir, nil)
		if _, err := restarted.manager.Binding(context.Background(), id); err == nil {
			t.Fatal("revoked binding restored after restart")
		} else {
			requireErrorCode(t, err, CodeNotFound)
		}
		if _, err := restarted.manager.Confirm(context.Background(), id, pendingID); err == nil {
			t.Fatal("pending memory restored after restart")
		} else {
			requireErrorCode(t, err, CodeAuthorizationExpired)
		}
		if bindings := readManagerBindings(t, restarted.path); len(bindings) != 0 {
			t.Fatalf("persisted bindings after restart = %+v", bindings)
		}
	})
}
