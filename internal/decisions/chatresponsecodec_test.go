package decisions

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"
)

func int64Value(t *testing.T, value *int64, want int64) {
	t.Helper()
	if value == nil || *value != want {
		t.Fatalf("counter = %v, want %d", value, want)
	}
}

func TestProjectChatResponsePlainPassthrough(t *testing.T) {
	body := `{
		"id":"chat_1","object":"chat.completion","model":"wire",
		"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},
			"finish_reason":"stop"}],
		"usage":{"prompt_tokens":7,"completion_tokens":3,
			"prompt_tokens_details":{"cached_tokens":2},
			"completion_tokens_details":{"` + "reasoning_tokens" + `":1}}
	}`
	projection, err := ProjectChatResponse(false, "", []byte(body))
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	if !projection.Unchanged || projection.Rewritten != nil {
		t.Fatalf("output = unchanged %v, rewritten %q", projection.Unchanged, projection.Rewritten)
	}
	facts := projection.Facts
	if facts.Model != (ChatModelFact{State: ChatModelDeclared, Model: "wire"}) {
		t.Fatalf("model = %+v", facts.Model)
	}
	if !facts.Usage.Present || facts.Usage.Null || facts.Usage.State != ChatUsageComplete {
		t.Fatalf("usage = %+v", facts.Usage)
	}
	int64Value(t, facts.Usage.Input, 7)
	int64Value(t, facts.Usage.Output, 3)
	int64Value(t, facts.Usage.CachedRead, 2)
	int64Value(t, facts.Usage.Reasoning, 1)
	if facts.Finish == nil || facts.Finish.Choice != 0 || facts.Finish.Value != "stop" ||
		facts.Finish.Class != ChatFinishStop {
		t.Fatalf("finish = %+v", facts.Finish)
	}
	if facts.Choice == nil || *facts.Choice != 0 || facts.Answer.Branch == nil || *facts.Answer.Branch != 0 {
		t.Fatalf("choice = %v, branch = %v", facts.Choice, facts.Answer.Branch)
	}
	if facts.Answer.Kind != ChatAnswerText || !facts.Answer.Text {
		t.Fatalf("answer = %+v", facts.Answer)
	}
	if !facts.Semantic.Content || facts.Semantic.Reasoning || facts.Semantic.Tool || facts.Semantic.Refusal {
		t.Fatalf("semantic = %+v", facts.Semantic)
	}
	if len(facts.Occurrences) != 1 {
		t.Fatalf("occurrences = %+v", facts.Occurrences)
	}
	occurrence := facts.Occurrences[0]
	if occurrence.ID != 0 || occurrence.Kind != ChatOccurrenceText ||
		occurrence.Field != ChatOccurrenceFieldContent || occurrence.FieldName != "content" ||
		occurrence.Container != ChatContainerMessage || occurrence.Choice != 0 ||
		occurrence.Tool != nil || occurrence.Call != nil || occurrence.Value != "hello" {
		t.Fatalf("occurrence = %+v", occurrence)
	}
}

func TestProjectChatResponseRewrittenParts(t *testing.T) {
	body := `{"choices":[{"index":0,"message":{"role":"assistant",
		"content":[{"type":"thinking","thinking":"plan"},
			{"type":"text","text":"answer"}]},"finish_reason":"stop"}]}`
	projection, err := ProjectChatResponse(false, "", []byte(body))
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	if projection.Unchanged || len(projection.Rewritten) == 0 {
		t.Fatalf("output = unchanged %v, rewritten %q", projection.Unchanged, projection.Rewritten)
	}
	if !json.Valid(projection.Rewritten) {
		t.Fatalf("rewritten output is not JSON: %s", projection.Rewritten)
	}
	for _, want := range []string{`"reasoning_content":"plan"`, `"content":"answer"`} {
		if !bytes.Contains(projection.Rewritten, []byte(want)) {
			t.Fatalf("rewritten output missing %s: %s", want, projection.Rewritten)
		}
	}
	if bytes.Contains(projection.Rewritten, []byte(`"thinking"`)) {
		t.Fatalf("normalization kept the content-part shape: %s", projection.Rewritten)
	}
	if len(projection.Facts.Occurrences) != 2 {
		t.Fatalf("occurrences = %+v", projection.Facts.Occurrences)
	}
	if projection.Facts.Occurrences[0].Kind != ChatOccurrenceText ||
		projection.Facts.Occurrences[1].Kind != ChatOccurrenceThinking ||
		projection.Facts.Occurrences[1].FieldName != "reasoning_content" ||
		projection.Facts.Occurrences[1].Value != "plan" {
		t.Fatalf("occurrences = %+v", projection.Facts.Occurrences)
	}
}

