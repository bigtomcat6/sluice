package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/privacy"
	"sluice/internal/privacy/journal"
	"sluice/internal/session"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

func privacyFixture(t testing.TB, d *Dispatcher, enabled bool, action string) (*privacy.Service, *journal.Journal) {
	return privacyModelFixture(t, d, enabled, action, nil)
}

func privacyModelFixture(t testing.TB, d *Dispatcher, enabled bool, action string, model privacy.ModelManager, rootKey ...[]byte) (*privacy.Service, *journal.Journal) {
	t.Helper()
	root := t.TempDir()
	anchor, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal("anchor open")
	}
	defer anchor.Close()
	stateDir := filepath.Join(root, "state")
	opts := privacy.RepositoryOptions{DurableAncestor: anchor}
	repo, err := privacy.OpenRepository(stateDir, opts)
	if err != nil || !repo.Inspect().Available {
		t.Fatal("repository assembly")
	}
	if len(rootKey) != 0 {
		// Pin only this disposable fixture's mask bytes, without changing the global RNG.
		if err := repo.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, "privacy.key"), rootKey[0], 0600); err != nil {
			t.Fatal(err)
		}
		repo, err = privacy.OpenRepository(stateDir, opts)
		if err != nil || !repo.Inspect().Available {
			t.Fatal("seeded repository assembly")
		}
	}
	t.Cleanup(func() {
		if closer, ok := any(repo).(interface{ Close() error }); ok {
			_ = closer.Close()
		}
	})
	s, err := privacy.NewService(context.Background(), repo, privacy.ServiceDeps{Guard: model})
	if err != nil {
		t.Fatal("service assembly")
	}
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	snap := s.Inspect()
	settings := snap.Settings
	settings.Enabled, settings.Words = enabled, []string{"synthetic-prompt"}
	settings.ModelEnabled = model != nil
	if action != "" {
		settings.Actions["CUSTOM"] = action
	}
	if _, err = s.Update(context.Background(), privacy.UpdateRequest{BaseRevision: snap.Revision, Settings: settings}); err != nil {
		t.Fatal("policy update")
	}
	j, err := journal.Open(context.Background(), filepath.Join(root, "masking"), journal.Options{})
	if err != nil {
		t.Fatal("journal assembly")
	}
	t.Cleanup(func() { _ = j.Close(context.Background()) })
	attach, ok := any(d).(interface {
		attachPrivacy(*privacy.Service, *journal.Journal) error
	})
	if !ok {
		t.Fatal("privacy attachment missing")
	}
	if attach.attachPrivacy(s, j) != nil {
		t.Fatal("privacy attachment failed")
	}
	return s, j
}

type privacyFailModel struct {
	find func(context.Context) (privacy.FindResult, error)
}

func (m privacyFailModel) Find(ctx context.Context, _ []string, _ privacy.Priority, _ privacy.ModelIdentity) (privacy.FindResult, error) {
	return m.find(ctx)
}
func (privacyFailModel) ArtifactIdentity() privacy.ModelIdentity {
	return privacy.ModelIdentity{ModelSHA256: strings.Repeat("a", 64), HelperArchiveSHA256: strings.Repeat("b", 64), Target: "synthetic", DetectorVersion: "synthetic"}
}
func (privacyFailModel) Status() privacy.ModelStatus  { return privacy.ModelStatus{Installed: true} }
func (privacyFailModel) Verify(context.Context) error { return nil }
func (privacyFailModel) StartDownload() (privacy.DownloadReceipt, error) {
	return privacy.DownloadReceipt{}, errors.New("disabled")
}
func (privacyFailModel) CancelDownload()                  {}
func (privacyFailModel) Remove(context.Context) error     { return nil }
func (privacyFailModel) ResetCache(context.Context) error { return nil }
func (privacyFailModel) Close(context.Context) error      { return nil }

