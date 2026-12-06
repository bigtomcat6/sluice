package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"time"

	"sluice/internal/gateway"
	"sluice/internal/session"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

func newRequestLogger(stderr io.Writer) *slog.Logger {
	if stderr == nil {
		stderr = io.Discard
	}
	return slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			a.Key = "ts"
		}
		return a
	}}))
}

type requestLogKey struct{}
type requestFacts struct {
	reasoningCarry                                                                    string
	requestID, endpoint, session, turn, provider, model, decision, generation, status string
	protocol                                                                          string
	errorField                                                                        string
	queueWait                                                                         int64
	capacityWait                                                                      int64
	chatShape                                                                         *gateway.ChatShapeDiagnostic
	chatToolFrameOrder                                                                *gateway.ChatToolFrameOrderDiagnostic
	inputTransformations                                                              []string
	conversionLosses                                                                  []string
	// attemptConversionLosses is aligned with upstreamProtocols: one fixed-label
	// list per real send. It keeps a raw first send distinct from a later
	// stripped retry or alternate without retaining any payload.
	attemptConversionLosses                                           [][]string
	thinkingVerification                                              string
	elapsedDurationFallback                                           bool
	upstreamStatus, errorCode, duration, ttft, prompt, cached, output any
	// upstreamProtocols records the actual wire protocol of each real send in
	// this request, in send order. A same-target clean retry appends one extra
	// element; otherwise it is bounded by the durable attempt count.
	upstreamProtocols []string
}

func beginRequestLog(ctx context.Context, logger *slog.Logger, endpoint string) (context.Context, *requestFacts, func()) {
	if facts, ok := ctx.Value(requestLogKey{}).(*requestFacts); ok {
		if facts.endpoint == "" {
			facts.endpoint = endpoint
		}
		return ctx, facts, func() {}
	}
	facts := &requestFacts{endpoint: endpoint, status: "failed"}
	started := time.Now()
	return context.WithValue(ctx, requestLogKey{}, facts), facts, func() {
		if logger == nil {
			return
		}
		if facts.duration == nil && (facts.requestID == "" || facts.elapsedDurationFallback) {
			facts.duration = time.Since(started).Milliseconds()
		}
		args := []any{"request_id", facts.requestID, "endpoint", facts.endpoint, "session", facts.session, "turn", facts.turn, "protocol", facts.protocol, "provider", facts.provider, "upstream_model", facts.model, "decision", facts.decision, "selection_generation", facts.generation, "status", facts.status, "upstream_status", facts.upstreamStatus, "error_code", facts.errorCode, "error_field", facts.errorField, "duration_ms", facts.duration, "queue_wait_ms", facts.queueWait, "capacity_wait_ms", facts.capacityWait, "ttft_ms", facts.ttft, "prompt_tokens", facts.prompt, "cached_tokens", facts.cached, "output_tokens", facts.output}
		if shape := facts.chatShape; shape != nil {
			// Only finite structural facts are logged. Reason/field/stage are
			// fixed enum values; indices and booleans are safe numbers/state.
			args = append(args, "chat_shape_reason", shape.Reason, "chat_shape_stage", shape.Stage, "chat_shape_committed", shape.Committed, "chat_shape_choice_index", shape.ChoiceIndex, "chat_shape_tool_index", shape.ToolIndex, "chat_shape_field", shape.Field, "chat_shape_field_present", shape.FieldPresent, "chat_shape_field_null", shape.FieldNull)
		}
		if order := facts.chatToolFrameOrder; order != nil {
			args = appendChatToolFrameOrder(args, "chat_tool_frame_order_ingress_", order.Ingress)
			args = appendChatToolFrameOrder(args, "chat_tool_frame_order_egress_", order.Egress)
		}
		if len(facts.inputTransformations) > 0 {
			// Only the finite reason vocabulary is logged; transformation ids
			// and any other upstream members are never retained or emitted.
			args = append(args, "input_transformations", facts.inputTransformations)
		}
		if len(facts.conversionLosses) > 0 {
			// Only the protocol package's fixed loss vocabulary is logged; it
			// never contains a client key or value.
			args = append(args, "conversion_losses", facts.conversionLosses)
		}
		if len(facts.attemptConversionLosses) > 0 {
			// One fixed-label list per real send, aligned with
			// upstream_protocols. Empty entries are intentional: a raw first
			// send is distinct from a later stripped retry or alternate.
			args = append(args, "upstream_conversion_losses", facts.attemptConversionLosses)
		}
		if len(facts.upstreamProtocols) > 0 {
			args = append(args, "upstream_protocols", facts.upstreamProtocols)
		}
		if facts.thinkingVerification != "" {
			args = append(args, "thinking_verification", facts.thinkingVerification)
		}
		if facts.reasoningCarry != "" {
			args = append(args, "reasoning_carry", facts.reasoningCarry)
		}
		logger.Info("request", args...)
	}
}