func TestProjectChatResponseStreamFacts(t *testing.T) {
	frame := `{"id":"chunk","object":"chat.completion.chunk","model":"wire",
		"choices":[{"index":0,"delta":{"tool_calls":[{"index":2,"id":"call_a",
			"type":"function","function":{"name":"lookup",
				"arguments":"{\"city\":\"A\"}"}}]},"finish_reason":null}]}`
	projection, err := ProjectChatResponse(true, "", []byte(frame))
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	facts := projection.Facts
	if !projection.Unchanged {
		t.Fatalf("stream frame was rewritten: %q", projection.Rewritten)
	}
	if facts.Answer.Kind != ChatAnswerTool || facts.Answer.Branch == nil || *facts.Answer.Branch != 0 {
		t.Fatalf("answer = %+v", facts.Answer)
	}
	if facts.ToolOrder.Finish != ChatFinishAbsent || facts.ToolOrder.ToolField != ChatToolOrderFieldID {
		t.Fatalf("tool order = %+v", facts.ToolOrder)
	}
	if len(facts.Occurrences) != 1 {
		t.Fatalf("occurrences = %+v", facts.Occurrences)
	}
	occurrence := facts.Occurrences[0]
	if occurrence.Kind != ChatOccurrenceToolArguments ||
		occurrence.Field != ChatOccurrenceFieldToolArguments ||
		occurrence.FieldName != "arguments" || occurrence.Container != ChatContainerDelta ||
		occurrence.Tool == nil || *occurrence.Tool != 2 ||
		occurrence.Call == nil || *occurrence.Call != 0 ||
		occurrence.Value != `{"city":"A"}` {
		t.Fatalf("occurrence = %+v", occurrence)
	}
}

func TestChatResponseStreamPreservesToolIdentity(t *testing.T) {
	stream, err := NewChatResponseStream("")
	if err != nil {
		t.Fatalf("new stream: %v", err)
	}
	defer stream.Close()

	first := []byte(`{"id":"chunk","choices":[{"index":0,"delta":{"tool_calls":[
		{"index":0,"id":"a","type":"function",
		 "function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":null}]}`)
	projection, err := stream.Project(first)
	if err != nil {
		t.Fatalf("first frame: %v", err)
	}
	if projection.Facts.Answer.Kind != ChatAnswerTool {
		t.Fatalf("first answer = %+v", projection.Facts.Answer)
	}

	changed := []byte(`{"id":"chunk","choices":[{"index":0,"delta":{"tool_calls":[
		{"index":0,"id":"b","type":"function",
		 "function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":null}]}`)
	_, err = stream.Project(changed)
	var failure *ChatCodecError
	if !errors.As(err, &failure) || failure.Issue != ChatCodecShape || failure.Shape == nil {
		t.Fatalf("changed identity = %v", err)
	}
	if failure.Shape.Issue != ChatShapeToolIdentityIDConflict ||
		failure.Shape.ToolIndex == nil || *failure.Shape.ToolIndex != 0 {
		t.Fatalf("changed identity shape = %+v", failure.Shape)
	}

	if _, err := stream.Project(first); err != nil {
		t.Fatalf("repeated identity: %v", err)
	}

	stream.Close()
	if _, err := stream.Project(first); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("closed stream = %v", err)
	}
}

func TestNewChatResponseStreamBounds(t *testing.T) {
	if _, err := NewChatResponseStream(strings.Repeat("x", ChatResponseMaxReasoningFieldBytes+1)); !errors.Is(err, ErrChatResponseTooLarge) {
		t.Fatalf("oversized reasoning field = %v", err)
	}
}

