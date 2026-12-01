package integration

// Real-Core observation closure for T26. These tests consume the frozen T23
// fixture and the production control API only: no codec shortcut, no second
// persistence path and no synthetic health projection.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/privacy/journal"
	"sluice/internal/protocol"
	"sluice/internal/store"
)

func TestProtocolCoreObservations(t *testing.T) {
	t.Run("native_usage_plain_and_stream", func(t *testing.T) {
		// Conversation observations include native stream frames; System One
		// has no stream and its own Core observation scenario.
		for _, desc := range protocolConversationDescriptors() {
			id := desc.ID
			t.Run(string(id), func(t *testing.T) {
				f := newProtocolCore(t, id, id)
				routerPath := filepath.Join(f.StateDir, "router.json")
				routerBefore, err := os.ReadFile(routerPath)
				if err != nil {
					t.Fatal(err)
				}
				wantPrompt, wantCached, wantOutput := int64(20), int64(5), int64(9)
				if id == protocol.Ollama {
					wantCached = 0
				}

				// Plain native response: cache read is observed separately from
				// cache write, and the client still receives the content.
				setJSONReply(t, f, obsJSONResponse(t, id, protocolWireModel, obsUsageMap(id, 20, 5, 9), true, protocolTextFinal))
				status, _, raw := f.SendClient(t, id, false, protocolSessionID, protocolTextRequest(id, false))
				requireClientSuccess(t, status, raw)
				requireText(t, protocolResponseView(t, id, raw).Text, protocolTextFinal)
				sends := f.Upstream.Sends()
				if len(sends) != 1 {
					t.Fatalf("plain sends=%d", len(sends))
				}
				for name, values := range sends[0].Header {
					lower := strings.ToLower(name)
					if strings.HasPrefix(lower, "x-modelrouter-") || lower == "cookie" || lower == "origin" {
						t.Fatalf("outbound observation request leaked header %q", name)
					}
					for _, value := range values {
						if value == protocolDataToken || value == protocolControlToken {
							t.Fatalf("outbound observation request leaked a local token in %q", name)
						}
					}
				}
				if ua := strings.ToLower(sends[0].Header.Get("User-Agent")); strings.Contains(ua, "sluice") {
					t.Fatalf("outbound observation request used a product identity: %q", ua)
				}
				got := obsWaitDetail(t, f, 1)
				obsRequireDetail(t, got, id, 20, 5, 9, obsUsageState(id))

				// A cumulative stream must end at the latest native counters,
				// not the sum of earlier frames.
				setStreamReply(t, f, obsStreamResponse(id, protocolWireModel, 20, 5, 9), id)
				status, _, raw = f.SendClient(t, id, true, protocolSessionID, protocolTextRequest(id, true))
				requireClientSuccess(t, status, raw)
				streamView := protocolStreamView(t, id, raw)
				if streamView.Text != "obs stream" || !streamView.Terminal {
					t.Fatalf("stream observation text/terminal: %+v raw=%s", streamView, raw)
				}
				got = obsWaitDetail(t, f, 1)
				obsRequireDetail(t, got, id, wantPrompt, wantCached, wantOutput, obsUsageState(id))
				if id == protocol.Ollama {
					if got.detail.Request.Usage.CachedTokens != nil || got.detail.Attempts[0].CachedTokens != nil {
						t.Fatalf("ollama cache must stay unknown: %+v", got.detail.Request.Usage)
					}
				}

				routerAfter, err := os.ReadFile(routerPath)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(routerBefore, routerAfter) {
					t.Fatal("observations rewrote router.json")
				}
				// reasoning_tokens is now the normalized control field itself;
				// native detail names and their own containers must stay absent.
				if bytes.Contains(got.raw, []byte("cache_creation_input_tokens")) ||
					bytes.Contains(got.raw, []byte("thoughtsTextTokenCount")) ||
					bytes.Contains(got.raw, []byte("thoughtsTokenCount")) ||
					bytes.Contains(got.raw, []byte("completion_tokens_details")) {
					t.Fatalf("history persisted native usage detail instead of normalized facts: %s", got.raw)
				}
				for _, secret := range []string{protocolProviderKey, protocolDataToken, protocolControlToken} {
					if bytes.Contains(got.raw, []byte(secret)) {
						t.Fatalf("history exposed a private sentinel")
					}
				}

				// Missing model is not filled from the configured wire model.
				setJSONReply(t, f, obsJSONResponse(t, id, nil, obsUsageMap(id, 20, 5, 9), true, protocolTextFinal))
				status, _, raw = f.SendClient(t, id, false, protocolSessionID, protocolTextRequest(id, false))
				requireClientSuccess(t, status, raw)
				got = obsWaitDetail(t, f, 1)
				if got.detail.ResponseModel == nil || got.detail.ResponseModel.State != "missing" ||
					got.detail.ResponseModel.ReturnedModel != "" {
					t.Fatalf("missing model was synthesized from configuration: %+v", got.detail.ResponseModel)
				}
			})
		}
	})

	t.Run("invalid_usage_keeps_content", func(t *testing.T) {
		for _, desc := range protocolConversationDescriptors() {
			id := desc.ID
			t.Run(string(id), func(t *testing.T) {
				f := newProtocolCore(t, id, id)
				setJSONReply(t, f, obsBadUsageResponse(id))
				status, _, raw := f.SendClient(t, id, false, protocolSessionID, protocolTextRequest(id, false))
				requireClientSuccess(t, status, raw)
				requireText(t, protocolResponseView(t, id, raw).Text, protocolTextFinal)
				got := obsWaitDetail(t, f, 1)
				wantState := "invalid"
				switch id {
				case protocol.OpenAIChat, protocol.OpenAIResponses:
					wantState = "missing"
				case protocol.Gemini:
					wantState = "partial"
				}
				if state := obsUsageStateValue(got.detail.Request.Usage.State); state != wantState {
					t.Fatalf("usage state=%q want %q usage=%+v", state, wantState, got.detail.Request.Usage)
				}
				if got.detail.Attempts[0].UsageState == nil || *got.detail.Attempts[0].UsageState != wantState {
					t.Fatalf("attempt usage state=%v want %q", got.detail.Attempts[0].UsageState, wantState)
				}
				if got.detail.AttemptUsage != nil && got.detail.AttemptUsage.Known {
					t.Fatalf("invalid usage became a known total: %+v", got.detail.AttemptUsage)
				}
				if state := obsUsageStateValue(got.detail.Request.Usage.State); state == "missing" || state == "invalid" {
					if got.detail.Request.Usage.PromptTokens != nil || got.detail.Request.Usage.OutputTokens != nil {
						t.Fatalf("unknown/invalid usage was projected as zero: %+v", got.detail.Request.Usage)
					}
				}
				if id == protocol.Gemini {
					usage := got.detail.Request.Usage
					if usage.PromptTokens == nil || *usage.PromptTokens != 11 ||
						usage.OutputTokens != nil || usage.CachedTokens != nil {
						t.Fatalf("gemini missing thoughts became a known output: %+v", usage)
					}
				}
			})
		}
	})

	t.Run("zero_preserved_and_int64_overflow_invalid", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		setJSONReply(t, f, obsJSONResponse(t, protocol.OpenAIChat, protocolWireModel, obsUsageMap(protocol.OpenAIChat, 5, 0, 2), true, protocolTextFinal))
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, protocolTextRequest(protocol.OpenAIChat, false))
		requireClientSuccess(t, status, raw)
		got := obsWaitDetail(t, f, 1)
		if got.detail.Request.Usage.CachedTokens == nil || *got.detail.Request.Usage.CachedTokens != 0 ||
			got.detail.Attempts[0].CachedTokens == nil || *got.detail.Attempts[0].CachedTokens != 0 {
			t.Fatalf("real zero cache was erased: %+v", got.detail.Request.Usage)
		}
		if got.detail.AttemptUsage == nil || !got.detail.AttemptUsage.Known {
			t.Fatalf("complete zero usage total: %+v", got.detail.AttemptUsage)
		}

		overflow := map[string]any{"prompt_tokens": json.Number("18446744073709551616"), "completion_tokens": 2}
		setJSONReply(t, f, obsJSONResponse(t, protocol.OpenAIChat, protocolWireModel, overflow, true, protocolTextFinal))
		status, _, raw = f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, protocolTextRequest(protocol.OpenAIChat, false))
		requireClientSuccess(t, status, raw)
		requireText(t, protocolResponseView(t, protocol.OpenAIChat, raw).Text, protocolTextFinal)
		got = obsWaitDetail(t, f, 1)
		if state := obsUsageStateValue(got.detail.Request.Usage.State); state != "invalid" {
			t.Fatalf("int64 overflow usage state=%q", state)
		}
		if got.detail.Request.Usage.PromptTokens != nil || got.detail.Request.Usage.OutputTokens != nil {
			t.Fatalf("int64 overflow became a pseudo-count: %+v", got.detail.Request.Usage)
		}
	})

	t.Run("response_model_late_conflict_and_missing", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		// A later valid frame may supply the model declaration.
		f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write([]byte(`data: {"id":"late","object":"chat.completion.chunk","created":1,"choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}` + "\n\n"))
			_, _ = w.Write([]byte(`data: {"model":"wire-large","choices":[{"index":0,"delta":{"content":"late model"},"finish_reason":null}]}` + "\n\n"))
			_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
		})
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, true, protocolSessionID, protocolTextRequest(protocol.OpenAIChat, true))
		requireClientSuccess(t, status, raw)
		got := obsWaitDetail(t, f, 1)
		if got.detail.ResponseModel == nil || got.detail.ResponseModel.State != "match" ||
			got.detail.ResponseModel.ReturnedModel != protocolWireModel {
			t.Fatalf("late model observation: %+v", got.detail.ResponseModel)
		}

		// Conflicting declarations retain the first value and the first conflict.
		f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write([]byte(`data: {"model":"wire-large","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}` + "\n\n"))
			_, _ = w.Write([]byte(`data: {"model":"other-wire","choices":[{"index":0,"delta":{"content":"conflict"},"finish_reason":null}]}` + "\n\n"))
			_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
		})
		status, _, raw = f.SendClient(t, protocol.OpenAIChat, true, protocolSessionID, protocolTextRequest(protocol.OpenAIChat, true))
		requireClientSuccess(t, status, raw)
		got = obsWaitDetail(t, f, 1)
		if got.detail.ResponseModel == nil || got.detail.ResponseModel.State != "conflict" ||
			got.detail.ResponseModel.ReturnedModel != protocolWireModel ||
			got.detail.ResponseModel.ConflictingModel != "other-wire" {
			t.Fatalf("conflicting model observation: %+v", got.detail.ResponseModel)
		}

		// A different declaration is diagnostic, never replaced by configuration.
		setJSONReply(t, f, obsJSONResponse(t, protocol.OpenAIChat, "other-wire", obsUsageMap(protocol.OpenAIChat, 20, 5, 9), true, protocolTextFinal))
		status, _, raw = f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, protocolTextRequest(protocol.OpenAIChat, false))
		requireClientSuccess(t, status, raw)
		got = obsWaitDetail(t, f, 1)
		if got.detail.ResponseModel == nil || got.detail.ResponseModel.State != "different" ||
			got.detail.ResponseModel.ReturnedModel != "other-wire" {
			t.Fatalf("different model observation: %+v", got.detail.ResponseModel)
		}
	})

	t.Run("multi_attempt_usage_total", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		f.Configure(t, func(doc *credentials.RouterDocument) {
			doc.Links[0].Attempts = 2
		})
		f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
			if len(f.Upstream.Sends()) == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"type":"rate_limit_error","message":"synthetic"},"usage":{"prompt_tokens":4,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":1}}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(obsJSONResponse(t, protocol.OpenAIChat, protocolWireModel, obsUsageMap(protocol.OpenAIChat, 20, 5, 9), true, protocolTextFinal))
		})
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, protocolTextRequest(protocol.OpenAIChat, false))
		requireClientSuccess(t, status, raw)
		if sends := len(f.Upstream.Sends()); sends != 2 {
			t.Fatalf("attempt sends=%d want 2", sends)
		}
		got := obsWaitDetail(t, f, 2)
		if got.item.AttemptCount != 2 || got.item.EffectiveProvider == nil || *got.item.EffectiveProvider != "backup" {
			t.Fatalf("parent attempt projection: %+v", got.item)
		}
		if got.detail.AttemptUsage == nil || !got.detail.AttemptUsage.Known ||
			got.detail.AttemptUsage.PromptTokens == nil || *got.detail.AttemptUsage.PromptTokens != 24 ||
			got.detail.AttemptUsage.CachedTokens == nil || *got.detail.AttemptUsage.CachedTokens != 6 ||
			got.detail.AttemptUsage.OutputTokens == nil || *got.detail.AttemptUsage.OutputTokens != 11 {
			t.Fatalf("attempt usage total: %+v", got.detail.AttemptUsage)
		}
		first, second := got.detail.Attempts[0], got.detail.Attempts[1]
		if first.UpstreamModel != protocolWireModel || second.UpstreamModel != protocolWireModel {
			t.Fatalf("attempt wire model mismatch: %q %q", first.UpstreamModel, second.UpstreamModel)
		}
		if first.Status != "failed" || first.UpstreamStatus == nil || *first.UpstreamStatus != http.StatusTooManyRequests ||
			first.CommitState != "no" || first.DispatchStarted == nil || !*first.DispatchStarted {
			t.Fatalf("rejected attempt facts: %+v", first)
		}
		if second.Status != "completed" || second.UpstreamStatus == nil || *second.UpstreamStatus != http.StatusOK ||
			second.CommitState != "yes" || second.DispatchStarted == nil || !*second.DispatchStarted {
			t.Fatalf("completed attempt facts: %+v", second)
		}
	})

	t.Run("unsafe_integer_projection", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		// One unsafe counter is omitted from history; two safe counters whose
		// sum exceeds the JS-safe bound make the aggregate numeric_unavailable.
		statuses := []struct {
			prompt int64
		}{{9007199254740992}, {5000000000000000}, {5000000000000000}}
		for _, row := range statuses {
			usage := fmt.Sprintf(`{"prompt_tokens":%d,"completion_tokens":2}`, row.prompt)
			setJSONReply(t, f, []byte(fmt.Sprintf(`{"id":"unsafe","object":"chat.completion","created":1,"model":"wire-large","choices":[{"index":0,"message":{"role":"assistant","content":"safe content"},"finish_reason":"stop"}],"usage":%s}`, usage)))
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, protocolTextRequest(protocol.OpenAIChat, false))
			requireClientSuccess(t, status, raw)
		}
		// Newest has a safe value; the oldest unsafe one stays unknown.
		first := obsWaitDetail(t, f, 1)
		if first.detail.Request.Usage.PromptTokens == nil || *first.detail.Request.Usage.PromptTokens != 5000000000000000 {
			t.Fatalf("safe integer projection: %+v", first.detail.Request.Usage)
		}
		// The earliest request is now third in the page.
		page := obsPage(t, f, 3)
		oldest := page.Items[2]
		status, raw := f.Control(t, "GET", "/api/v3/history/requests/"+oldest.RequestID, nil)
		if status != http.StatusOK {
			t.Fatalf("history detail status=%d body=%s", status, raw)
		}
		var detail control.HistoryDetail
		if err := json.Unmarshal(raw, &detail); err != nil {
			t.Fatal(err)
		}
		if detail.Request.Usage.PromptTokens != nil || detail.Attempts[0].PromptTokens != nil {
			t.Fatalf("unsafe integer was rounded: %+v", detail.Request.Usage)
		}
		summary := obsSummary(t, f, 3)
		if summary.Metrics.Input.Availability != store.UsageAvailability("numeric_unavailable") ||
			summary.Metrics.Input.Value != nil {
			t.Fatalf("unsafe aggregate input metric: %+v", summary.Metrics.Input)
		}
		if summary.Metrics.Output.Value == nil || *summary.Metrics.Output.Value != 6 {
			t.Fatalf("known output metric: %+v", summary.Metrics.Output)
		}
	})

	t.Run("throughput_sums_eligible_units", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		type sample struct {
			delay  time.Duration
			output int64
			got    obsDetail
		}
		samples := []sample{{delay: 220 * time.Millisecond, output: 10}, {delay: 400 * time.Millisecond, output: 100}}
		for i := range samples {
			row := &samples[i]
			usage := fmt.Sprintf(`{"prompt_tokens":1,"completion_tokens":%d,"prompt_tokens_details":{"cached_tokens":0}}`, row.output)
			f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				flusher, _ := w.(http.Flusher)
				_, _ = w.Write([]byte(`data: {"id":"throughput","object":"chat.completion.chunk","created":1,"model":"wire-large","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}` + "\n\n"))
				_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"content":"x"},"finish_reason":null}]}` + "\n\n"))
				if flusher != nil {
					flusher.Flush()
				}
				time.Sleep(row.delay)
				_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"))
				_, _ = w.Write([]byte(`data: {"choices":[],"usage":` + usage + `}` + "\n\n"))
				_, _ = w.Write([]byte("data: [DONE]\n\n"))
				if flusher != nil {
					flusher.Flush()
				}
			})
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, true, protocolSessionID, protocolTextRequest(protocol.OpenAIChat, true))
			requireClientSuccess(t, status, raw)
			row.got = obsWaitDetail(t, f, 1)
			if row.got.detail.Request.DurationMS == nil || row.got.detail.Request.TTFTMS == nil {
				t.Fatalf("throughput timing missing: %+v", row.got.detail.Request)
			}
		}
		summary := obsSummary(t, f, 2)
		if summary.Metrics.Throughput.Value == nil || summary.Metrics.Throughput.KnownSamples == nil ||
			*summary.Metrics.Throughput.KnownSamples != 2 {
			t.Fatalf("throughput metric: %+v", summary.Metrics.Throughput)
		}
		var output, generation int64
		avgRows := 0.0
		for _, row := range samples {
			gen := *row.got.detail.Request.DurationMS - *row.got.detail.Request.TTFTMS
			if gen < 200 {
				t.Fatalf("fixture generation window too short: %dms", gen)
			}
			output += row.output
			generation += gen
			avgRows += float64(row.output) / float64(gen)
		}
		avgRows = 1000 * avgRows / float64(len(samples))
		want := 1000 * float64(output) / float64(generation)
		value := *summary.Metrics.Throughput.Value
		if math.Abs(value-want) > want*0.25 {
			t.Fatalf("throughput=%v want summed eligible %v (per-row average %v)", value, want, avgRows)
		}
		if math.Abs(value-want) >= math.Abs(value-avgRows) {
			t.Fatalf("throughput collapsed to a per-row average: %v vs %v", value, avgRows)
		}
	})

	t.Run("semantic_ttft", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			// Role/created bytes are not business output: they arrive without
			// a semantic TTFT. The text is delayed so first-byte and semantic
			// timestamps cannot be conflated.
			_, _ = w.Write([]byte(`data: {"id":"ttft","object":"chat.completion.chunk","created":1,"model":"wire-large","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}` + "\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(60 * time.Millisecond)
			_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"content":"semantic"},"finish_reason":null}]}` + "\n\n"))
			_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"))
			_, _ = w.Write([]byte(`data: {"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}` + "\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
		})
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, true, protocolSessionID, protocolTextRequest(protocol.OpenAIChat, true))
		requireClientSuccess(t, status, raw)
		got := obsWaitDetail(t, f, 1)
		if got.detail.Request.TTFTMS == nil || *got.detail.Request.TTFTMS < 40 {
			t.Fatalf("parent semantic TTFT=%v", got.detail.Request.TTFTMS)
		}
		if got.detail.Attempts[0].TTFTMS == nil || *got.detail.Attempts[0].TTFTMS < 40 {
			t.Fatalf("attempt semantic TTFT=%v", got.detail.Attempts[0].TTFTMS)
		}
		started, err := time.Parse(time.RFC3339Nano, got.detail.Request.StartedAt)
		if err != nil {
			t.Fatal(err)
		}
		if got.detail.Request.FirstByteAt == nil {
			t.Fatal("first upstream byte was not observed")
		}
		firstByte, err := time.Parse(time.RFC3339Nano, *got.detail.Request.FirstByteAt)
		if err != nil {
			t.Fatal(err)
		}
		firstByteMS := firstByte.Sub(started).Milliseconds()
		if firstByteMS > *got.detail.Request.TTFTMS-20 {
			t.Fatalf("TTFT reused first byte: first=%dms ttft=%dms", firstByteMS, *got.detail.Request.TTFTMS)
		}
	})

	t.Run("non_semantic_frames_have_no_ttft", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write([]byte(": keepalive\n\n"))
			_, _ = w.Write([]byte(`data: {"id":"empty","object":"chat.completion.chunk","created":1,"model":"wire-large","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}` + "\n\n"))
			_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"))
			_, _ = w.Write([]byte(`data: {"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":0}}` + "\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
		})
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, true, protocolSessionID, protocolTextRequest(protocol.OpenAIChat, true))
		requireClientSuccess(t, status, raw)
		got := obsWaitDetail(t, f, 1)
		if got.detail.Request.TTFTMS != nil || got.detail.Attempts[0].TTFTMS != nil {
			t.Fatalf("non-semantic frames produced TTFT: request=%v attempt=%v", got.detail.Request.TTFTMS, got.detail.Attempts[0].TTFTMS)
		}
		if got.detail.Request.FirstByteAt == nil {
			t.Fatal("non-semantic stream did not observe the upstream first byte")
		}
	})

	t.Run("privacy_preparation_excluded_from_duration", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		protocolEnablePrivacy(t, f, nil)
		setJSONReply(t, f, obsJSONResponse(t, protocol.OpenAIChat, protocolWireModel, obsUsageMap(protocol.OpenAIChat, 3, 0, 2), true, protocolTextFinal))
		// A measurable masking phase makes the exclusion assertion meaningful:
		// the logical duration must stay below the masking time alone, so privacy
		// preparation was subtracted rather than folded into the network window.
		text := strings.Repeat(protocolPrivacySecretA+" ", 20000)
		body := protocolSetUserText(t, protocolTextRequest(protocol.OpenAIChat, false), text)
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
		requireClientSuccess(t, status, raw)
		got := obsWaitDetail(t, f, 1)
		if got.detail.Request.DurationMS == nil || got.detail.Request.FinishedAt == nil || got.detail.Request.FirstByteAt == nil {
			t.Fatalf("logical timing missing: %+v", got.detail.Request)
		}
		record := obsWaitPrivacyRecord(t, f)
		if record.MaskingUS == nil || *record.MaskingUS < 4000 {
			t.Fatalf("fixture did not exercise measurable masking: %+v", record.MaskingUS)
		}
		maskingMS := *record.MaskingUS / 1000
		if *got.detail.Request.DurationMS+2 >= maskingMS {
			t.Fatalf("logical duration retained privacy preparation: duration=%dms masking=%dms",
				*got.detail.Request.DurationMS, maskingMS)
		}
		// The attempt clock starts after preparation, so its TTFT cannot contain
		// the masking interval either.
		if got.detail.Attempts[0].TTFTMS == nil || *got.detail.Attempts[0].TTFTMS+2 >= maskingMS {
			t.Fatalf("attempt TTFT retained privacy preparation: ttft=%v masking=%dms", got.detail.Attempts[0].TTFTMS, maskingMS)
		}
	})

	t.Run("http200_error_does_not_fallback_or_recover", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		f.Configure(t, func(doc *credentials.RouterDocument) {
			doc.Links[0].Attempts = 2
		})
		f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"error":{"type":"server_error","message":"synthetic native failure"}}`))
		})
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, protocolTextRequest(protocol.OpenAIChat, false))
		if status == http.StatusOK {
			t.Fatalf("HTTP200 native error became client success: %s", raw)
		}
		if sends := len(f.Upstream.Sends()); sends != 1 {
			t.Fatalf("HTTP200 native error triggered fallback: sends=%d", sends)
		}
		got := obsWaitDetail(t, f, 1)
		attempt := got.detail.Attempts[0]
		if attempt.Status != "failed" || attempt.UpstreamStatus == nil || *attempt.UpstreamStatus != http.StatusOK ||
			attempt.ErrorCode == nil || *attempt.ErrorCode == "" || attempt.DispatchStarted == nil || !*attempt.DispatchStarted {
			t.Fatalf("HTTP200 error attempt facts: %+v", attempt)
		}
		report := obsProviderHealth(t, f, "target")
		for _, observation := range report.Observations {
			if observation.State == "healthy" || observation.State == "recovered" {
				t.Fatalf("HTTP200 native error recovered health: %+v", observation)
			}
		}
	})

	t.Run("config_and_control_projection", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.AnthropicMessages)
		setJSONReply(t, f, obsJSONResponse(t, protocol.AnthropicMessages, protocolWireModel, obsUsageMap(protocol.AnthropicMessages, 20, 5, 9), true, protocolTextFinal))
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, protocolTextRequest(protocol.OpenAIChat, false))
		requireClientSuccess(t, status, raw)

		status, configRaw := f.Control(t, "GET", "/api/v3/config", nil)
		if status != http.StatusOK {
			t.Fatalf("config GET status=%d body=%s", status, configRaw)
		}
		var config control.ConfigDocument
		if err := json.Unmarshal(configRaw, &config); err != nil {
			t.Fatal(err)
		}
		if config.RouterVersion != credentials.RouterVersionCurrent || len(config.Providers) != 2 ||
			config.Providers[0].Protocol != protocol.AnthropicMessages ||
			config.Providers[0].Auth.HasKey {
			t.Fatalf("config observation: %+v", config)
		}
		for _, secret := range []string{protocolProviderKey, protocolDataToken, protocolControlToken} {
			if bytes.Contains(configRaw, []byte(secret)) {
				t.Fatal("config GET exposed a private sentinel")
			}
		}

		// The old writer shape without router_version is rejected before any
		// write, even with an empty provider list.
		status, body := f.Control(t, "PUT", "/api/v3/config", []byte(`{"base_revision":"","models":[],"providers":[],"links":[]}`))
		if status != http.StatusConflict || !bytes.Contains(body, []byte("config_upgrade_required")) {
			t.Fatalf("old config writer status=%d body=%s", status, body)
		}
		status, afterRaw := f.Control(t, "GET", "/api/v3/config", nil)
		if status != http.StatusOK {
			t.Fatalf("config re-read status=%d body=%s", status, afterRaw)
		}
		var after control.ConfigDocument
		if err := json.Unmarshal(afterRaw, &after); err != nil {
			t.Fatal(err)
		}
		if after.Revision != config.Revision {
			t.Fatalf("rejected writer changed config revision %q -> %q", config.Revision, after.Revision)
		}
	})
}

// obsDetail is one terminal request projection plus its raw bounded response.
type obsDetail struct {
	item   control.RoutingRequest
	detail control.HistoryDetail
	raw    []byte
}

func obsPage(t *testing.T, f *protocolCoreFixture, want int) control.HistoryPage {
	t.Helper()
	deadline := time.Now().Add(waitBudget(3 * time.Second))
	for {
		status, raw := f.Control(t, "POST", control.HistoryQueryPath, []byte(`{"endpoint":"build","limit":100}`))
		if status != http.StatusOK {
			t.Fatalf("history query status=%d body=%s", status, raw)
		}
		var page control.HistoryPage
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatalf("history page: %v %s", err, raw)
		}
		ready := len(page.Items) >= want
		for i := 0; ready && i < want; i++ {
			ready = page.Items[i].FinishedAt != nil && page.Items[i].Status != "inflight"
		}
		if ready {
			return page
		}
		if time.Now().After(deadline) {
			t.Fatalf("history did not reach %d terminal requests: %s", want, raw)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func obsWaitDetail(t *testing.T, f *protocolCoreFixture, wantAttempts int) obsDetail {
	t.Helper()
	deadline := time.Now().Add(waitBudget(3 * time.Second))
	for {
		page := obsPage(t, f, 1)
		item := page.Items[0]
		status, raw := f.Control(t, "GET", "/api/v3/history/requests/"+item.RequestID, nil)
		if status == http.StatusOK {
			var detail control.HistoryDetail
			if err := json.Unmarshal(raw, &detail); err != nil {
				t.Fatalf("history detail: %v %s", err, raw)
			}
			if len(detail.Attempts) == wantAttempts && detail.Request.FinishedAt != nil && detail.Request.Status != "inflight" {
				return obsDetail{item: item, detail: detail, raw: raw}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("history detail did not reach %d attempts: status=%d %s", wantAttempts, status, raw)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func obsRequireDetail(t *testing.T, got obsDetail, id protocol.ID, prompt, cached, output int64, state string) {
	t.Helper()
	item, detail := got.item, got.detail
	if item.Status != "completed" || item.CommitState != "yes" || item.AttemptCount != 1 ||
		item.Provider != "target" || item.EffectiveProvider == nil || *item.EffectiveProvider != "target" ||
		item.UpstreamModel != protocolWireModel || item.DispatchAt == nil || item.FinishedAt == nil {
		t.Fatalf("request projection: %+v", item)
	}
	if detail.Request.TTFTMS == nil || detail.Request.DurationMS == nil || detail.Request.FirstByteAt == nil {
		t.Fatalf("request timings: ttft=%v duration=%v first_byte=%v", detail.Request.TTFTMS, detail.Request.DurationMS, detail.Request.FirstByteAt)
	}
	usage := detail.Request.Usage
	if obsUsageStateValue(usage.State) != state {
		t.Fatalf("request usage state=%v want %q", usage.State, state)
	}
	if usage.PromptTokens == nil || *usage.PromptTokens != prompt ||
		usage.OutputTokens == nil || *usage.OutputTokens != output {
		t.Fatalf("request usage: %+v want p=%d o=%d", usage, prompt, output)
	}
	if id == protocol.Ollama {
		if usage.CachedTokens != nil {
			t.Fatalf("ollama cache became zero: %+v", usage)
		}
	} else if usage.CachedTokens == nil || *usage.CachedTokens != cached {
		t.Fatalf("request cache usage: %+v want c=%d", usage, cached)
	}
	attempt := detail.Attempts[0]
	if attempt.Number != 1 || attempt.Provider != "target" || attempt.UpstreamModel != protocolWireModel ||
		attempt.Status != "completed" || attempt.UpstreamStatus == nil || *attempt.UpstreamStatus != http.StatusOK ||
		attempt.CommitState != "yes" || attempt.DispatchStarted == nil || !*attempt.DispatchStarted ||
		attempt.TTFTMS == nil || attempt.FinishedAtMS == nil {
		t.Fatalf("attempt projection: %+v", attempt)
	}
	if attempt.PromptTokens == nil || *attempt.PromptTokens != prompt ||
		attempt.OutputTokens == nil || *attempt.OutputTokens != output {
		t.Fatalf("attempt usage: %+v", attempt)
	}
	if id != protocol.Ollama && (attempt.CachedTokens == nil || *attempt.CachedTokens != cached) {
		t.Fatalf("attempt cache usage: %+v", attempt)
	}
	if attempt.UsageState == nil || *attempt.UsageState != state {
		t.Fatalf("attempt usage state=%v want %q", attempt.UsageState, state)
	}
	if detail.AttemptUsage == nil {
		t.Fatal("attempt usage total missing")
	}
	if state == "complete" {
		if !detail.AttemptUsage.Known || detail.AttemptUsage.PromptTokens == nil || *detail.AttemptUsage.PromptTokens != prompt {
			t.Fatalf("complete attempt total: %+v", detail.AttemptUsage)
		}
	} else if detail.AttemptUsage.Known {
		t.Fatalf("non-complete attempt total became known: %+v", detail.AttemptUsage)
	}
	if id != protocol.Ollama && (detail.ResponseModel == nil || detail.ResponseModel.State != "match" ||
		detail.ResponseModel.ReturnedModel != protocolWireModel) {
		t.Fatalf("response model: %+v", detail.ResponseModel)
	}
}

func obsUsageState(id protocol.ID) string {
	if id == protocol.Ollama {
		return "partial"
	}
	return "complete"
}

func obsUsageStateValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func obsUsageMap(id protocol.ID, prompt, cached, output int64) map[string]any {
	switch id {
	case protocol.OpenAIChat:
		return map[string]any{"prompt_tokens": prompt, "completion_tokens": output,
			"prompt_tokens_details": map[string]any{"cached_tokens": cached}}
	case protocol.OpenAIResponses:
		return map[string]any{"input_tokens": prompt, "output_tokens": output,
			"input_tokens_details": map[string]any{"cached_tokens": cached}}
	case protocol.AnthropicMessages:
		const cacheWrite = int64(3)
		return map[string]any{"input_tokens": prompt - cached - cacheWrite,
			"cache_creation_input_tokens": cacheWrite, "cache_read_input_tokens": cached,
			"output_tokens": output}
	case protocol.Gemini:
		const thoughts = int64(2)
		return map[string]any{"promptTokenCount": prompt, "candidatesTokenCount": output - thoughts,
			"thoughtsTokenCount": thoughts, "cachedContentTokenCount": cached}
	case protocol.Ollama:
		return map[string]any{"prompt_eval_count": prompt, "eval_count": output}
	}
	return nil
}

// obsJSONResponse builds one complete native response with the complete usage
// object. A nil model omits the declaration instead of filling configuration.
func obsJSONResponse(t *testing.T, id protocol.ID, model any, usage map[string]any, includeUsage bool, text string) []byte {
	t.Helper()
	switch id {
	case protocol.OpenAIChat:
		doc := map[string]any{"id": "obs-chat", "object": "chat.completion", "created": 1,
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": text}, "finish_reason": "stop"}}}
		if model != nil {
			doc["model"] = model
		}
		if includeUsage {
			doc["usage"] = usage
		}
		return wireJSON(doc)
	case protocol.OpenAIResponses:
		doc := map[string]any{"id": "resp_obs", "object": "response", "created_at": 1, "status": "completed",
			"output": []any{map[string]any{"type": "message", "id": "msg_obs", "status": "completed", "role": "assistant",
				"content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}}}}
		if model != nil {
			doc["model"] = model
		}
		if includeUsage {
			doc["usage"] = usage
		}
		return wireJSON(doc)
	case protocol.AnthropicMessages:
		doc := map[string]any{"id": "msg_obs", "type": "message", "role": "assistant",
			"content": []any{map[string]any{"type": "text", "text": text}}, "stop_reason": "end_turn", "stop_sequence": nil}
		if model != nil {
			doc["model"] = model
		}
		if includeUsage {
			doc["usage"] = usage
		}
		return wireJSON(doc)
	case protocol.Gemini:
		doc := map[string]any{"candidates": []any{map[string]any{
			"content":      map[string]any{"role": "model", "parts": []any{map[string]any{"text": text}}},
			"finishReason": "STOP", "index": 0}}}
		if model != nil {
			doc["modelVersion"] = model
		}
		if includeUsage {
			doc["usageMetadata"] = usage
		}
		return wireJSON(doc)
	case protocol.Ollama:
		doc := map[string]any{"model": protocolWireModel, "created_at": "2026-01-01T00:00:00Z",
			"message": map[string]any{"role": "assistant", "content": text}, "done": true, "done_reason": "stop"}
		if model == nil {
			delete(doc, "model")
		} else {
			doc["model"] = model
		}
		if includeUsage {
			for key, value := range usage {
				doc[key] = value
			}
		}
		return wireJSON(doc)
	}
	return nil
}

func obsBadUsageResponse(id protocol.ID) []byte {
	text := protocolTextFinal
	switch id {
	case protocol.OpenAIChat:
		return wireJSON(map[string]any{"id": "bad", "object": "chat.completion", "created": 1, "model": protocolWireModel,
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": text}, "finish_reason": "stop"}}})
	case protocol.OpenAIResponses:
		return wireJSON(map[string]any{"id": "bad", "object": "response", "created_at": 1, "status": "completed", "model": protocolWireModel,
			"output": []any{map[string]any{"type": "message", "id": "bad", "status": "completed", "role": "assistant",
				"content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}}},
			"usage": nil})
	case protocol.AnthropicMessages:
		return wireJSON(map[string]any{"id": "bad", "type": "message", "role": "assistant", "model": protocolWireModel,
			"content": []any{map[string]any{"type": "text", "text": text}}, "stop_reason": "end_turn", "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": 11, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0, "output_tokens": -1}})
	case protocol.Gemini:
		return wireJSON(map[string]any{"candidates": []any{map[string]any{
			"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": text}}}, "finishReason": "STOP", "index": 0}},
			"usageMetadata": map[string]any{"promptTokenCount": 11, "candidatesTokenCount": 7}, "modelVersion": protocolWireModel})
	case protocol.Ollama:
		return wireJSON(map[string]any{"model": protocolWireModel, "created_at": "2026-01-01T00:00:00Z",
			"message": map[string]any{"role": "assistant", "content": text}, "done": true, "done_reason": "stop",
			"prompt_eval_count": 11, "eval_count": "invalid"})
	}
	return nil
}

// obsStreamResponse builds one cumulative stream. Chat and Messages repeat an
// earlier usage value before the final one; Gemini leaves thoughts unknown
// until the final frame. The observation must end at the latest counters.
func obsStreamResponse(id protocol.ID, model string, prompt, cached, output int64) []byte {
	switch id {
	case protocol.OpenAIChat:
		first := `{"prompt_tokens":20,"completion_tokens":3}`
		final := fmt.Sprintf(`{"prompt_tokens":%d,"completion_tokens":%d,"prompt_tokens_details":{"cached_tokens":%d}}`, prompt, output, cached)
		return []byte(
			`data: {"id":"chat_obs","object":"chat.completion.chunk","created":1,"model":"` + model + `","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}` + "\n\n" +
				`data: {"choices":[{"index":0,"delta":{"content":"obs "},"finish_reason":null}]}` + "\n\n" +
				`data: {"choices":[{"index":0,"delta":{"content":"stream"},"finish_reason":null}]}` + "\n\n" +
				`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
				`data: {"choices":[],"usage":` + first + `}` + "\n\n" +
				`data: {"choices":[],"usage":` + final + `}` + "\n\n" +
				"data: [DONE]\n\n")
	case protocol.OpenAIResponses:
		final := fmt.Sprintf(`{"input_tokens":%d,"output_tokens":%d,"input_tokens_details":{"cached_tokens":%d}}`, prompt, output, cached)
		return []byte(
			`event: response.created` + "\n" + `data: {"type":"response.created","response":{"id":"resp_obs","object":"response","model":"` + model + `","status":"in_progress","output":[]}}` + "\n\n" +
				`event: response.output_item.added` + "\n" + `data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_obs","status":"in_progress","role":"assistant","content":[]}}` + "\n\n" +
				`event: response.output_text.delta` + "\n" + `data: {"type":"response.output_text.delta","item_id":"msg_obs","output_index":0,"content_index":0,"delta":"obs "}` + "\n\n" +
				`event: response.output_text.delta` + "\n" + `data: {"type":"response.output_text.delta","item_id":"msg_obs","output_index":0,"content_index":0,"delta":"stream"}` + "\n\n" +
				`event: response.output_text.done` + "\n" + `data: {"type":"response.output_text.done","item_id":"msg_obs","output_index":0,"content_index":0,"text":"obs stream"}` + "\n\n" +
				`event: response.output_item.done` + "\n" + `data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_obs","status":"completed","role":"assistant","content":[{"type":"output_text","text":"obs stream","annotations":[]}]}}` + "\n\n" +
				`event: response.completed` + "\n" + `data: {"type":"response.completed","response":{"id":"resp_obs","object":"response","status":"completed","model":"` + model + `","output":[{"type":"message","id":"msg_obs","status":"completed","role":"assistant","content":[{"type":"output_text","text":"obs stream","annotations":[]}]}],"usage":` + final + `}}` + "\n\n")
	case protocol.AnthropicMessages:
		cacheWrite := int64(3)
		first := fmt.Sprintf(`{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":1}`, prompt-cached-cacheWrite, cacheWrite, cached)
		final := fmt.Sprintf(`{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":%d}`, prompt-cached-cacheWrite, cacheWrite, cached, output)
		return []byte(
			`event: message_start` + "\n" + `data: {"type":"message_start","message":{"id":"msg_obs","model":"` + model + `","role":"assistant","content":[],"usage":` + first + `}}` + "\n\n" +
				`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
				`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"obs "}}` + "\n\n" +
				`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"stream"}}` + "\n\n" +
				`event: content_block_stop` + "\n" + `data: {"type":"content_block_stop","index":0}` + "\n\n" +
				`event: message_delta` + "\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":` + final + `}` + "\n\n" +
				`event: message_stop` + "\n" + `data: {"type":"message_stop"}` + "\n\n")
	case protocol.Gemini:
		first := `{"promptTokenCount":20,"candidatesTokenCount":4}`
		final := fmt.Sprintf(`{"promptTokenCount":%d,"candidatesTokenCount":%d,"thoughtsTokenCount":2,"cachedContentTokenCount":%d}`, prompt, output-2, cached)
		return []byte(
			`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"obs "}]},"index":0}],"modelVersion":"` + model + `"}` + "\n\n" +
				`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"stream"}]},"index":0}],"modelVersion":"` + model + `"}` + "\n\n" +
				`data: {"candidates":[{"content":{"role":"model","parts":[]},"index":0}],"usageMetadata":` + first + `,"modelVersion":"` + model + `"}` + "\n\n" +
				`data: {"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"STOP","index":0}],"usageMetadata":` + final + `,"modelVersion":"` + model + `"}` + "\n\n")
	case protocol.Ollama:
		return []byte(
			`{"model":"` + model + `","created_at":"2026-01-01T00:00:00Z","message":{"role":"assistant","content":"obs "},"done":false}` + "\n" +
				`{"model":"` + model + `","created_at":"2026-01-01T00:00:00Z","message":{"role":"assistant","content":"stream"},"done":false}` + "\n" +
				fmt.Sprintf(`{"model":"%s","created_at":"2026-01-01T00:00:00Z","message":{"role":"assistant","content":""},"done":true,"done_reason":"stop","prompt_eval_count":%d,"eval_count":%d}`, model, prompt, output) + "\n")
	}
	return nil
}