func TestPrivacyDispatchModelFailureAndFrozenEntry(t *testing.T) {
	for _, mode := range []string{"timeout", "cancel", "model_error", "input_refusal"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			rt := &recordingTransport{}
			d, _, _, _ := hotHarness(t, seams{roundTrip: rt})
			model := privacyFailModel{find: func(context.Context) (privacy.FindResult, error) {
				if mode == "cancel" {
					cancel()
					return privacy.FindResult{}, context.Canceled
				}
				if mode == "timeout" {
					return privacy.FindResult{}, context.DeadlineExceeded
				}
				if mode == "input_refusal" {
					// A detector that answered that this request's own content
					// cannot be read. The client must see a 413 and never be told
					// that the detector is unavailable.
					return privacy.FindResult{}, &privacy.Error{Code: privacy.CodePayloadTooLarge}
				}
				return privacy.FindResult{}, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
			}}
			_, j := privacyModelFixture(t, d, true, "", model)
			err := d.DispatchRequest(ctx, httptest.NewRecorder(), hotRC, http.Header{"X-Session-ID": {"synthetic-session"}}, hotBody)
			if err == nil {
				t.Fatal("model error admitted")
			}
			if mode == "input_refusal" {
				var appErr *Error
				if !errors.As(err, &appErr) || appErr.Code != privacy.CodePayloadTooLarge || appErr.Status != http.StatusRequestEntityTooLarge {
					t.Fatalf("input refusal: status=%d code=%s", appErr.Status, appErr.Code)
				}
				if reason := privacy.DiagnosticReason(err); reason != privacy.ReasonUnknown {
					t.Fatalf("input refusal reason=%d", reason)
				}
			}
			if rt.callCount() != 0 {
				t.Fatal("unsafe dispatch")
			}
			record, err := j.Get(context.Background(), "00000000000000000000000000000001")
			if err != nil || record.DispatchAttempted || record.UpstreamStatus != nil || record.MaskingUS == nil || record.Agent != "unknown" {
				t.Fatal("failed model observation")
			}
			if mode == "cancel" && record.DownstreamStatus != nil {
				t.Fatal("unwritten cancellation status")
			}
		})
	}
	var service *privacy.Service
	rt := &recordingTransport{}
	rt.set(func(*http.Request, int) (*http.Response, error) { return hotResponse(200, hotOK), nil })
	d, _, _, _ := hotHarness(t, seams{roundTrip: rt, resolveCredential: func(context.Context, credentials.Ref) (string, error) {
		snap := service.Inspect()
		settings := snap.Settings
		settings.Enabled = false
		if _, err := service.Update(context.Background(), privacy.UpdateRequest{BaseRevision: snap.Revision, Settings: settings}); err != nil {
			return "", err
		}
		return "synthetic-key", nil
	}})
	service, _ = privacyFixture(t, d, true, "")
	if hotDispatch(d, httptest.NewRecorder(), hotBody) != nil || rt.callCount() != 1 || strings.Contains(string(rt.body(0)), "synthetic-prompt") {
		t.Fatal("entry policy was not frozen")
	}
}

func TestPrivacyDetectorSwitchAtSendAdmission(t *testing.T) {
	for _, point := range []string{"after masking", "after admission"} {
		t.Run(point, func(t *testing.T) {
			var svc *privacy.Service
			switchOff := func() {
				mediaAppUpdatePrivacy(t, svc, func(s *privacy.Settings) { s.ModelEnabled = false })
			}
			rt := &recordingTransport{}
			rt.set(func(*http.Request, int) (*http.Response, error) {
				if point == "after admission" {
					// The selection may publish during transport, and the admitted
					// send must still settle using its frozen route and body.
					switchOff()
				}
				return hotResponse(http.StatusOK, hotOK), nil
			})
			d, _, _, _ := hotHarness(t, seams{roundTrip: rt})
			model := privacyFailModel{find: func(context.Context) (privacy.FindResult, error) {
				return privacy.FindResult{ModelArtifact: (privacyFailModel{}).ArtifactIdentity(), Matches: [][]privacy.Found{nil}}, nil
			}}
			var j *journal.Journal
			svc, j = privacyModelFixture(t, d, true, "", model)
			if point == "after masking" {
				d.stallWatch = func(context.Context, *session.RequestSelection, session.StalledCommitGate, context.CancelCauseFunc) func() {
					// The final masked body and reasoning have already passed validation.
					switchOff()
					return func() {}
				}
			}
			w := httptest.NewRecorder()
			err := hotDispatch(d, w, hotBody)
			record, recordErr := j.Get(context.Background(), "00000000000000000000000000000001")
			if recordErr != nil {
				t.Fatal(recordErr)
			}
			if point == "after admission" {
				if err != nil || w.Code != http.StatusOK || rt.callCount() != 1 || !record.DispatchAttempted || record.Provider != "a" {
					t.Fatalf("admitted send: status=%d err=%v calls=%d record=%t", w.Code, err, rt.callCount(), record.DispatchAttempted)
				}
				return
			}
			var appErr *Error
			if !errors.As(err, &appErr) || appErr.Code != privacy.CodeTimeout || w.Code != http.StatusGatewayTimeout || rt.callCount() != 0 || record.DispatchAttempted || record.UpstreamStatus != nil {
				t.Fatalf("stale send: status=%d err=%v calls=%d record=%t", w.Code, err, rt.callCount(), record.DispatchAttempted)
			}
		})
	}
}