func appendChatToolFrameOrder(args []any, prefix string, side gateway.ChatToolFrameOrderSide) []any {
	return append(args, prefix+"anomaly", side.Anomaly, prefix+"complete", side.Complete,
		prefix+"choice_index", side.ChoiceIndex, prefix+"finish_frame", side.FinishFrame, prefix+"late_frame", side.LateFrame,
		prefix+"field", side.Field, prefix+"finish_reason", side.FinishReason)
}

func (f *requestFacts) selectRequest(s *session.RequestSelection) {
	f.requestID = s.RequestID
	f.endpoint = s.Route.EndpointID
	f.session = shortSession(s.SessionHMAC)
	f.turn = s.TurnKind
	f.provider = s.Route.ProviderID
	f.model = s.Route.UpstreamModel
	f.decision = s.Decision
	f.generation = strconv.FormatInt(s.Current.Generation, 10)
}

// recordUpstreamProtocol appends one actual send's wire protocol. The list is
// per logical request and never inferred from later configuration.
func (f *requestFacts) recordUpstreamProtocol(id string) {
	if f == nil || id == "" {
		return
	}
	f.upstreamProtocols = append(f.upstreamProtocols, id)
}

// recordConversionLosses adds fixed labels once per logical request, only for
// bodies handed to transport (including failed sends).
func (f *requestFacts) recordConversionLosses(labels []string) {
	for _, label := range labels {
		if !slices.Contains(f.conversionLosses, label) {
			f.conversionLosses = append(f.conversionLosses, label)
		}
	}
}

// recordAttemptConversionLosses appends one real send's fixed loss labels and
// keeps the logical-request union for existing consumers. An empty send still
// records an entry so the list stays aligned with upstream_protocols.
func (f *requestFacts) recordAttemptConversionLosses(labels []string) {
	entry := make([]string, 0, len(labels))
	entry = append(entry, labels...)
	sort.Strings(entry)
	f.attemptConversionLosses = append(f.attemptConversionLosses, entry)
	f.recordConversionLosses(labels)
}

func shortSession(hash string) string {
	if len(hash) != 64 {
		return ""
	}
	return hash[:12]
}
func nullableLogInt(v *int64) any {
	if v == nil || *v > jsMaxSafeInteger || *v < 0 {
		return nil
	}
	return *v
}
func (f *requestFacts) complete(c store.Completion) {
	f.status = c.Status
	f.upstreamStatus = nullableLogInt(c.UpstreamStatus)
	f.duration = nullableLogInt(c.DurationMS)
	f.ttft = nullableLogInt(c.TTFTMS)
	f.prompt = nullableLogInt(c.Usage.PromptTokens)
	f.cached = nullableLogInt(c.Usage.CachedTokens)
	f.output = nullableLogInt(c.Usage.OutputTokens)
	if c.ErrorCode != nil {
		f.errorCode = *c.ErrorCode
	}
}

// beginError records one pre-send failure. A field-shaped conversion refusal
// also names its safe field; every other failure leaves error_field empty.
func (f *requestFacts) beginError(err error, code string) {
	f.errorCode = code
	if field := errorFieldOf(err); field != "" {
		f.errorField = field
	}
}

// errorFieldOf returns the safe request field carried by a field-shaped local
// refusal. Gateway conversion errors and typed thinking refusals are the only
// sources; their values come from fixed tables.
func errorFieldOf(err error) string {
	var ge *gateway.Error
	if errors.As(err, &ge) {
		return ge.SafeField()
	}
	var thinking *upstream.ThinkingUnsupportedError
	if errors.As(err, &thinking) {
		return thinking.Field
	}
	return ""
}

// Unwrap preserves ResponseController flushing/deadline support for the relay.
type requestLogWriter struct {
	http.ResponseWriter
	facts *requestFacts
}

func (w *requestLogWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *requestLogWriter) WriteHeader(status int) {
	if status >= 400 && w.facts.errorCode == nil {
		w.facts.errorCode = "inbound_rejected"
	}
	w.ResponseWriter.WriteHeader(status)
}