func TestChatResponseStreamCopiesShareClosureAndFreeOnce(t *testing.T) {
	stream, err := NewChatResponseStream("")
	if err != nil {
		t.Fatalf("new stream: %v", err)
	}
	previousFree := chatResponseStreamFree
	var releases atomic.Int32
	chatResponseStreamFree = func(handle unsafe.Pointer) {
		releases.Add(1)
		previousFree(handle)
	}
	t.Cleanup(func() { chatResponseStreamFree = previousFree })
	t.Cleanup(stream.Close)

	copied := *stream
	frame := []byte(`{"choices":[{"index":0,"delta":{"content":"x"}}]}`)
	if _, err := copied.Project(frame); err != nil {
		t.Fatalf("copied stream project: %v", err)
	}

	copied.Close()
	if got := releases.Load(); got != 1 {
		t.Fatalf("releases after copied close = %d, want 1", got)
	}
	if _, err := stream.Project(frame); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("original after copied close = %v", err)
	}
	if _, err := stream.Project(make([]byte, ChatResponseMaxStreamBytes+1)); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("closed stream with oversized frame = %v", err)
	}

	copied.Close()
	stream.Close()
	if got := releases.Load(); got != 1 {
		t.Fatalf("releases after repeated close = %d, want 1", got)
	}
	if _, err := copied.Project(frame); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("copied after close = %v", err)
	}
}

func TestChatResponseStreamCopiesProjectAndCloseConcurrently(t *testing.T) {
	stream, err := NewChatResponseStream("")
	if err != nil {
		t.Fatalf("new stream: %v", err)
	}
	previousFree := chatResponseStreamFree
	var releases atomic.Int32
	chatResponseStreamFree = func(handle unsafe.Pointer) {
		releases.Add(1)
		previousFree(handle)
	}
	t.Cleanup(func() { chatResponseStreamFree = previousFree })
	t.Cleanup(stream.Close)

	copied := *stream
	frame := []byte(`{"choices":[{"index":0,"delta":{"content":"x"}}]}`)
	var wg sync.WaitGroup
	failures := make(chan error, 1)
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 64 {
			if _, err := copied.Project(frame); err != nil && !errors.Is(err, ErrInvalidArgument) {
				failures <- err
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		stream.Close()
	}()
	wg.Wait()
	close(failures)
	for err := range failures {
		t.Fatalf("concurrent project: %v", err)
	}
	if got := releases.Load(); got != 1 {
		t.Fatalf("releases after concurrent close = %d, want 1", got)
	}
	if _, err := stream.Project(frame); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("original after concurrent close = %v", err)
	}
	if _, err := copied.Project(frame); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("copied after concurrent close = %v", err)
	}
}

func TestChatResponseStreamZeroAndNilAreInert(t *testing.T) {
	var zero ChatResponseStream
	zero.Close()
	if _, err := zero.Project(nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("zero value project = %v", err)
	}

	var typedNil *ChatResponseStream
	typedNil.Close()
	if _, err := typedNil.Project(nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("nil project = %v", err)
	}
}

func TestProjectChatResponseUsageOnlyFrame(t *testing.T) {
	frame := `{"id":"chunk","model":"wire","choices":[],
		"usage":{"prompt_tokens":1,"completion_tokens":2}}`
	projection, err := ProjectChatResponse(true, "", []byte(frame))
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	facts := projection.Facts
	if !facts.UsageOnly || facts.Choice != nil || facts.Answer.Branch != nil {
		t.Fatalf("facts = %+v", facts)
	}
	if len(facts.Occurrences) != 0 {
		t.Fatalf("occurrences = %+v", facts.Occurrences)
	}
	if facts.Usage.State != ChatUsagePartial {
		t.Fatalf("usage state = %d", facts.Usage.State)
	}
	int64Value(t, facts.Usage.Input, 1)
	int64Value(t, facts.Usage.Output, 2)
}

func TestProjectChatResponseShapeDiagnostics(t *testing.T) {
	projection, err := ProjectChatResponse(false, "", []byte(`{"choices":`))
	if projection.Unchanged || projection.Rewritten != nil {
		t.Fatalf("malformed projection returned output: %+v", projection)
	}
	var failure *ChatCodecError
	if !errors.As(err, &failure) || failure.Issue != ChatCodecShape || failure.Shape == nil {
		t.Fatalf("malformed error = %v", err)
	}
	if failure.Shape.Issue != ChatShapeInvalidJSON || failure.Shape.Field != "" {
		t.Fatalf("shape = %+v", failure.Shape)
	}

	body := `{"choices":[{"index":0,"message":{"role":"assistant",
		"content":[{"type":"image"}]},"finish_reason":"stop"}]}`
	_, err = ProjectChatResponse(false, "", []byte(body))
	if !errors.As(err, &failure) || failure.Issue != ChatCodecShape || failure.Shape == nil {
		t.Fatalf("content error = %v", err)
	}
	if failure.Shape.Issue != ChatShapeContentInvalid ||
		failure.Shape.Content != ChatContentUnsupportedPartType ||
		failure.Shape.Field != "content" || !failure.Shape.FieldPresent {
		t.Fatalf("content shape = %+v", failure.Shape)
	}
}