func TestPrivacyFinalOverridesAndTiming(t *testing.T) {
	templates := hotCatalog()
	templates[0].Body = map[string]json.RawMessage{"extra": json.RawMessage(`"synthetic-prompt"`)}
	rt := &recordingTransport{}
	rt.set(func(*http.Request, int) (*http.Response, error) { return hotResponse(200, hotOK), nil })
	var started time.Time
	d, _, _, _, _ := hotHarnessCatalogRT(t, seams{roundTrip: rt, relay: func(ctx context.Context, w http.ResponseWriter, resp *http.Response, opt gateway.RelayOptions) (gateway.RelayResult, error) {
		started = opt.StartedAt
		return gateway.Relay(ctx, w, resp, opt)
	}}, templates)
	_, j := privacyFixture(t, d, true, "")
	entry := time.Now()
	if hotDispatch(d, httptest.NewRecorder(), hotBody) != nil || rt.callCount() != 1 {
		t.Fatal("final override dispatch")
	}
	if started.Before(entry) || strings.Contains(string(rt.body(0)), "synthetic-prompt") {
		t.Fatal("final composition or network timing")
	}
	record, err := j.Get(context.Background(), "00000000000000000000000000000001")
	if err != nil || record.Provider != "a" || record.Model == "" || record.Link != "deepseek" || record.Agent != "unknown" || !record.DispatchAttempted || record.UpstreamStatus == nil || *record.UpstreamStatus != 200 || record.DownstreamStatus == nil || *record.DownstreamStatus != 200 {
		t.Fatal("actual producer metadata")
	}
	for _, enabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "override_off", true: "override_on"}[enabled], func(t *testing.T) {
			rt := &recordingTransport{}
			d, _, _, _ := hotHarness(t, seams{roundTrip: rt})
			privacyFixture(t, d, enabled, "")
			request, err := d.validate(hotBody)
			if err != nil {
				t.Fatal("request fixture")
			}
			sel, _, err := d.router.Begin(context.Background(), "deepseek", strings.Repeat("a", 64), request, time.Now())
			if err != nil {
				t.Fatal("selection fixture")
			}
			// Invalid configured n is normally rejected by graph compilation too;
			// the production selected-request boundary remains the final gate.
			sel.Route.EndpointBody = map[string]json.RawMessage{"n": json.RawMessage(`2`)}
			if _, err := gateway.ValidateSelectedRequest(request, sel.Route); err == nil {
				t.Fatal("invalid configured n was admitted")
			}
			if rt.callCount() != 0 {
				t.Fatal("unsafe dispatch")
			}
		})
	}
}

