package integration

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/jsonstrict"
	"sluice/internal/platform"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
)

// Real isolated Core acceptance for the v2 upstream failure policy. Every test
// owns its temporary config/state tree, synthetic credentials and the existing
// loopback fake upstream. No user Core, real provider, paid request or GUI is
// touched. The capability set is written out literally here as an independent
// oracle rather than derived from the production producer.
const (
	fpRawSentinel     = "FP5_RAW_402_SENTINEL"
	fpSecondSentinel  = "FP5_RAW_500_SENTINEL"
	fpPromptSentinel  = "FP5_PRIVATE_PROMPT"
	fpSessionSentinel = "FP5_PRIVATE_SESSION"
	fpPendingSentinel = "FP5_PENDING_PRIVATE"
)

func fpV2Statuses() []int {
	return []int{
		400, 401, 402, 403, 404, 408, 422, 429,
		500, 501, 502, 503, 504, 505, 506, 507, 508, 509, 510, 511, 512,
		513, 514, 515, 516, 517, 518, 519, 520, 521, 522, 523, 524, 525,
		526, 527, 528, 529, 530, 531, 532, 533, 534, 535, 536, 537, 538,
		539, 540, 541, 542, 543, 544, 545, 546, 547, 548, 549, 550, 551,
		552, 553, 554, 555, 556, 557, 558, 559, 560, 561, 562, 563, 564,
		565, 566, 567, 568, 569, 570, 571, 572, 573, 574, 575, 576, 577,
		578, 579, 580, 581, 582, 583, 584, 585, 586, 587, 588, 589, 590,
		591, 592, 593, 594, 595, 596, 597, 598, 599,
	}
}

func fpBody(role, content string) string {
	return `{"model":"deepseek","messages":[{"role":"` + role + `","content":"` + content + `"}]}`
}