func TestProjectChatResponseReasoningCollision(t *testing.T) {
	body := `{"model":"wire-model","choices":[{"index":0,"message":{"role":"assistant",
		"content":"x","thinking":"a","reasoning_content":"b"},"finish_reason":"stop"}]}`
	_, err := ProjectChatResponse(false, "thinking", []byte(body))
	var failure *ChatCodecError
	if !errors.As(err, &failure) || failure.Issue != ChatCodecReasoningCollision {
		t.Fatalf("collision error = %v", err)
	}
	if failure.Shape != nil || !strings.Contains(failure.Detail, "collided") {
		t.Fatalf("collision detail = %+v", failure)
	}
	if failure.Model.State != ChatModelDeclared || failure.Model.Model != "wire-model" {
		t.Fatalf("collision model = %+v", failure.Model)
	}
}

func TestProjectChatResponseBounds(t *testing.T) {
	if _, err := ProjectChatResponse(false, "", make([]byte, ChatResponseMaxBodyBytes+1)); !errors.Is(err, ErrChatResponseTooLarge) {
		t.Fatalf("oversized body = %v", err)
	}
	if _, err := ProjectChatResponse(true, "", make([]byte, ChatResponseMaxStreamBytes+1)); !errors.Is(err, ErrChatResponseTooLarge) {
		t.Fatalf("oversized stream frame = %v", err)
	}
	if _, err := ProjectChatResponse(false, strings.Repeat("x", ChatResponseMaxReasoningFieldBytes+1), []byte(`{}`)); !errors.Is(err, ErrChatResponseTooLarge) {
		t.Fatalf("oversized reasoning field = %v", err)
	}
}

// chatEmptyEnvelope builds a valid, empty projection envelope. It is a parser
// fixture only; production envelopes always come from Rust.
func chatSourceScopeBytes() []byte {
	return make([]byte, len(ChatSourceScope{}))
}

func chatEmptyEnvelope() []byte {
	blob := make([]byte, chatResponseHeaderBytes+len(chatSourceScopeBytes()))
	binary.LittleEndian.PutUint32(blob[0:4], ChatResponseFormatVersion)
	binary.LittleEndian.PutUint32(blob[4:8], chatResponseFlagOutputUnchanged)
	binary.LittleEndian.PutUint32(blob[12:16], uint32(len(chatSourceScopeBytes())))
	binary.LittleEndian.PutUint32(blob[20:24], 0)
	binary.LittleEndian.PutUint32(blob[52:56], uint32(len(chatSourceScopeBytes())))
	blob[24] = chatResponseModelAbsent
	blob[26] = chatResponseAnswerNone
	blob[80] = chatResponseUsageMissing
	return blob
}

func TestParseChatResponseEmptyEnvelope(t *testing.T) {
	projection, err := parseChatResponseProjection(chatEmptyEnvelope())
	if err != nil {
		t.Fatalf("parse empty envelope: %v", err)
	}
	if !projection.Unchanged || projection.Rewritten != nil {
		t.Fatalf("output = %+v", projection)
	}
	if projection.Facts.Model.State != ChatModelAbsent ||
		projection.Facts.Usage.Present ||
		len(projection.Facts.Occurrences) != 0 {
		t.Fatalf("facts = %+v", projection.Facts)
	}
}