func TestPrivacyFinalOverridePermutations(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for layers := 1; layers < 8; layers++ {
			for _, n := range []string{"1", "2", "0", "null", "1.5", "\"1\""} {
				t.Run(fmt.Sprintf("enabled_%t_layers_%d_n_%s", enabled, layers, strings.ReplaceAll(n, "\"", "")), func(t *testing.T) {
					rt := &recordingTransport{}
					rt.set(func(*http.Request, int) (*http.Response, error) { return hotResponse(200, hotOK), nil })
					d, _, _, _ := hotHarness(t, seams{roundTrip: rt})
					privacyFixture(t, d, enabled, "")
					request, err := d.validate(hotBody)
					if err != nil {
						t.Fatal("request fixture")
					}
					sel, _, err := d.router.Begin(context.Background(), "deepseek", strings.Repeat("a", 64), request, time.Now())
					if err != nil {
						t.Fatal("selection fixture")
					}
					// These corrupt frozen routes intentionally bypass graph validation;
					// the production selected-request boundary remains the only final
					// single-choice gate. Run it here before dispatching the fixture.
					for index, target := range []*map[string]json.RawMessage{&sel.Route.ProviderBody, &sel.Route.ModelBody, &sel.Route.EndpointBody} {
						if layers&(1<<index) != 0 {
							*target = map[string]json.RawMessage{"n": json.RawMessage(n), fmt.Sprintf("layer_%d", index): json.RawMessage(`"synthetic-prompt"`), "winner": json.RawMessage(fmt.Sprintf("%d", index))}
						}
					}
					selectedBody, err := gateway.ValidateSelectedRequest(request, sel.Route)
					if n != "1" {
						if err == nil || rt.callCount() != 0 {
							t.Fatal("invalid final choice was admitted")
						}
						return
					}
					if err != nil {
						t.Fatal("valid final override rejected")
					}
					sel.Body = selectedBody
					err = d.runFailover(context.Background(), httptest.NewRecorder(), sel)
					if err != nil || rt.callCount() != 1 {
						t.Fatal("valid final override rejected")
					}
					if enabled && strings.Contains(string(rt.body(0)), "synthetic-prompt") {
						t.Fatal("final override not masked")
					}
					var body map[string]json.RawMessage
					if json.Unmarshal(rt.body(0), &body) != nil {
						t.Fatal("wire body")
					}
					winner := 0
					for i := 0; i < 3; i++ {
						if layers&(1<<i) != 0 {
							winner = i
						}
					}
					if string(body["winner"]) != fmt.Sprintf("%d", winner) {
						t.Fatal("override precedence changed")
					}
				})
			}
		}
	}
}

func TestPrivacyActualPreparedMetadataBoundary(t *testing.T) {
	templates := hotCatalog()
	templates[0].BaseURL = "https://synthetic-meta.invalid/private-base-sentinel/v1"
	var wireURL string
	rt := &recordingTransport{}
	rt.set(func(req *http.Request, _ int) (*http.Response, error) {
		wireURL = req.URL.String()
		return hotResponse(200, hotOK), nil
	})
	d, _, _, _, _ := hotHarnessCatalogRT(t, seams{roundTrip: rt}, templates)
	_, j := privacyFixture(t, d, true, "")
	var metas []privacy.RequestMeta
	d.privacyMetaObserve = func(meta privacy.RequestMeta) { metas = append(metas, meta) }
	if hotDispatch(d, httptest.NewRecorder(), hotBody) != nil || len(metas) != 1 || rt.callCount() != 1 {
		t.Fatal("actual metadata producer count")
	}
	meta := metas[0]
	if meta.BaseURL != wireURL || !strings.Contains(wireURL, "private-base-sentinel") || meta.Agent != "unknown" || meta.ProviderID != "a" || meta.PublicModel == "" || meta.LinkID != "deepseek" || meta.SessionHMAC == "" || meta.StartedAt.IsZero() {
		t.Fatal("actual prepared metadata provenance")
	}
	record, err := j.Get(context.Background(), meta.RequestID)
	if err != nil || record.Provider != meta.ProviderID || record.Model != meta.PublicModel || record.Link != meta.LinkID || record.Agent != "unknown" {
		t.Fatal("journal provenance")
	}
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal("record projection")
	}
	for _, sentinel := range []string{meta.BaseURL, meta.SessionHMAC, "synthetic-session", "private-base-sentinel", "synthetic-key"} {
		if strings.Contains(string(raw), sentinel) {
			t.Fatal("private metadata reached journal projection")
		}
	}
}