// fpPost performs one client request without consulting the fixture's cached
// production expectations. A longer timeout is used for controlled-delay tests.
func fpPost(base, session, body string, timeout time.Duration) (int, []byte, error) {
	req, err := http.NewRequest("POST", base+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+t16DataToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-ID", session)
	tr := &http.Transport{Proxy: nil}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, err
}

func fpPostOK(t testing.TB, base, session, body string) (int, []byte) {
	t.Helper()
	status, raw, err := fpPost(base, session, body, waitBudget(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return status, raw
}

func fpSetResponse(t testing.TB, f *configuredCoreFixture, key string, r reply) {
	t.Helper()
	f.spy.mu.Lock()
	defer f.spy.mu.Unlock()
	f.spy.responses["Bearer "+key] = r
}

func fpSetFailover(t *testing.T, f *configuredCoreFixture, enabled bool, providers ...string) {
	t.Helper()
	doc, err := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	doc.Links[0].Failover = nil
	doc.Links[0].Providers = nil
	doc.Links[0].Route = nil
	for _, provider := range providers {
		doc.Links[0].Route = append(doc.Links[0].Route, routepolicy.Card{Provider: provider})
	}
	if enabled {
		doc.Links[0].Attempts = 2
	} else {
		doc.Links[0].Route = doc.Links[0].Route[:1]
		doc.Links[0].Attempts = 1
	}
	failoverPut(t, f, doc)
	if saved, err := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json")); err != nil || saved.Version != credentials.RouterVersionCurrent || len(saved.Links[0].Route) == 0 || saved.Links[0].Failover != nil {
		t.Fatalf("failover upgrade changed the private schema: version=%d err=%v", saved.Version, err)
	}
}

func fpCapabilities(t *testing.T, f *configuredCoreFixture) (control.FailoverCapabilities, []byte) {
	t.Helper()
	status, raw, err := c2HTTP(f, "GET", control.FailoverCapabilitiesPath, nil)
	var caps control.FailoverCapabilities
	if err != nil || status != 200 || json.Unmarshal(raw, &caps) != nil {
		t.Fatalf("capabilities GET status=%d err=%v raw=%q", status, err, raw)
	}
	return caps, raw
}

func fpHealth(t *testing.T, f *configuredCoreFixture, provider string) (control.ProviderHealth, []byte) {
	t.Helper()
	status, raw, err := c2HTTP(f, "GET", "/api/v3/providers/"+provider+"/health", nil)
	var report control.ProviderHealth
	if err != nil || status != 200 || json.Unmarshal(raw, &report) != nil {
		t.Fatalf("provider %s health status=%d err=%v raw=%q", provider, status, err, raw)
	}
	return report, raw
}

func fpDetail(t *testing.T, f *configuredCoreFixture, id string) (control.HistoryDetail, []byte) {
	t.Helper()
	status, raw, err := c2HTTP(f, "GET", "/api/v3/history/requests/"+id, nil)
	var detail control.HistoryDetail
	if err != nil || status != 200 || json.Unmarshal(raw, &detail) != nil {
		t.Fatalf("history %s status=%d err=%v raw=%q", id, status, err, raw)
	}
	return detail, raw
}

func fpLatest(t *testing.T, f *configuredCoreFixture) (control.RoutingRequest, control.Snapshot) {
	t.Helper()
	s := configuredTerminalSnapshot(t, f)
	return s.RecentRequests[0], s
}

func fpAssertAbsent(t *testing.T, where string, raw []byte) {
	t.Helper()
	for _, sentinel := range []string{fpRawSentinel, fpSecondSentinel, fpPromptSentinel, fpSessionSentinel, "synthetic-chat-key", "synthetic-code-key"} {
		if bytes.Contains(raw, []byte(sentinel)) {
			t.Fatalf("%s leaked private sentinel %q", where, sentinel)
		}
	}
}

// historyDetailUpstreamSentinels are the non-secret fake-upstream texts that a
// named failed attempt's upstream_error.message may carry. They stay forbidden
// everywhere else in the served detail.
func historyDetailUpstreamSentinels() []string {
	return []string{fpRawSentinel, fpSecondSentinel, t34RawSentinel}
}

// historyDetailPrivateSentinels are credential and request/session echoes. They
// stay forbidden everywhere, including inside an allowed upstream_error.
func historyDetailPrivateSentinels() []string {
	return []string{fpPromptSentinel, fpSessionSentinel, t34Prompt, t34Session, "synthetic-chat-key", "synthetic-code-key"}
}

func historyDetailSentinels() []string {
	return append(historyDetailUpstreamSentinels(), historyDetailPrivateSentinels()...)
}

// assertHistoryDetailPrivacy is the path-scoped form of fpAssertAbsent for a served
// history detail. allowed maps the zero-based attempt index to the one exact
// upstream_error.message that attempt may expose; every other sentinel
// occurrence stays a leak. It scans the served bytes, not a decoded DTO, so an
// unknown JSON field cannot hide behind struct re-serialization.
func assertHistoryDetailPrivacy(t *testing.T, where string, raw []byte, allowed map[int]string) {
	t.Helper()
	if err := historyDetailPrivacyViolation(raw, allowed); err != nil {
		t.Fatalf("%s: %v", where, err)
	}
}

// historyDetailSegment is one decoded step in the served detail: either an
// object key or an array index. Keeping the kind explicit means an unknown key
// that merely spells a location, such as "attempts[0].upstream_error.message" or
// its \u-escaped form, stays an unknown key instead of borrowing that location's
// authorization.
type historyDetailSegment struct {
	key     string
	index   int
	isIndex bool
}

type historyDetailPath []historyDetailSegment

func (p historyDetailPath) withKey(key string) historyDetailPath {
	next := make(historyDetailPath, len(p)+1)
	copy(next, p)
	next[len(p)] = historyDetailSegment{key: key}
	return next
}

func (p historyDetailPath) withIndex(index int) historyDetailPath {
	next := make(historyDetailPath, len(p)+1)
	copy(next, p)
	next[len(p)] = historyDetailSegment{index: index, isIndex: true}
	return next
}

// String renders the path for diagnostics only; authorization compares segments.
// A key that is not a bare identifier is quoted so an unknown key spelling a
// location cannot be misread as that location's own node.
func (p historyDetailPath) String() string {
	var b strings.Builder
	for _, segment := range p {
		if segment.isIndex {
			fmt.Fprintf(&b, "[%d]", segment.index)
			continue
		}
		if !historyDetailKeyIsBare(segment.key) {
			fmt.Fprintf(&b, "%q", segment.key)
			continue
		}
		if b.Len() != 0 {
			b.WriteByte('.')
		}
		b.WriteString(segment.key)
	}
	return b.String()
}

func historyDetailKeyIsBare(key string) bool {
	if key == "" {
		return false
	}
	for _, r := range key {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
		default:
			return false
		}
	}
	return true
}

func historyDetailPrivacyViolation(raw []byte, allowed map[int]string) error {
	if err := jsonstrict.CheckNoDuplicateKeys(raw); err != nil {
		return fmt.Errorf("detail is not strict JSON: %w", err)
	}
	if !jsonstrict.ValidUnicode(raw) {
		return fmt.Errorf("detail is not valid Unicode")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var tree any
	if err := decoder.Decode(&tree); err != nil {
		return fmt.Errorf("detail JSON: %w", err)
	}
	root, ok := tree.(map[string]any)
	if !ok {
		return fmt.Errorf("detail is not a JSON object")
	}
	attempts, ok := root["attempts"].([]any)
	if !ok {
		return fmt.Errorf("detail has no attempts array")
	}
	type allowedLeaf struct {
		path    historyDetailPath
		message string
		seen    bool
	}
	leaves := make([]allowedLeaf, 0, len(allowed))
	for index, message := range allowed {
		if index < 0 || index >= len(attempts) {
			return fmt.Errorf("allowed upstream detail names missing attempt %d", index)
		}
		row, ok := attempts[index].(map[string]any)
		if !ok {
			return fmt.Errorf("attempt %d is not a JSON object", index)
		}
		if number, ok := row["number"].(json.Number); !ok || number.String() != fmt.Sprintf("%d", index+1) {
			return fmt.Errorf("attempt %d number=%v want %d", index, row["number"], index+1)
		}
		if status, _ := row["status"].(string); status != "failed" {
			return fmt.Errorf("attempt %d status=%q cannot carry the allowed upstream detail", index, status)
		}
		for _, sentinel := range historyDetailPrivateSentinels() {
			if strings.Contains(message, sentinel) {
				return fmt.Errorf("allowed upstream detail for attempt %d contains private sentinel %q", index, sentinel)
			}
		}
		upstream, ok := row["upstream_error"].(map[string]any)
		if !ok || len(upstream) != 2 {
			return fmt.Errorf("attempt %d upstream_error is not exactly message/truncated", index)
		}
		if value, ok := upstream["message"].(string); !ok || value != message {
			return fmt.Errorf("attempt %d upstream_error.message=%v want %q", index, upstream["message"], message)
		}
		if truncated, ok := upstream["truncated"].(bool); !ok || truncated {
			return fmt.Errorf("attempt %d upstream_error.truncated=%v want false", index, upstream["truncated"])
		}
		leaves = append(leaves, allowedLeaf{
			path: historyDetailPath{
				{key: "attempts"},
				{index: index, isIndex: true},
				{key: "upstream_error"},
				{key: "message"},
			},
			message: message,
		})
	}
	for index, item := range attempts {
		if _, ok := allowed[index]; ok {
			continue
		}
		row, ok := item.(map[string]any)
		if !ok {
			return fmt.Errorf("attempt %d is not a JSON object", index)
		}
		if _, exists := row["upstream_error"]; exists {
			return fmt.Errorf("attempt %d carries an unexpected upstream_error", index)
		}
	}
	findLeaf := func(path historyDetailPath) *allowedLeaf {
		for i := range leaves {
			if slices.Equal(leaves[i].path, path) {
				return &leaves[i]
			}
		}
		return nil
	}
	var walk func(historyDetailPath, any) error
	walk = func(path historyDetailPath, value any) error {
		switch value := value.(type) {
		case map[string]any:
			for key, child := range value {
				next := path.withKey(key)
				for _, sentinel := range historyDetailSentinels() {
					if strings.Contains(key, sentinel) {
						return fmt.Errorf("private sentinel %q in object key at %s", sentinel, next)
					}
				}
				if err := walk(next, child); err != nil {
					return err
				}
			}
		case []any:
			for index, child := range value {
				if err := walk(path.withIndex(index), child); err != nil {
					return err
				}
			}
		case string:
			for _, sentinel := range historyDetailPrivateSentinels() {
				if strings.Contains(value, sentinel) {
					return fmt.Errorf("private sentinel %q at %s", sentinel, path)
				}
			}
			if leaf := findLeaf(path); leaf != nil {
				if value != leaf.message {
					return fmt.Errorf("upstream detail at %s=%q want %q", path, value, leaf.message)
				}
				leaf.seen = true
				return nil
			}
			for _, sentinel := range historyDetailUpstreamSentinels() {
				if strings.Contains(value, sentinel) {
					return fmt.Errorf("private sentinel %q at %s", sentinel, path)
				}
			}
		}
		return nil
	}
	if err := walk(nil, tree); err != nil {
		return err
	}
	for _, leaf := range leaves {
		if !leaf.seen {
			return fmt.Errorf("expected upstream detail at %s is missing", leaf.path)
		}
	}
	return nil
}

// assertHistoryDetailLeakRejected is the negative control for the path scope: the
// same served bytes with the sentinel copied into an unknown field, a
// non-allowed attempt field, or a poisoned allowed message must fail.
func assertHistoryDetailLeakRejected(t *testing.T, raw []byte, allowed map[int]string, sentinel string) {
	t.Helper()
	mutate := func(name string, want map[int]string, apply func(map[string]any) error) {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		var tree map[string]any
		if err := decoder.Decode(&tree); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := apply(tree); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		leaked, err := json.Marshal(tree)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := historyDetailPrivacyViolation(leaked, want); err == nil {
			t.Fatalf("history detail assertion accepted the sentinel in %s", name)
		}
	}
	mutate("an unknown field", allowed, func(tree map[string]any) error {
		tree["future_unknown_field"] = sentinel
		return nil
	})
	mutate("a non-allowed attempt field", allowed, func(tree map[string]any) error {
		attempts, ok := tree["attempts"].([]any)
		if !ok || len(attempts) == 0 {
			return fmt.Errorf("detail has no attempts")
		}
		row, ok := attempts[0].(map[string]any)
		if !ok {
			return fmt.Errorf("attempt 0 is not an object")
		}
		row["error_code"] = sentinel
		return nil
	})
	poisoned := sentinel + " " + fpPromptSentinel
	mutate("a poisoned allowed message", map[int]string{0: poisoned}, func(tree map[string]any) error {
		attempts, ok := tree["attempts"].([]any)
		if !ok || len(attempts) == 0 {
			return fmt.Errorf("detail has no attempts")
		}
		row, ok := attempts[0].(map[string]any)
		if !ok {
			return fmt.Errorf("attempt 0 is not an object")
		}
		upstream, ok := row["upstream_error"].(map[string]any)
		if !ok {
			return fmt.Errorf("attempt 0 has no upstream_error")
		}
		upstream["message"] = poisoned
		return nil
	})
	// An unknown key that merely spells the authorized location ("attempts[0]."
	// "upstream_error.message", with or without \u-escaped brackets) is not that
	// location. The escaped spelling is spliced into the raw bytes because a
	// decode/re-encode round trip would normalize it to the same key string.
	for _, spoof := range []struct {
		name   string
		member string
	}{
		{"a top-level key spelling the allowed path", `"attempts[0].upstream_error.message":"` + sentinel + `"`},
		{"a top-level key spelling the allowed path with \\u escapes", `"attempts\u005B0\u005D.upstream_error.message":"` + sentinel + `"`},
	} {
		leaked := injectDetailMember(t, raw, spoof.member)
		if err := historyDetailPrivacyViolation(leaked, allowed); err == nil {
			t.Errorf("history detail assertion accepted the sentinel in %s", spoof.name)
		}
	}
	mutate("an attempt key spelling the allowed path", allowed, func(tree map[string]any) error {
		attempts, ok := tree["attempts"].([]any)
		if !ok || len(attempts) == 0 {
			return fmt.Errorf("detail has no attempts")
		}
		row, ok := attempts[0].(map[string]any)
		if !ok {
			return fmt.Errorf("attempt 0 is not an object")
		}
		row["upstream_error.message"] = sentinel
		return nil
	})
}

// injectDetailMember adds one raw member to the served detail's top-level object
// while keeping the rest of the bytes untouched, so the signed-off payload keeps
// any key spelling the wire may carry.
func injectDetailMember(t *testing.T, raw []byte, member string) []byte {
	t.Helper()
	trimmed := bytes.TrimLeft(raw, " \t\r\n")
	if len(trimmed) == 0 || trimmed[0] != '{' {
		t.Fatalf("detail is not a JSON object")
	}
	open := len(raw) - len(trimmed) + 1
	injected := make([]byte, 0, len(raw)+len(member)+1)
	injected = append(injected, raw[:open]...)
	injected = append(injected, member...)
	injected = append(injected, ',')
	injected = append(injected, raw[open:]...)
	return injected
}

func fpAssertLogs(t *testing.T, f *configuredCoreFixture) {
	t.Helper()
	fpAssertAbsent(t, "Core log", []byte(f.stdout.String()+f.stderr.String()))
	assertSafeCoreLogs(t, f.stderr.String())
}

// fpAssertDatabase is only meaningful after the Core stopped; WAL bytes are
// scanned too so a sentinel cannot hide in an uncheckpointed page.
func fpAssertDatabase(t *testing.T, f *configuredCoreFixture) {
	t.Helper()
	for _, name := range []string{platform.DatabaseName, platform.DatabaseName + "-wal"} {
		raw, err := os.ReadFile(filepath.Join(f.StateDir, name))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		fpAssertAbsent(t, name, raw)
	}
}

func TestFailurePolicyCapabilitiesAnd402EndToEnd(t *testing.T) {
	t.Run("capabilities_and_402_flow", func(t *testing.T) {
		f := newConfiguredCoreFixture(t, hotConfigTemplate)
		base, stop := startConfiguredCore(t, f)
		defer stop()

		// The capability response is the real handler's, read before any policy
		// is enabled on the same Core whose 402 behaviour is exercised below.
		caps, raw := fpCapabilities(t, f)
		want := fpV2Statuses()
		if caps.Version != 6 || caps.MaxAttempts != 4 || caps.DefaultAttempts != 2 ||
			caps.UnlimitedAttempts != routepolicy.UnlimitedAttempts || !slices.Equal(caps.RetryableStatuses, want) {
			t.Fatalf("capabilities version/max/default/unlimited/statuses=%d/%d/%d/%d/%d want=6/4/2/-1/%d", caps.Version, caps.MaxAttempts, caps.DefaultAttempts, caps.UnlimitedAttempts, len(caps.RetryableStatuses), len(want))
		}
		if caps.Limits == nil || !slices.Equal(caps.Limits.Units, []string{"requests", "tokens"}) ||
			!slices.Equal(caps.Limits.Windows, []string{"second", "minute"}) ||
			caps.Limits.MaxRates != 4 || caps.Limits.MaxConcurrency != 1024 || caps.Limits.MaxGlobalConcurrency != 128 {
			t.Fatalf("capability limits = %+v", caps.Limits)
		}
		if caps.Allocation == nil || !slices.Equal(caps.Allocation.Modes, []string{"sequential", "balanced"}) ||
			caps.Allocation.Scope != "actual_path" || caps.Allocation.Retry429 != "shared_attempts" {
			t.Fatalf("capability allocation = %+v", caps.Allocation)
		}
		for i := 1; i < len(caps.RetryableStatuses); i++ {
			if caps.RetryableStatuses[i] <= caps.RetryableStatuses[i-1] {
				t.Fatalf("capability statuses are not strictly ascending at %d", i)
			}
		}
		if len(raw) > 4<<10 {
			t.Fatalf("capability response %d bytes exceeds 4KiB", len(raw))
		}
		var object map[string]json.RawMessage
		if json.Unmarshal(raw, &object) != nil || len(object) != 7 || object["version"] == nil || object["max_attempts"] == nil || object["default_attempts"] == nil || object["unlimited_attempts"] == nil || object["retryable_statuses"] == nil || object["limits"] == nil || object["allocation"] == nil {
			t.Fatalf("capability fields changed: %s", raw)
		}
		fpAssertAbsent(t, "capability DTO", raw)

		fpSetFailover(t, f, true, "a", "b")
		fpSetResponse(t, f, "synthetic-chat-key", reply{status: 402, body: `{"error":"` + fpRawSentinel + `"}`})

		status, body := fpPostOK(t, base, fpSessionSentinel, fpBody("user", fpPromptSentinel))
		if status != 200 || string(body) != configuredWire(t, "final-response.json") {
			t.Fatalf("first 402 did not fall back to the backup: status=%d body=%q", status, body)
		}
		latest, snapshot := fpLatest(t, f)
		if latest.AttemptCount != 2 || latest.Provider != "a" || latest.EffectiveProvider == nil || *latest.EffectiveProvider != "b" || latest.FailoverState != "used" {
			t.Fatalf("selected/admitted/effective/attempts=%+v", latest)
		}
		if len(snapshot.Selections) == 0 || snapshot.Selections[0].Current != "a" {
			t.Fatalf("fallback changed the global selection: %+v", snapshot.Selections)
		}
		if len(snapshot.Sessions) != 1 || snapshot.Sessions[0].Provider != "b" {
			t.Fatalf("successful backup did not become the continuation binding: %+v", snapshot.Sessions)
		}
		detail, detailRaw := fpDetail(t, f, latest.RequestID)
		if len(detail.Attempts) != 2 {
			t.Fatalf("history attempts=%d", len(detail.Attempts))
		}
		first, second := detail.Attempts[0], detail.Attempts[1]
		if first.Number != 1 || first.Provider != "a" || first.Reason != "initial" || first.Status != "failed" || first.UpstreamStatus == nil || *first.UpstreamStatus != 402 || first.CommitState != "no" || first.DispatchStarted == nil || !*first.DispatchStarted {
			t.Fatalf("first attempt identity/status=%+v", first)
		}
		if second.Number != 2 || second.Provider != "b" || second.Reason != "retryable_http" || second.Status != "completed" || second.UpstreamStatus == nil || *second.UpstreamStatus != 200 || second.DispatchStarted == nil || !*second.DispatchStarted {
			t.Fatalf("second attempt identity/status=%+v", second)
		}
		if first.Model != "deepseek-v4.1-flash" || second.Model != "deepseek-v4.1-flash" {
			t.Fatalf("different public model across attempts: %q/%q", first.Model, second.Model)
		}
		if first.UpstreamModel != "deepseek-v4.1-flash" || second.UpstreamModel != "deepseek/deepseek-v4.1-flash" {
			t.Fatalf("frozen upstream models=%q/%q", first.UpstreamModel, second.UpstreamModel)
		}
		// Unknown usage is explicit: nil counters and a missing state, never zero.
		if first.UsageState == nil || *first.UsageState != "missing" || first.PromptTokens != nil || first.CachedTokens != nil || first.OutputTokens != nil {
			t.Fatalf("failed attempt fabricated usage: %+v", first)
		}
		if detail.Request.Usage.State == nil || *detail.Request.Usage.State != "missing" || detail.Request.Usage.PromptTokens != nil || detail.Request.Usage.CachedTokens != nil || detail.Request.Usage.OutputTokens != nil {
			t.Fatalf("reply usage is not explicitly unknown: %+v", detail.Request.Usage)
		}
		if detail.AttemptUsage == nil || detail.AttemptUsage.Known || detail.AttemptUsage.PromptTokens != nil || detail.AttemptUsage.CachedTokens != nil || detail.AttemptUsage.OutputTokens != nil {
			t.Fatalf("attempt usage total fabricated: %+v", detail.AttemptUsage)
		}
		if detail.Request.Provider != "a" || detail.Decision.AdmittedProvider != "a" || detail.Decision.SelectedProvider != "a" {
			t.Fatalf("admitted/selected providers changed: request=%+v decision=%+v", detail.Request, detail.Decision)
		}
		assertHistoryDetailPrivacy(t, "history DTO", detailRaw, map[int]string{0: fpRawSentinel})
		assertHistoryDetailLeakRejected(t, detailRaw, map[int]string{0: fpRawSentinel}, fpRawSentinel)

		// The first unknown 402 only records; it does not cool the candidate.
		report, healthRaw := fpHealth(t, f, "a")
		if len(report.Observations) != 1 || report.Observations[0].State != "unknown" || report.Observations[0].RetryAt != nil || report.Observations[0].Status == nil || *report.Observations[0].Status != 402 {
			t.Fatalf("first unknown 402 health=%+v", report.Observations)
		}
		fpAssertAbsent(t, "health DTO", healthRaw)

		// The first real 402 already froze a's account for the scheduled
		// horizon. A second turn must not reach a at all, so health keeps the
		// single unknown observation and the account gate supplies the skip.
		status, _ = fpPostOK(t, base, "FP5-402-SECOND", fpBody("user", fpPromptSentinel))
		if status != 200 {
			t.Fatalf("second 402 fallback status=%d", status)
		}
		report, _ = fpHealth(t, f, "a")
		if len(report.Observations) != 1 || report.Observations[0].State != "unknown" || report.Observations[0].RetryAt != nil {
			t.Fatalf("quota freeze did not replace the second real 402: %+v", report.Observations)
		}

		// The cooled first candidate is skipped without a probe; only b dispatches.
		before := len(f.spy.records())
		status, body = fpPostOK(t, base, "FP5-402-THIRD", fpBody("user", fpPromptSentinel))
		if status != 200 || string(body) != configuredWire(t, "final-response.json") {
			t.Fatalf("cooling skip request status=%d body=%q", status, body)
		}
		records := f.spy.records()
		if len(records) != before+1 || records[len(records)-1].host != "code.example.invalid" {
			t.Fatalf("cooling first candidate was probed: %d -> %d %+v", before, len(records), records)
		}
		latest, _ = fpLatest(t, f)
		if latest.AttemptCount != 1 || latest.EffectiveProvider == nil || *latest.EffectiveProvider != "b" || latest.FailoverState != "used" {
			t.Fatalf("cooling skip attempt accounting=%+v", latest)
		}
		detail, detailRaw = fpDetail(t, f, latest.RequestID)
		if len(detail.Attempts) != 1 || detail.Attempts[0].Provider != "b" || detail.Attempts[0].Reason != "cooling_skip" {
			t.Fatalf("skip consumed/corrupted attempts: %+v", detail.Attempts)
		}
		if len(detail.Skips) != 1 || detail.Skips[0].Provider != "a" || detail.Skips[0].Reason != "cooling_skip" || detail.Skips[0].RetryAtMS == nil {
			t.Fatalf("cooling skip metadata=%+v", detail.Skips)
		}
		fpAssertAbsent(t, "skip history DTO", detailRaw)

		stop()
		fpAssertLogs(t, f)
		fpAssertDatabase(t, f)
	})

	t.Run("both_fail_second_is_terminal_and_bounded", func(t *testing.T) {
		f := newConfiguredCoreFixture(t, hotConfigTemplate)
		base, stop := startConfiguredCore(t, f)
		defer stop()
		fpSetFailover(t, f, true, "a", "b")
		fpSetResponse(t, f, "synthetic-chat-key", reply{status: 402, body: `{"error":"` + fpRawSentinel + `"}`})
		fpSetResponse(t, f, "synthetic-code-key", reply{status: 503, body: `{"error":"` + fpSecondSentinel + `"}`})

		status, body := fpPostOK(t, base, "FP5-TERMINAL", fpBody("user", fpPromptSentinel))
		if status != 502 || !bytes.Contains(body, []byte("upstream_unavailable")) || bytes.Contains(body, []byte(fpRawSentinel)) || bytes.Contains(body, []byte(fpSecondSentinel)) {
			t.Fatalf("second real failure was not the safe terminal reason: status=%d body=%q", status, body)
		}
		records := f.spy.records()
		if len(records) != 2 || records[0].host != "chat.example.invalid" || records[1].host != "code.example.invalid" {
			t.Fatalf("max-two/different-provider/frozen-set violation: %+v", records)
		}
		latest, snapshot := fpLatest(t, f)
		if latest.AttemptCount != 2 || latest.Provider != "a" || latest.EffectiveProvider != nil || latest.FailoverState != "failed" {
			t.Fatalf("terminal attempt accounting=%+v", latest)
		}
		if len(snapshot.Selections) != 1 || snapshot.Selections[0].Current != "a" {
			t.Fatalf("terminal failure changed the global selection: %+v", snapshot.Selections)
		}
		detail, detailRaw := fpDetail(t, f, latest.RequestID)
		if len(detail.Attempts) != 2 || detail.Attempts[0].UpstreamStatus == nil || *detail.Attempts[0].UpstreamStatus != 402 || detail.Attempts[1].UpstreamStatus == nil || *detail.Attempts[1].UpstreamStatus != 503 {
			t.Fatalf("second real failure did not remain the terminal row: %+v", detail.Attempts)
		}
		if detail.Attempts[0].Model != detail.Attempts[1].Model || detail.Request.UpstreamStatus == nil || *detail.Request.UpstreamStatus != 503 {
			t.Fatalf("public model or last real status drifted: %+v", detail)
		}
		if detail.Request.Usage.PromptTokens != nil || detail.Request.Usage.State == nil || *detail.Request.Usage.State != "missing" {
			t.Fatalf("failed usage fabricated: %+v", detail.Request.Usage)
		}
		fpAssertAbsent(t, "terminal client body", body)
		assertHistoryDetailPrivacy(t, "terminal history DTO", detailRaw, map[int]string{0: fpRawSentinel, 1: fpSecondSentinel})
		stop()
		fpAssertLogs(t, f)
		fpAssertDatabase(t, f)
	})

	t.Run("missing_policy_single_send", func(t *testing.T) {
		f := newConfiguredCoreFixture(t, hotConfigTemplate)
		base, stop := startConfiguredCore(t, f)
		defer stop()
		// No failover field is ever saved: the default single dispatch stands even
		// though the rejection is in the v2 matrix.
		fpSetResponse(t, f, "synthetic-chat-key", reply{status: 402, body: `{"error":"` + fpRawSentinel + `"}`})
		status, body := fpPostOK(t, base, "FP5-MISSING", fpBody("user", fpPromptSentinel))
		if status != 402 || !bytes.Contains(body, []byte("upstream_rejected")) || !bytes.Contains(body, []byte("HTTP 402")) || bytes.Contains(body, []byte(fpRawSentinel)) {
			t.Fatalf("missing policy did not single-send: status=%d body=%q", status, body)
		}
		if records := f.spy.records(); len(records) != 1 || records[0].host != "chat.example.invalid" {
			t.Fatalf("missing policy dispatched %+v", records)
		}
		latest, _ := fpLatest(t, f)
		// Version 5 keeps the single dispatch but records its one durable attempt.
		if latest.AttemptCount != 1 || latest.EffectiveProvider != nil || latest.DispatchAt == nil {
			t.Fatalf("missing policy attempt accounting=%+v", latest)
		}
		detail, detailRaw := fpDetail(t, f, latest.RequestID)
		if len(detail.Attempts) != 1 || detail.Attempts[0].Provider != "a" || len(detail.Skips) != 0 {
			t.Fatalf("single attempt accounting=%+v", detail)
		}
		assertHistoryDetailPrivacy(t, "missing-policy history DTO", detailRaw, map[int]string{0: fpRawSentinel})
	})

	t.Run("disabled_policy_single_send_even_cooling", func(t *testing.T) {
		f := newConfiguredCoreFixture(t, hotConfigTemplate)
		base, stop := startConfiguredCore(t, f)
		defer stop()
		fpSetFailover(t, f, true, "a", "b")
		// A real 402 freezes the account before a second same-class failure can
		// cool it. Use 403, which has the same C60 two-terminal rule but does not
		// arm the account-wide quota gate.
		fpSetResponse(t, f, "synthetic-chat-key", reply{status: 403, body: `{"error":"` + fpRawSentinel + `"}`})
		for _, session := range []string{"FP5-DISABLED-WARM-1", "FP5-DISABLED-WARM-2"} {
			if status, _ := fpPostOK(t, base, session, fpBody("user", fpPromptSentinel)); status != 200 {
				t.Fatalf("cooling warm-up status=%d", status)
			}
		}
		if report, _ := fpHealth(t, f, "a"); len(report.Observations) != 1 || report.Observations[0].State != "cooling" {
			t.Fatalf("warm-up did not cool a: %+v", report.Observations)
		}
		fpSetResponse(t, f, "synthetic-chat-key", reply{status: 402, body: `{"error":"` + fpRawSentinel + `"}`})
		fpSetFailover(t, f, false, "a", "b")
		before := len(f.spy.records())
		status, body := fpPostOK(t, base, "FP5-DISABLED", fpBody("user", fpPromptSentinel))
		if status != 402 || !bytes.Contains(body, []byte("upstream_rejected")) || bytes.Contains(body, []byte(fpRawSentinel)) {
			t.Fatalf("disabled policy status=%d body=%q", status, body)
		}
		records := f.spy.records()
		if len(records) != before+1 || records[len(records)-1].host != "chat.example.invalid" {
			t.Fatalf("disabled policy consulted health or fell back: %+v", records[before:])
		}
		latest, _ := fpLatest(t, f)
		// Disabled also keeps one real send now recorded as one attempt.
		if latest.EffectiveProvider != nil || latest.AttemptCount != 1 || latest.DispatchAt == nil {
			t.Fatalf("disabled policy attempt accounting=%+v", latest)
		}
		if detail, _ := fpDetail(t, f, latest.RequestID); len(detail.Attempts) != 1 || len(detail.Skips) != 0 {
			t.Fatalf("disabled policy fabricated failover rows: %+v", detail)
		}
	})
}

// TestFailurePolicyFrozenSetAndMaxTwo fixes the candidate set at admission:
// saved providers that are not listed never join, every attempt targets a
// different provider with the same frozen public model, and a third dispatch is
// never made.
func TestFailurePolicyFrozenSetAndMaxTwo(t *testing.T) {
	t.Run("unlisted_saved_provider_never_joins", func(t *testing.T) {
		f := newConfiguredCoreFixture(t, hotConfigTemplate)
		base, stop := startConfiguredCore(t, f)
		defer stop()
		// b is saved and supports the same public model but is not listed; the
		// enabled policy still needs two declared backups, so it lists a and c.
		fpSetFailover(t, f, true, "a", "c")
		fpSetResponse(t, f, "synthetic-chat-key", reply{status: 402, body: `{"error":"` + fpRawSentinel + `"}`})
		status, body := fpPostOK(t, base, "FP5-FROZEN", fpBody("user", fpPromptSentinel))
		if status != 200 || string(body) != configuredWire(t, "final-response.json") {
			t.Fatalf("listed c did not serve the fallback: status=%d body=%q", status, body)
		}
		records := f.spy.records()
		if len(records) != 2 || records[0].host != "chat.example.invalid" || records[1].host != "review.example.invalid" {
			t.Fatalf("unlisted saved provider joined: %+v", records)
		}
		for _, record := range records {
			if record.host == "code.example.invalid" {
				t.Fatal("saved provider b joined without being configured")
			}
		}
		latest, _ := fpLatest(t, f)
		detail, _ := fpDetail(t, f, latest.RequestID)
		if len(detail.Attempts) != 2 || detail.Attempts[0].Provider != "a" || detail.Attempts[1].Provider != "c" {
			t.Fatalf("frozen attempt identity=%+v", detail.Attempts)
		}
		if detail.Attempts[0].Model != "deepseek-v4.1-flash" || detail.Attempts[1].Model != "deepseek-v4.1-flash" || detail.Attempts[1].UpstreamModel != "deepseek-flash" {
			t.Fatalf("public/upstream model freeze=%+v", detail.Attempts)
		}
	})

	t.Run("max_two_and_last_real_failure", func(t *testing.T) {
		f := newConfiguredCoreFixture(t, hotConfigTemplate)
		base, stop := startConfiguredCore(t, f)
		defer stop()
		// All three saved providers are authorized, so a third dispatch would be
		// possible if the two-attempt bound were missing. Both real failures are
		// fallback-eligible and the third candidate would succeed.
		fpSetFailover(t, f, true, "a", "b", "c")
		fpSetResponse(t, f, "synthetic-chat-key", reply{status: 402, body: `{"error":"` + fpRawSentinel + `"}`})
		fpSetResponse(t, f, "synthetic-code-key", reply{status: 500, body: `{"error":"` + fpSecondSentinel + `"}`})
		fpSetResponse(t, f, "synthetic-review-key", reply{status: 200, body: configuredWire(t, "final-response.json")})
		status, body := fpPostOK(t, base, "FP5-MAX2", fpBody("user", fpPromptSentinel))
		if status != 502 || !bytes.Contains(body, []byte("upstream_unavailable")) {
			t.Fatalf("second real failure not terminal: status=%d body=%q", status, body)
		}
		records := f.spy.records()
		if len(records) != 2 || records[0].host != "chat.example.invalid" || records[1].host != "code.example.invalid" {
			t.Fatalf("attempt count/providers=%+v", records)
		}
		for _, record := range records {
			if record.host == "review.example.invalid" {
				t.Fatal("third authorized candidate was dispatched past the two-attempt bound")
			}
		}
		latest, snapshot := fpLatest(t, f)
		detail, detailRaw := fpDetail(t, f, latest.RequestID)
		if len(detail.Attempts) != 2 || detail.Attempts[0].Status != "failed" || detail.Attempts[1].Status != "failed" {
			t.Fatalf("attempt rows=%+v", detail.Attempts)
		}
		if detail.Attempts[0].Provider != "a" || detail.Attempts[1].Provider != "b" || len(detail.Skips) != 0 {
			t.Fatalf("authorized third candidate was recorded as an attempt or skip: attempts=%+v skips=%+v", detail.Attempts, detail.Skips)
		}
		if detail.Attempts[0].UpstreamStatus == nil || *detail.Attempts[0].UpstreamStatus != 402 || detail.Attempts[1].UpstreamStatus == nil || *detail.Attempts[1].UpstreamStatus != 500 {
			t.Fatalf("last real failure status lost: %+v", detail.Attempts)
		}
		if detail.Attempts[0].Model != detail.Attempts[1].Model || latest.EffectiveProvider != nil || len(snapshot.Selections) != 1 || snapshot.Selections[0].Current != "a" {
			t.Fatalf("frozen model/selection=%+v %+v", detail.Attempts, snapshot.Selections)
		}
		fpAssertAbsent(t, "max-two client body", body)
		assertHistoryDetailPrivacy(t, "max-two history DTO", detailRaw, map[int]string{0: fpRawSentinel, 1: fpSecondSentinel})
	})
}

// TestFailurePolicyCoolingSkipAfterRealFailure uses the existing isolated test
// clock only for cooldown expiry; it does not sleep for Retry-After seconds. A
// later cooling skip must not replace the first attempt's real HTTP failure.
func TestFailurePolicyCoolingSkipAfterRealFailure(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	start := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	tgSetClock(t, f, start)
	base, stop := startConfiguredCore(t, f)
	defer stop()
	fpSetFailover(t, f, true, "a", "b")
	fpSetResponse(t, f, "synthetic-chat-key", reply{status: 429, headers: map[string]string{"Retry-After": "5"}, body: `{"error":"FP5_RATE_LIMITED"}`})
	fpSetResponse(t, f, "synthetic-code-key", reply{status: 429, headers: map[string]string{"Retry-After": "60"}, body: `{"error":"FP5_RATE_LIMITED"}`})
	status, _ := fpPostOK(t, base, "FP5-COOL-WARM", fpBody("user", fpPromptSentinel))
	if status != 429 {
		t.Fatalf("rate-limit warm-up status=%d", status)
	}
	if report, _ := fpHealth(t, f, "a"); len(report.Observations) != 1 || report.Observations[0].State != "cooling" {
		t.Fatalf("a was not cooled by the real 429: %+v", report.Observations)
	}
	if report, _ := fpHealth(t, f, "b"); len(report.Observations) != 1 || report.Observations[0].State != "cooling" {
		t.Fatalf("b was not cooled by the real 429: %+v", report.Observations)
	}
	// Expire a's 5s penalty but keep b's 60s penalty active.
	tgSetClock(t, f, start.Add(10*time.Second))
	fpSetResponse(t, f, "synthetic-chat-key", reply{status: 402, body: `{"error":"` + fpRawSentinel + `"}`})
	before := len(f.spy.records())
	status, body := fpPostOK(t, base, "FP5-COOL-REAL", fpBody("user", fpPromptSentinel))
	if status != 402 || !bytes.Contains(body, []byte("HTTP 402")) || !bytes.Contains(body, []byte("upstream_rejected")) {
		t.Fatalf("skip replaced the real failure: status=%d body=%q", status, body)
	}
	records := f.spy.records()
	if len(records) != before+1 || records[len(records)-1].host != "chat.example.invalid" {
		t.Fatalf("cooling skip was probed: %+v", records[before:])
	}
	latest, _ := fpLatest(t, f)
	detail, detailRaw := fpDetail(t, f, latest.RequestID)
	if latest.AttemptCount != 1 || len(detail.Attempts) != 1 || detail.Attempts[0].Provider != "a" || detail.Attempts[0].UpstreamStatus == nil || *detail.Attempts[0].UpstreamStatus != 402 {
		t.Fatalf("real failure attempt lost: %+v", detail)
	}
	if len(detail.Skips) != 1 || detail.Skips[0].Provider != "b" || detail.Skips[0].RetryAtMS == nil {
		t.Fatalf("cooling skip metadata=%+v", detail.Skips)
	}
	fpAssertAbsent(t, "skip-after-failure client body", body)
	assertHistoryDetailPrivacy(t, "skip-after-failure history DTO", detailRaw, map[int]string{0: fpRawSentinel})
}

// TestFailurePolicyContinuationAndRestart checks that a successful backup owns
// the continuation binding, that restarting the real Core drops memory-only
// cooling/owners, and that restart itself never replays a request.
func TestFailurePolicyContinuationAndRestart(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	start := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	tgSetClock(t, f, start)
	base, stop := startConfiguredCore(t, f)
	fpSetFailover(t, f, true, "a", "b")
	fpSetResponse(t, f, "synthetic-chat-key", reply{status: 402, body: `{"error":"` + fpRawSentinel + `"}`})
	sessionID := "FP5-CONTINUATION"
	status, _ := fpPostOK(t, base, sessionID, fpBody("user", fpPromptSentinel))
	if status != 200 {
		t.Fatalf("initial fallback status=%d", status)
	}
	// R4 restores main's asynchronous completion observation. Wait for the
	// successful backup's durable rebind, not by delaying the response handler.
	waitForTerminalRecord(t, filepath.Join(f.StateDir, platform.DatabaseName), 1)
	_ = configuredFinalSnapshot(t, f)
	// Move one second so the continuation row has a strictly later start time
	// than the first turn; the fake clock otherwise ties both rows.
	tgSetClock(t, f, start.Add(time.Second))
	status, body := fpPostOK(t, base, sessionID, fpBody("assistant", fpPromptSentinel))
	if status != 200 || string(body) != configuredWire(t, "final-response.json") {
		t.Fatalf("continuation status=%d body=%q", status, body)
	}
	records := f.spy.records()
	if len(records) != 3 || records[2].host != "code.example.invalid" {
		t.Fatalf("continuation did not bind the backup: %+v", records)
	}
	latest, snapshot := fpLatest(t, f)
	detail, _ := fpDetail(t, f, latest.RequestID)
	if latest.AttemptCount != 1 || latest.Provider != "b" || detail.Request.Decision != "turn_continuation" {
		t.Fatalf("continuation binding=%+v decision=%s attempts=%+v", latest, detail.Request.Decision, detail.Attempts)
	}
	if len(snapshot.Sessions) != 1 || snapshot.Sessions[0].Provider != "b" {
		t.Fatalf("session binding=%+v", snapshot.Sessions)
	}
	// A second failure cools a while the continuation stays on b. The first
	// real 402 froze a's account for the no-reset ladder; advance past that
	// horizon so this turn reaches a again instead of being skipped, and use a
	// single-terminal rate limit so the cooling assertion is independent of the
	// earlier quota class.
	tgSetClock(t, f, start.Add(6*time.Minute))
	fpSetResponse(t, f, "synthetic-chat-key", reply{status: 429, headers: map[string]string{"Retry-After": "60"}, body: `{"error":"FP5_RATE_LIMITED"}`})
	if status, _ := fpPostOK(t, base, "FP5-CONTINUATION-NEW", fpBody("user", fpPromptSentinel)); status != 200 {
		t.Fatalf("second failure status=%d", status)
	}
	if report, _ := fpHealth(t, f, "a"); len(report.Observations) != 1 || report.Observations[0].State != "cooling" {
		t.Fatalf("a not cooling before restart: %+v", report.Observations)
	}
	beforeRestart := len(f.spy.records())
	stop()
	fpAssertLogs(t, f)
	fpAssertDatabase(t, f)
	base, stop = startConfiguredCore(t, f)
	defer stop()
	for _, provider := range []string{"a", "b"} {
		if report, raw := fpHealth(t, f, provider); len(report.Observations) != 0 {
			t.Fatalf("restart restored provider %s health: %+v", provider, report.Observations)
		} else {
			fpAssertAbsent(t, "post-restart health DTO", raw)
		}
	}
	if count := len(f.spy.records()); count != beforeRestart {
		t.Fatalf("restart replayed network: %d -> %d", beforeRestart, count)
	}
	wantHash, err := session.IdentifyEndpoint(http.Header{"X-Session-Id": {sessionID}}, "deepseek", []byte(t16HMACKey))
	if err != nil {
		t.Fatal(err)
	}
	bound := false
	for _, binding := range configuredSnapshot(t, f).Sessions {
		if binding.SessionHash == wantHash {
			bound = binding.Provider == "b"
		}
	}
	if !bound {
		t.Fatalf("restart lost the durable continuation binding for %s", sessionID)
	}
	// Clearing is proven by a real in-place dispatch to the previously cooled
	// candidate; the request count grows by exactly this new request's attempts.
	fpSetResponse(t, f, "synthetic-chat-key", reply{status: 200, body: configuredWire(t, "final-response.json")})
	tgSetClock(t, f, start.Add(7*time.Minute))
	status, body = fpPostOK(t, base, "FP5-AFTER-RESTART", fpBody("user", fpPromptSentinel))
	if status != 200 || string(body) != configuredWire(t, "final-response.json") {
		t.Fatalf("post-restart dispatch failed: status=%d body=%q", status, body)
	}
	if records := f.spy.records(); len(records) != beforeRestart+1 || records[len(records)-1].host != "chat.example.invalid" {
		t.Fatalf("restart did not clear cooling/owners: %+v", records[beforeRestart:])
	}
	latest, _ = fpLatest(t, f)
	if latest.AttemptCount != 1 || latest.EffectiveProvider == nil || *latest.EffectiveProvider != "a" {
		t.Fatalf("post-restart in-place recovery=%+v", latest)
	}
}

// fpBlockingReader blocks the first Read until release, then serves the exact
// bytes. It models a slow real response without adding any production hook.
type fpBlockingReader struct {
	data    []byte
	once    sync.Once
	started chan struct{}
	release chan struct{}
}

func (r *fpBlockingReader) Read(p []byte) (int, error) {
	r.once.Do(func() {
		close(r.started)
		<-r.release
	})
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func (r *fpBlockingReader) Close() error { return nil }

// TestFailurePolicyTerminalSnapshotSelectsThisRequest pins the race that
// configuredTerminalSnapshot closes. A previous request leaves a terminal row;
// the next request is held in-flight behind it. A snapshot-only wait that only
// checks the newest row (or a generation published before this turn's admission)
// can return the previous terminal row. The wait must instead associate the
// exact request ID, skip the previous terminal and this in-flight row, and
// return only after the asynchronous completion writer publishes this row's
// final state.
func TestFailurePolicyTerminalSnapshotSelectsThisRequest(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	base, stop := startConfiguredCore(t, f)
	defer stop()
	fpSetResponse(t, f, "synthetic-chat-key", reply{status: 200, body: configuredWire(t, "final-response.json")})
	if status, body := fpPostOK(t, base, "FP5-PRIOR-RECORD", fpBody("user", fpPromptSentinel)); status != 200 || string(body) != configuredWire(t, "final-response.json") {
		t.Fatalf("prior request status=%d body=%q", status, body)
	}
	prior := configuredTerminalSnapshot(t, f)
	priorID := prior.RecentRequests[0].RequestID

	reader := &fpBlockingReader{data: []byte(configuredWire(t, "final-response.json")), started: make(chan struct{}), release: make(chan struct{})}
	fpSetResponse(t, f, "synthetic-chat-key", reply{status: 200, reader: reader})
	done := make(chan struct {
		status int
		body   []byte
		err    error
	}, 1)
	go func() {
		status, body, err := fpPost(base, "FP5-CURRENT-RECORD", fpBody("user", fpPromptSentinel), waitBudget(20*time.Second))
		done <- struct {
			status int
			body   []byte
			err    error
		}{status, body, err}
	}()
	select {
	case <-reader.started:
	case <-time.After(waitBudget(5 * time.Second)):
		close(reader.release)
		t.Fatal("request never reached the fake upstream")
	}
	// Admission persisted this request before the upstream send, so the fixture
	// can name the exact row while the 1 Hz snapshot cache may still be stale.
	currentID := configuredNewestRequestID(t, f)
	if currentID == priorID {
		close(reader.release)
		t.Fatalf("landed row did not change: prior=%s current=%s", priorID, currentID)
	}
	inFlight := configuredWaitSnapshot(t, func() control.Snapshot { return configuredSnapshot(t, f) }, func(s control.Snapshot) bool {
		request, ok := configuredRequestByID(s, currentID)
		return ok && request.Status == "inflight"
	}, waitBudget(8*time.Second), func(s control.Snapshot) string {
		return "current request never appeared in-flight: " + configuredRequestState(s, currentID)
	})
	// The previous terminal snapshot and the current in-flight snapshot must
	// both be rejected for this request ID. A newest-row terminal check would
	// have accepted the previous snapshot.
	if configuredRequestTerminal(prior, currentID) {
		close(reader.release)
		t.Fatal("previous request's terminal row accepted as this request's final record")
	}
	if configuredRequestTerminal(inFlight, currentID) {
		close(reader.release)
		t.Fatal("in-flight row accepted as this request's final record")
	}
	close(reader.release)
	select {
	case got := <-done:
		if got.err != nil || got.status != 200 || string(got.body) != configuredWire(t, "final-response.json") {
			t.Fatalf("request status=%d err=%v body=%q", got.status, got.err, got.body)
		}
	case <-time.After(waitBudget(10 * time.Second)):
		t.Fatal("request did not complete after release")
	}
	terminal := configuredTerminalSnapshot(t, f)
	latest, ok := configuredRequestByID(terminal, currentID)
	if !ok || !configuredRequestTerminal(terminal, currentID) || latest.Status != "completed" || latest.AttemptCount != 1 {
		t.Fatalf("terminal wait returned the wrong record: %s", configuredRequestState(terminal, currentID))
	}

	// Replay the observed publication order through the same wait: only the
	// generation carrying this request's final row is accepted.
	published := []control.Snapshot{prior, inFlight, terminal}
	calls := 0
	replayed := configuredWaitTerminal(t, func() control.Snapshot {
		s := published[min(calls, len(published)-1)]
		calls++
		return s
	}, currentID, waitBudget(8*time.Second))
	if calls != len(published) {
		t.Fatalf("terminal wait accepted snapshot %d of %d", calls, len(published))
	}
	if request, ok := configuredRequestByID(replayed, currentID); !ok || !configuredRequestTerminal(replayed, currentID) || request.RequestID != latest.RequestID {
		t.Fatalf("replayed wait returned a different record: %s", configuredRequestState(replayed, currentID))
	}
	// A snapshot that already carries the final row returns immediately, with no
	// newer sequence required.
	calls = 0
	if got := configuredWaitTerminal(t, func() control.Snapshot { calls++; return terminal }, currentID, waitBudget(8*time.Second)); calls != 1 || got.Sequence != terminal.Sequence {
		t.Fatalf("already-final snapshot was not returned immediately: calls=%d", calls)
	}
}

// TestFailurePolicyLateCompletionKeepsNewestHead holds one older request at its
// fallback response, lets a newer head complete on the admitted provider, and
// releases the old request afterward. The newest-head CAS must keep the newer
// binding; the older row still records its own effective provider.
func TestFailurePolicyLateCompletionKeepsNewestHead(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	base, stop := startConfiguredCore(t, f)
	fpSetFailover(t, f, true, "a", "b")
	// A 403 keeps this test about late completion and newest-head ownership: a
	// real 402 would freeze a's account and hide the later in-place dispatch.
	fpSetResponse(t, f, "synthetic-chat-key", reply{status: 403, body: `{"error":"` + fpRawSentinel + `"}`})
	reader := &fpBlockingReader{data: []byte(configuredWire(t, "final-response.json")), started: make(chan struct{}), release: make(chan struct{})}
	fpSetResponse(t, f, "synthetic-code-key", reply{status: 200, reader: reader})
	sessionID := "FP5-NEWEST-HEAD"
	oldDone := make(chan struct {
		status int
		body   []byte
		err    error
	}, 1)
	go func() {
		status, body, err := fpPost(base, sessionID, fpBody("user", fpPromptSentinel), waitBudget(20*time.Second))
		oldDone <- struct {
			status int
			body   []byte
			err    error
		}{status, body, err}
	}()
	select {
	case <-reader.started:
	case <-time.After(waitBudget(5 * time.Second)):
		close(reader.release)
		t.Fatal("old fallback attempt never reached the fake upstream")
	}
	// The newer turn follows the current selection and succeeds on a.
	fpSetResponse(t, f, "synthetic-chat-key", reply{status: 200, body: configuredWire(t, "final-response.json")})
	status, body := fpPostOK(t, base, sessionID, fpBody("user", "FP5_NEWEST_HEAD"))
	if status != 200 || string(body) != configuredWire(t, "final-response.json") {
		close(reader.release)
		t.Fatalf("newer turn status=%d body=%q", status, body)
	}
	close(reader.release)
	select {
	case got := <-oldDone:
		if got.err != nil || got.status != 200 || string(got.body) != configuredWire(t, "final-response.json") {
			t.Fatalf("older completion status=%d err=%v body=%q", got.status, got.err, got.body)
		}
	case <-time.After(waitBudget(10 * time.Second)):
		t.Fatal("older request did not finish")
	}
	newer, _ := fpLatest(t, f)
	stop()
	data := configuredDurable(t, f)
	var newerRecord, olderRecord store.TurnRequestRecord
	found := 0
	for _, request := range data.RecentRequests {
		if request.RequestID == newer.RequestID {
			found++
			newerRecord = request
			continue
		}
		olderRecord = request
	}
	if found != 1 || len(data.RecentRequests) != 2 {
		t.Fatalf("request rows=%+v", data.RecentRequests)
	}
	if len(data.Bindings) != 1 || data.Bindings[0].ProviderID != "a" || data.Bindings[0].ModelID != "deepseek-v4.1-flash" {
		t.Fatalf("late old completion changed the newest head: %+v", data.Bindings)
	}
	db, err := sql.Open("sqlite", filepath.Join(f.StateDir, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var head string
	if err := db.QueryRow("SELECT head_request_id FROM session_bindings").Scan(&head); err != nil || head != newer.RequestID {
		t.Fatalf("newest head request=%q want=%q err=%v", head, newer.RequestID, err)
	}
	if newerRecord.AttemptCount != 1 || olderRecord.AttemptCount != 2 {
		t.Fatalf("attempt ownership newer=%d older=%d", newerRecord.AttemptCount, olderRecord.AttemptCount)
	}
	if olderRecord.EffectiveProvider == nil || *olderRecord.EffectiveProvider != "b" || newerRecord.EffectiveProvider == nil || *newerRecord.EffectiveProvider != "a" {
		t.Fatalf("late old effective provider audit lost: newer=%+v older=%+v", newerRecord, olderRecord)
	}
	fpAssertLogs(t, f)
	fpAssertDatabase(t, f)
}