func TestParseChatResponseEnvelopeRejectsMalformed(t *testing.T) {
	valid := chatEmptyEnvelope()

	future := append([]byte(nil), valid...)
	binary.LittleEndian.PutUint32(future[0:4], ChatResponseFormatVersion+1)
	if _, err := parseChatResponseProjection(future); !chatCodecIssueIs(err, ChatCodecVersion) {
		t.Fatalf("future version = %v", err)
	}

	// Version 1 carried a different source binding. A stale archive must be
	// rejected by the envelope format check, not read under the version 2
	// layout.
	old := append([]byte(nil), valid...)
	binary.LittleEndian.PutUint32(old[0:4], 1)
	if _, err := parseChatResponseProjection(old); !chatCodecIssueIs(err, ChatCodecVersion) {
		t.Fatalf("old version = %v", err)
	}

	if _, err := parseChatResponseProjection(valid[:chatResponseHeaderBytes-1]); !chatCodecIssueIs(err, ChatCodecMalformed) {
		t.Fatalf("truncated header = %v", err)
	}

	unknownFlags := append([]byte(nil), valid...)
	binary.LittleEndian.PutUint32(unknownFlags[4:8], 8)
	if _, err := parseChatResponseProjection(unknownFlags); !chatCodecIssueIs(err, ChatCodecMalformed) {
		t.Fatalf("unknown flags = %v", err)
	}

	reserved := append([]byte(nil), valid...)
	reserved[35] = 1
	if _, err := parseChatResponseProjection(reserved); !chatCodecIssueIs(err, ChatCodecMalformed) {
		t.Fatalf("reserved header = %v", err)
	}

	tooMany := append([]byte(nil), valid...)
	binary.LittleEndian.PutUint32(tooMany[8:12], ChatResponseMaxOccurrences+1)
	if _, err := parseChatResponseProjection(tooMany); !errors.Is(err, ErrChatResponseTooLarge) {
		t.Fatalf("occurrence bound = %v", err)
	}

	oversizedStrings := append([]byte(nil), valid...)
	binary.LittleEndian.PutUint32(oversizedStrings[12:16], ChatResponseMaxRetainedBytes+1)
	if _, err := parseChatResponseProjection(oversizedStrings); !errors.Is(err, ErrChatResponseTooLarge) {
		t.Fatalf("retained bound = %v", err)
	}

	absentChoice := append([]byte(nil), valid...)
	binary.LittleEndian.PutUint64(absentChoice[56:64], 1)
	if _, err := parseChatResponseProjection(absentChoice); !chatCodecIssueIs(err, ChatCodecMalformed) {
		t.Fatalf("absent choice = %v", err)
	}

	finishClass := append([]byte(nil), valid...)
	finishClass[30] = chatResponseFinishStop
	if _, err := parseChatResponseProjection(finishClass); !chatCodecIssueIs(err, ChatCodecMalformed) {
		t.Fatalf("absent finish = %v", err)
	}

	errorStatus := append([]byte(nil), valid...)
	errorStatus[120] = 1
	errorStatus[123] = 1
	if _, err := parseChatResponseProjection(errorStatus); !chatCodecIssueIs(err, ChatCodecMalformed) {
		t.Fatalf("error status without object = %v", err)
	}

	usage := append([]byte(nil), valid...)
	usage[80] = 1
	usage[83] = chatResponseUsageInput
	binary.LittleEndian.PutUint64(usage[88:96], math.MaxInt64+1)
	if _, err := parseChatResponseProjection(usage); !chatCodecIssueIs(err, ChatCodecMalformed) {
		t.Fatalf("usage counter = %v", err)
	}

	absentUsage := append([]byte(nil), valid...)
	absentUsage[83] = chatResponseUsageInput
	binary.LittleEndian.PutUint64(absentUsage[88:96], 1)
	if _, err := parseChatResponseProjection(absentUsage); !chatCodecIssueIs(err, ChatCodecMalformed) {
		t.Fatalf("absent usage counters = %v", err)
	}

	absentStatus := append([]byte(nil), valid...)
	binary.LittleEndian.PutUint16(absentStatus[124:126], 1)
	if _, err := parseChatResponseProjection(absentStatus); !chatCodecIssueIs(err, ChatCodecMalformed) {
		t.Fatalf("absent error status = %v", err)
	}

	unchangedWithPayload := append([]byte(nil), valid...)
	binary.LittleEndian.PutUint32(unchangedWithPayload[16:20], 1)
	unchangedWithPayload = append(unchangedWithPayload, 'x')
	if _, err := parseChatResponseProjection(unchangedWithPayload); !chatCodecIssueIs(err, ChatCodecMalformed) {
		t.Fatalf("unchanged with payload = %v", err)
	}

	changedWithoutPayload := append([]byte(nil), valid...)
	binary.LittleEndian.PutUint32(changedWithoutPayload[4:8], 0)
	if _, err := parseChatResponseProjection(changedWithoutPayload); !chatCodecIssueIs(err, ChatCodecMalformed) {
		t.Fatalf("changed without payload = %v", err)
	}
}