func TestPrivacyActualRestorationAccounting(t *testing.T) {
	rt := &recordingTransport{}
	rt.set(func(req *http.Request, _ int) (*http.Response, error) {
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		raw, err := io.ReadAll(req.Body)
		if err != nil || json.Unmarshal(raw, &body) != nil || len(body.Messages) != 1 {
			t.Fatal("wire fixture")
		}
		encoded, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": body.Messages[0].Content}, "finish_reason": "stop"}}})
		return hotResponse(200, string(encoded)), nil
	})
	d, _, _, _ := hotHarness(t, seams{roundTrip: rt})
	_, j := privacyFixture(t, d, true, "")
	w := httptest.NewRecorder()
	if hotDispatch(d, w, hotBody) != nil {
		t.Fatal("restored dispatch")
	}
	if !strings.Contains(w.Body.String(), "synthetic-prompt") {
		t.Fatal("response was not restored")
	}
	record, err := j.Get(context.Background(), "00000000000000000000000000000001")
	if err != nil || record.Counts.Restored != 1 {
		t.Fatal("restoration accounting")
	}
}

func TestPrivacyDispatchFinalBodyAndZeroSendFailure(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		t.Run(map[bool]string{false: "mask", true: "block"}[blocked], func(t *testing.T) {
			rt := &recordingTransport{}
			rt.set(func(r *http.Request, _ int) (*http.Response, error) {
				if r.Header.Get("Authorization") != "Bearer synthetic-key" {
					t.Error("authentication changed")
				}
				return hotResponse(200, hotOK), nil
			})
			d, _, _, _ := hotHarness(t, seams{roundTrip: rt})
			s, _ := privacyFixture(t, d, true, "")
			if blocked {
				snap := s.Inspect()
				settings := snap.Settings
				settings.Actions["TERM"] = "block"
				if _, err := s.Update(context.Background(), privacy.UpdateRequest{BaseRevision: snap.Revision, Settings: settings}); err != nil {
					t.Fatal("block policy")
				}
			}
			err := hotDispatch(d, httptest.NewRecorder(), hotBody)
			if blocked {
				if err == nil {
					t.Fatal("block admitted")
				}
				if rt.callCount() != 0 {
					t.Fatal("unsafe dispatch")
				}
				return
			}
			if err != nil || rt.callCount() != 1 {
				t.Fatal("masked dispatch failed")
			}
			if strings.Contains(string(rt.body(0)), "synthetic-prompt") {
				t.Fatal("unmasked final body")
			}
		})
	}
}

func TestPrivacyDispatchSingleChoiceBoundary(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, n := range []string{"0", "2", "1", ""} {
			t.Run(n+map[bool]string{false: "off", true: "on"}[enabled], func(t *testing.T) {
				rt := &recordingTransport{}
				rt.set(func(*http.Request, int) (*http.Response, error) { return hotResponse(200, hotOK), nil })
				d, _, _, _ := hotHarness(t, seams{roundTrip: rt})
				privacyFixture(t, d, enabled, "")
				body := strings.TrimSuffix(string(hotBody), "}")
				if n != "" {
					body += `,"n":` + n
				}
				body += "}"
				err := hotDispatch(d, httptest.NewRecorder(), json.RawMessage(body))
				if n == "0" || n == "2" {
					if err == nil || rt.callCount() != 0 {
						t.Fatal("unsafe dispatch")
					}
				} else if err != nil || rt.callCount() != 1 {
					t.Fatal("single choice rejected")
				}
			})
		}
	}
}