func obsSummary(t *testing.T, f *protocolCoreFixture, wantLogical int64) control.UsageSummary {
	t.Helper()
	query := usageFixedQuery(time.Now().Add(-time.Hour), time.Now())
	body, err := json.Marshal(query)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(waitBudget(3 * time.Second))
	for {
		status, raw := f.Control(t, "POST", control.UsageSummaryPath, body)
		if status != http.StatusOK {
			t.Fatalf("usage summary status=%d body=%s", status, raw)
		}
		var summary control.UsageSummary
		if err := json.Unmarshal(raw, &summary); err != nil {
			t.Fatalf("usage summary: %v %s", err, raw)
		}
		logical, inflight := summary.Metrics.LogicalRequests.Value, summary.Metrics.Inflight.Value
		if logical != nil && *logical == float64(wantLogical) && inflight != nil && *inflight == 0 {
			return summary
		}
		if time.Now().After(deadline) {
			t.Fatalf("usage summary logical=%v inflight=%v want=%d", logical, inflight, wantLogical)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func obsProviderHealth(t *testing.T, f *protocolCoreFixture, provider string) control.ProviderHealth {
	t.Helper()
	status, raw := f.Control(t, "GET", "/api/v3/providers/"+provider+"/health", nil)
	if status != http.StatusOK {
		t.Fatalf("provider health status=%d body=%s", status, raw)
	}
	var report control.ProviderHealth
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("provider health: %v %s", err, raw)
	}
	return report
}

func obsWaitPrivacyRecord(t *testing.T, f *protocolCoreFixture) journal.Record {
	t.Helper()
	deadline := time.Now().Add(waitBudget(3 * time.Second))
	for {
		status, raw := f.Control(t, "GET", "/api/v3/privacy/masking/records?limit=50", nil)
		if status != http.StatusOK {
			t.Fatalf("privacy records status=%d body=%s", status, raw)
		}
		var page journal.Page
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatalf("privacy records: %v %s", err, raw)
		}
		if len(page.Records) > 0 && page.Records[0].MaskingUS != nil {
			return page.Records[0]
		}
		if time.Now().After(deadline) {
			t.Fatalf("privacy record with masking time missing: %s", raw)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