func chatOccurrenceEnvelope(kind, field, container uint8, strings []byte) []byte {
	scope := chatSourceScopeBytes()
	stringsStart := chatResponseHeaderBytes + chatResponseOccurrenceBytes
	blob := make([]byte, stringsStart+len(scope)+len(strings))
	binary.LittleEndian.PutUint32(blob[0:4], ChatResponseFormatVersion)
	binary.LittleEndian.PutUint32(blob[4:8], chatResponseFlagOutputUnchanged)
	binary.LittleEndian.PutUint32(blob[8:12], 1)
	binary.LittleEndian.PutUint32(blob[12:16], uint32(len(scope)+len(strings)))
	binary.LittleEndian.PutUint32(blob[20:24], 0)
	binary.LittleEndian.PutUint32(blob[52:56], uint32(len(scope)))
	blob[24] = chatResponseModelAbsent
	blob[26] = chatResponseAnswerNone
	blob[80] = chatResponseUsageMissing
	record := blob[chatResponseHeaderBytes:stringsStart]
	record[4] = kind
	record[5] = field
	record[6] = container
	binary.LittleEndian.PutUint32(record[8:12], uint32(len(scope)))
	binary.LittleEndian.PutUint32(record[12:16], 1)
	binary.LittleEndian.PutUint32(record[16:20], uint32(len(scope)))
	binary.LittleEndian.PutUint32(record[20:24], 1)
	copy(blob[stringsStart:], scope)
	copy(blob[stringsStart+len(scope):], strings)
	return blob
}

func TestParseChatResponseEnvelopeRejectsOverlappingAndInvalidUTF8(t *testing.T) {
	overlap := chatOccurrenceEnvelope(
		chatResponseOccurrenceText,
		chatResponseOccurrenceFieldContent,
		chatResponseContainerMessage,
		[]byte("a"),
	)
	if _, err := parseChatResponseProjection(overlap); !chatCodecIssueIs(err, ChatCodecMalformed) {
		t.Fatalf("overlapping strings = %v", err)
	}

	invalid := chatOccurrenceEnvelope(
		chatResponseOccurrenceText,
		chatResponseOccurrenceFieldContent,
		chatResponseContainerMessage,
		[]byte{0xff},
	)
	if _, err := parseChatResponseProjection(invalid); !chatCodecIssueIs(err, ChatCodecMalformed) {
		t.Fatalf("non-UTF-8 string = %v", err)
	}

	idMismatch := chatOccurrenceEnvelope(
		chatResponseOccurrenceText,
		chatResponseOccurrenceFieldContent,
		chatResponseContainerMessage,
		[]byte("ab"),
	)
	binary.LittleEndian.PutUint32(idMismatch[chatResponseHeaderBytes:chatResponseHeaderBytes+4], 1)
	if _, err := parseChatResponseProjection(idMismatch); !chatCodecIssueIs(err, ChatCodecMalformed) {
		t.Fatalf("occurrence id = %v", err)
	}
}

func chatCodecIssueIs(err error, want ChatCodecIssue) bool {
	var failure *ChatCodecError
	return errors.As(err, &failure) && failure.Issue == want
}

func TestChatResponseFormatVersionIsVerified(t *testing.T) {
	if err := Verify(); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if got := ChatResponseFormat(); got != ChatResponseFormatVersion {
		t.Fatalf("format = %d", got)
	}
	err := verifyChatResponseFormat(ChatResponseFormatVersion + 1)
	if err == nil || !strings.Contains(err.Error(), "chat response format mismatch") ||
		!strings.Contains(err.Error(), "rebuild") {
		t.Fatalf("version error = %v", err)
	}
	// A linked archive built before the source-scope layout changed reports 1.
	if err := verifyChatResponseFormat(1); err == nil {
		t.Fatal("version 1 archive was accepted under the version 2 layout")
	}
}

func TestChatResponseShapeIssueVocabulary(t *testing.T) {
	if ChatShapeInvalidUTF8 != 1 || ChatShapeToolIdentityBudget != 27 {
		t.Fatalf("shape range = %d..%d", ChatShapeInvalidUTF8, ChatShapeToolIdentityBudget)
	}
	if ChatContentNotArray != 1 || ChatContentReasoningConflict != 18 {
		t.Fatalf("content range = %d..%d", ChatContentNotArray, ChatContentReasoningConflict)
	}
	if got := ChatShapeToolIdentityBudget.String(); got != "tool_identity_budget" {
		t.Fatalf("budget reason = %q", got)
	}
	if got := ChatContentUnsupportedPartType.String(); got != "unsupported_part_type" {
		t.Fatalf("part detail = %q", got)
	}
}