func TestPrivacyDispatchObservationAndCleanup(t *testing.T) {
	// Terminal metadata now uses the durable attempt finalization path, so the
	// legacy completion-queue enqueue_error mode is obsolete; the failover
	// barrier tests cover persistence failure instead.
	for _, mode := range []string{"prepare_error", "canceled", "closed_canceled", "after_prepare_canceled", "unavailable", "block", "model_error", "model_timeout", "roundtrip_error", "response_and_error", "nil_response", "relay_error", "success"} {
		t.Run(mode, func(t *testing.T) {
			rt := &recordingTransport{}
			rt.set(func(*http.Request, int) (*http.Response, error) {
				switch mode {
				case "roundtrip_error":
					return nil, errors.New("synthetic_transport")
				case "response_and_error":
					return hotResponse(418, hotOK), errors.New("synthetic_transport")
				case "nil_response":
					return nil, nil
				case "relay_error":
					return hotResponse(200, `{}`), nil
				}
				return hotResponse(200, hotOK), nil
			})
			hooks := seams{roundTrip: rt}
			if mode == "prepare_error" {
				hooks.prepare = func(configured.Route, json.RawMessage, bool, string, string) (upstream.PreparedRequest, error) {
					return upstream.PreparedRequest{}, errors.New("synthetic_prepare")
				}
			}
			d, st, q, _ := hotHarness(t, hooks)
			var model privacy.ModelManager
			if mode == "model_error" || mode == "model_timeout" {
				model = privacyFailModel{find: func(context.Context) (privacy.FindResult, error) {
					if mode == "model_timeout" {
						return privacy.FindResult{}, context.DeadlineExceeded
					}
					return privacy.FindResult{}, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
				}}
			}
			s, j := privacyModelFixture(t, d, true, "", model)
			request, err := d.validate(hotBody)
			if err != nil {
				t.Fatal("request fixture")
			}
			sel, _, err := d.router.Begin(context.Background(), "deepseek", strings.Repeat("b", 64), request, time.Now())
			if err != nil {
				t.Fatal("selection fixture")
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var events []string
			d.privacyObserve = func(event string) {
				events = append(events, event)
				if event == "prepared" && mode == "after_prepare_canceled" {
					cancel()
				}
			}
			switch mode {
			case "canceled":
				cancel()
			case "closed_canceled":
				_ = s.Close(context.Background())
				cancel()
			case "unavailable":
				_ = s.Close(context.Background())
			case "block":
				snap := s.Inspect()
				settings := snap.Settings
				settings.Actions["TERM"] = "block"
				if _, err := s.Update(ctx, privacy.UpdateRequest{BaseRevision: snap.Revision, Settings: settings}); err != nil {
					t.Fatal("block fixture")
				}
			}
			w := httptest.NewRecorder()
			dispatchErr := d.runFailover(ctx, w, sel)
			wantEvents := []string{"prepared", "end", "telemetry", "finish", "close"}
			if mode == "prepare_error" || mode == "canceled" || mode == "closed_canceled" {
				// No target preparation starts for a request already cancelled
				// before its first attempt.
				wantEvents = []string{"end", "telemetry", "finish"}
			}
			if !reflect.DeepEqual(events, wantEvents) {
				t.Fatalf("cleanup event counts/order mode %s: count %d", mode, len(events))
			}
			if (mode == "success") != (dispatchErr == nil) {
				t.Fatal("terminal classification")
			}
			wantCalls := 1
			if mode == "prepare_error" || mode == "canceled" || mode == "closed_canceled" || mode == "after_prepare_canceled" || mode == "unavailable" || mode == "block" || model != nil {
				wantCalls = 0
			}
			if rt.callCount() != wantCalls {
				t.Fatal("dispatch count")
			}
			record, err := j.Get(context.Background(), sel.RequestID)
			if err != nil || record.DispatchAttempted != (wantCalls == 1) || record.Agent != "unknown" {
				t.Fatal("producer outcome")
			}
			if mode == "canceled" || mode == "closed_canceled" || mode == "after_prepare_canceled" {
				if record.DownstreamStatus != nil {
					t.Fatal("cancellation fabricated status")
				}
			} else if record.DownstreamStatus == nil || *record.DownstreamStatus != w.Code {
				t.Fatal("actual downstream status")
			}
			if mode == "response_and_error" {
				if record.UpstreamStatus == nil || *record.UpstreamStatus != 418 {
					t.Fatal("actual upstream status lost")
				}
			}
			if wantCalls == 0 || mode == "roundtrip_error" || mode == "nil_response" {
				if record.UpstreamStatus != nil {
					t.Fatal("upstream status fabricated")
				}
			}
			hotShutdown(t, q, false)
			completion := hotRecord(t, st, 1)
			if completion.Status == "inflight" {
				t.Fatal("completion missing")
			}
			d.runtime.DecisionRW.RLock()
			n := d.runtime.InflightRequestsLocked()
			d.runtime.DecisionRW.RUnlock()
			if n != 0 {
				t.Fatal("selection leaked")
			}
		})
	}
	rt := &recordingTransport{}
	rt.set(func(*http.Request, int) (*http.Response, error) { return hotResponse(200, hotOK), nil })
	d, _, _, _ := hotHarness(t, seams{roundTrip: rt})
	s, _ := privacyFixture(t, d, false, "")
	if err := s.Close(context.Background()); err != nil {
		t.Fatal("close")
	}
	if err := hotDispatch(d, httptest.NewRecorder(), hotBody); err == nil {
		t.Fatal("unavailable service bypassed")
	}
	if rt.callCount() != 0 {
		t.Fatal("unsafe dispatch")
	}
	d.runtime.DecisionRW.RLock()
	n := d.runtime.InflightRequestsLocked()
	d.runtime.DecisionRW.RUnlock()
	if n != 0 {
		t.Fatal("selection leaked")
	}
}

func TestPrivacySelectionAndTelemetryCompletion(t *testing.T) {
	d, st, q, _ := hotHarness(t, seams{})
	privacyFixture(t, d, true, "")
	if hotDispatch(d, httptest.NewRecorder(), hotBody) != nil {
		t.Fatal("dispatch")
	}
	hotShutdown(t, q, false)
	r := hotRecord(t, st, 1)
	if r.Status != "completed" {
		t.Fatal("completion missing")
	}
	d.runtime.DecisionRW.RLock()
	n := d.runtime.InflightRequestsLocked()
	d.runtime.DecisionRW.RUnlock()
	if n != 0 {
		t.Fatal("selection leaked")
	}
}

func TestPrivacyCommittedStreamAbort(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, mode := range []string{"bad_choice", "enqueue_failed", "precommit", "success"} {
			t.Run(mode+map[bool]string{false: "baseline", true: "privacy"}[enabled], func(t *testing.T) {
				rt := &recordingTransport{}
				rt.set(func(*http.Request, int) (*http.Response, error) {
					legal := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"safe\"}}]}\n\n"
					bad := "data: {\"choices\":[{\"index\":1,\"delta\":{\"content\":\"invalid\"}}]}\n\n"
					wire := legal + bad
					if mode == "precommit" {
						wire = bad
					}
					if mode == "success" {
						wire = legal + "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
					}
					r := hotResponse(200, wire)
					r.Header.Set("Content-Type", "text/event-stream")
					return r, nil
				})
				d, _, _, _ := hotHarness(t, seams{roundTrip: rt})
				_, j := privacyFixture(t, d, enabled, "")
				var events []string
				d.privacyObserve = func(event string) { events = append(events, event) }
				if mode == "enqueue_failed" {
					d.enqueue = func(store.Completion) error { return errors.New("synthetic_enqueue") }
				}
				h := &dataHandler{dispatcher: d, limiter: gateway.NewLimiter(gateway.MaxConcurrentRequests)}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					// Exercise the real HTTP edge without duplicating transport admission.
					h.serveChatContext(w, r, &hotRC, nil)
				}))
				defer server.Close()
				req, _ := http.NewRequest("POST", server.URL, strings.NewReader(strings.TrimSuffix(string(hotBody), "}")+`,"stream":true}`))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Session-ID", "synthetic-session")
				resp, err := server.Client().Do(req)
				if err != nil {
					t.Fatal("HTTP response unavailable")
				}
				defer resp.Body.Close()
				body, readErr := io.ReadAll(resp.Body)
				status := 200
				if mode == "precommit" {
					status = 502
				}
				if resp.StatusCode != status || (mode != "success" && strings.Contains(string(body), "[DONE]")) || strings.Contains(string(body), `"content":"invalid"`) {
					t.Fatal("invalid terminal stream")
				}
				if (mode == "bad_choice" || mode == "enqueue_failed") && readErr == nil {
					t.Fatal("committed SSE failure ended as normal EOF")
				}
				if (mode == "success" || mode == "precommit") && readErr != nil {
					t.Fatal("successful or precommit response was interrupted")
				}
				if rt.callCount() != 1 {
					t.Fatal("dispatch count")
				}
				h.drain()
				if !reflect.DeepEqual(events, []string{"prepared", "end", "telemetry", "finish", "close"}) {
					t.Fatal("HTTP abort preceded cleanup or duplicate cleanup")
				}
				record, err := j.Get(context.Background(), "00000000000000000000000000000001")
				if err != nil || record.DownstreamStatus == nil || *record.DownstreamStatus != status {
					t.Fatal("committed observation")
				}
				if mode != "success" && record.ErrorCode == "" {
					t.Fatal("failure summary missing")
				}
			})
		}
	}
}
