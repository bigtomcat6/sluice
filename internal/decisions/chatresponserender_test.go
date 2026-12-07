package decisions

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func chatRenderImage(facts ChatFacts) []ChatOccurrence {
	image := make([]ChatOccurrence, len(facts.Occurrences))
	copy(image, facts.Occurrences)
	return image
}

func chatRenderOccurrence(t *testing.T, facts ChatFacts, field ChatOccurrenceField) int {
	t.Helper()
	for index := range facts.Occurrences {
		if facts.Occurrences[index].Field == field {
			return index
		}
	}
	t.Fatalf("missing occurrence %v in %+v", field, facts.Occurrences)
	return -1
}

func requireChatRenderError(t *testing.T, err error, issue ChatRenderIssue, id *uint32) {
	t.Helper()
	var failure *ChatRenderError
	if !errors.As(err, &failure) {
		t.Fatalf("error = %v, want typed render error", err)
	}
	if failure.Issue != issue {
		t.Fatalf("issue = %v, want %v", failure.Issue, issue)
	}
	switch {
	case id == nil && failure.ID != nil:
		t.Fatalf("id = %d, want none", *failure.ID)
	case id != nil && failure.ID == nil:
		t.Fatalf("id = none, want %d", *id)
	case id != nil && *failure.ID != *id:
		t.Fatalf("id = %d, want %d", *failure.ID, *id)
	}
}

func TestRenderChatResponseRendersEditedBody(t *testing.T) {
	body := []byte(`{"id":"chat_1","object":"chat.completion","model":"wire","extra":9007199254740993,"choices":[{"index":0,"message":{"role":"assistant","content":"mask-a","reasoning_content":"mask-b"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3}}`)
	projection, err := ProjectChatResponse(false, "", body)
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	if !projection.Unchanged {
		t.Fatalf("unexpected projection rewrite: %q", projection.Rewritten)
	}
	image := chatRenderImage(projection.Facts)
	content := chatRenderOccurrence(t, projection.Facts, ChatOccurrenceFieldContent)
	reasoning := chatRenderOccurrence(t, projection.Facts, ChatOccurrenceFieldReasoning)
	image[content].Value = "answer <&> \"quoted\" 中文"
	image[reasoning].Value = "plan\n carefully"

	rendered, err := RenderChatResponse(false, "", body, image)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if rendered.Unchanged || len(rendered.Body) == 0 || rendered.Frames != nil {
		t.Fatalf("rendered = unchanged %v body %d frames %d", rendered.Unchanged, len(rendered.Body), len(rendered.Frames))
	}
	if !json.Valid(rendered.Body) {
		t.Fatalf("rendered body is not JSON: %s", rendered.Body)
	}
	var decoded struct {
		Extra   json.Number `json:"extra"`
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				Reasoning string `json:"reasoning_content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rendered.Body, &decoded); err != nil {
		t.Fatalf("decode rendered body: %v", err)
	}
	if decoded.Choices[0].Message.Content != "answer <&> \"quoted\" 中文" {
		t.Fatalf("content = %q", decoded.Choices[0].Message.Content)
	}
	if decoded.Choices[0].Message.Reasoning != "plan\n carefully" {
		t.Fatalf("reasoning = %q", decoded.Choices[0].Message.Reasoning)
	}
	if decoded.Extra.String() != "9007199254740993" {
		t.Fatalf("raw number = %s", decoded.Extra)
	}
	if !bytes.Contains(rendered.Body, []byte(`"content":"answer \u003c\u0026\u003e \"quoted\" 中文"`)) {
		t.Fatalf("rendered body does not use the legacy escaping: %s", rendered.Body)
	}

	normalized := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"thinking","thinking":"plan"},{"type":"text","text":"answer"}]},"finish_reason":"stop"}]}`)
	projection, err = ProjectChatResponse(false, "", normalized)
	if err != nil {
		t.Fatalf("project normalized: %v", err)
	}
	if projection.Unchanged {
		t.Fatalf("normalized body was not rewritten: %q", projection.Rewritten)
	}
	image = chatRenderImage(projection.Facts)
	content = chatRenderOccurrence(t, projection.Facts, ChatOccurrenceFieldContent)
	image[content].Value = "restored"
	rendered, err = RenderChatResponse(false, "", normalized, image)
	if err != nil {
		t.Fatalf("render normalized: %v", err)
	}
	if rendered.Unchanged || !bytes.Contains(rendered.Body, []byte(`"content":"restored"`)) {
		t.Fatalf("normalized render = %+v", rendered)
	}
	if bytes.Contains(rendered.Body, []byte(`"thinking"`)) {
		t.Fatalf("normalized render kept content parts: %s", rendered.Body)
	}
}

func TestRenderChatResponseUnchangedForwardsProjectionOutput(t *testing.T) {
	plain := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"same"},"finish_reason":"stop"}]}`)
	projection, err := ProjectChatResponse(false, "", plain)
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	rendered, err := RenderChatResponse(false, "", plain, chatRenderImage(projection.Facts))
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !rendered.Unchanged || rendered.Body != nil || rendered.Frames != nil {
		t.Fatalf("rendered = %+v", rendered)
	}

	normalized := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"thinking","thinking":"plan"},{"type":"text","text":"answer"}]},"finish_reason":"stop"}]}`)
	projection, err = ProjectChatResponse(false, "", normalized)
	if err != nil {
		t.Fatalf("project normalized: %v", err)
	}
	if projection.Unchanged || len(projection.Rewritten) == 0 {
		t.Fatalf("normalized projection = unchanged %v rewritten %q", projection.Unchanged, projection.Rewritten)
	}
	rendered, err = RenderChatResponse(false, "", normalized, chatRenderImage(projection.Facts))
	if err != nil {
		t.Fatalf("render normalized: %v", err)
	}
	if !rendered.Unchanged {
		t.Fatalf("unchanged image = %+v", rendered)
	}
	if !bytes.Contains(projection.Rewritten, []byte(`"reasoning_content":"plan"`)) {
		t.Fatalf("projection rewrite = %s", projection.Rewritten)
	}
}

func TestRenderChatResponseStreamFrames(t *testing.T) {
	frame := []byte(`{"id":"chunk","model":"wire","choices":[{"index":0,"delta":{"content":"mask"},"finish_reason":null}]}`)
	projection, err := ProjectChatResponse(true, "", frame)
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	image := chatRenderImage(projection.Facts)
	content := chatRenderOccurrence(t, projection.Facts, ChatOccurrenceFieldContent)
	image[content].Value = "restored <&>"
	rendered, err := RenderChatResponse(true, "", frame, image)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if rendered.Unchanged || rendered.Body != nil || len(rendered.Frames) != 1 {
		t.Fatalf("rendered = %+v", rendered)
	}
	if !json.Valid(rendered.Frames[0]) {
		t.Fatalf("frame is not JSON: %s", rendered.Frames[0])
	}
	if !bytes.Contains(rendered.Frames[0], []byte(`"content":"restored \u003c\u0026\u003e"`)) {
		t.Fatalf("frame = %s", rendered.Frames[0])
	}
	if !bytes.Contains(rendered.Frames[0], []byte(`"id":"chunk"`)) {
		t.Fatalf("frame lost the source envelope: %s", rendered.Frames[0])
	}

	unchanged, err := RenderChatResponse(true, "", frame, chatRenderImage(projection.Facts))
	if err != nil {
		t.Fatalf("unchanged render: %v", err)
	}
	if !unchanged.Unchanged || unchanged.Frames != nil {
		t.Fatalf("unchanged frame = %+v", unchanged)
	}

	stateful, err := NewChatResponseStream("")
	if err != nil {
		t.Fatalf("new stream: %v", err)
	}
	defer stateful.Close()
	first := []byte(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":null}]}`)
	if _, err := stateful.Project(first); err != nil {
		t.Fatalf("first stateful frame: %v", err)
	}
	second := []byte(`{"id":"chunk","choices":[{"index":0,"delta":{"content":"mask"},"finish_reason":null}]}`)
	projection, err = stateful.Project(second)
	if err != nil {
		t.Fatalf("second stateful frame: %v", err)
	}
	image = chatRenderImage(projection.Facts)
	content = chatRenderOccurrence(t, projection.Facts, ChatOccurrenceFieldContent)
	image[content].Value = "restored after identity"
	rendered, err = RenderChatResponse(true, "", second, image)
	if err != nil {
		t.Fatalf("render stateful frame: %v", err)
	}
	if len(rendered.Frames) != 1 || !bytes.Contains(rendered.Frames[0], []byte(`"content":"restored after identity"`)) {
		t.Fatalf("stateful frame = %+v", rendered)
	}

	toolFrame := []byte(`{"id":"chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"lookup","arguments":"mask"}}]},"finish_reason":null}]}`)
	projection, err = ProjectChatResponse(true, "", toolFrame)
	if err != nil {
		t.Fatalf("project tool frame: %v", err)
	}
	image = chatRenderImage(projection.Facts)
	arguments := chatRenderOccurrence(t, projection.Facts, ChatOccurrenceFieldToolArguments)
	image[arguments].Value = `{"city":"A"}`
	rendered, err = RenderChatResponse(true, "", toolFrame, image)
	if err != nil {
		t.Fatalf("render tool frame: %v", err)
	}
	if len(rendered.Frames) != 1 || !bytes.Contains(rendered.Frames[0], []byte(`"arguments":"{\"city\":\"A\"}"`)) {
		t.Fatalf("tool frame = %+v", rendered)
	}
	if !bytes.Contains(rendered.Frames[0], []byte(`"id":"call_a"`)) {
		t.Fatalf("tool frame lost the source identity: %s", rendered.Frames[0])
	}
}

func TestRenderChatResponseRejectsForeignSourceImage(t *testing.T) {
	bodyA := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"a"},"finish_reason":"stop"}]}`)
	bodyB := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"b"},"finish_reason":"stop"}]}`)
	projectionA, err := ProjectChatResponse(false, "", bodyA)
	if err != nil {
		t.Fatalf("project A: %v", err)
	}
	projectionB, err := ProjectChatResponse(false, "", bodyB)
	if err != nil {
		t.Fatalf("project B: %v", err)
	}
	if projectionA.Source == projectionB.Source {
		t.Fatal("different sources produced the same scope")
	}
	image := chatRenderImage(projectionB.Facts)
	if len(image) == 0 || image[0].Source != projectionB.Source {
		t.Fatalf("projected occurrence did not carry the source scope: %+v", image)
	}
	_, err = RenderChatResponse(false, "", bodyA, image)
	requireChatRenderError(t, err, ChatRenderInvalidBase, nil)

	// Identical values and slots are still not a binding when the source bytes
	// differ.
	spacedA := []byte(`{ "choices":[{"index":0,"message":{"role":"assistant","content":"a"},"finish_reason":"stop"}] }`)
	projectionSpaced, err := ProjectChatResponse(false, "", spacedA)
	if err != nil {
		t.Fatalf("project spaced A: %v", err)
	}
	_, err = RenderChatResponse(false, "", bodyA, chatRenderImage(projectionSpaced.Facts))
	requireChatRenderError(t, err, ChatRenderInvalidBase, nil)

	// A mixed image is a stale patch-specific edit, not a source binding.
	mixedBody := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"a","reasoning_content":"r"},"finish_reason":"stop"}]}`)
	mixedProjection, err := ProjectChatResponse(false, "", mixedBody)
	if err != nil {
		t.Fatalf("project mixed: %v", err)
	}
	mixed := chatRenderImage(mixedProjection.Facts)
	if len(mixed) != 2 {
		t.Fatalf("mixed occurrences = %+v", mixed)
	}
	mixed[1].Source = ChatSourceScope{}
	_, err = RenderChatResponse(false, "", mixedBody, mixed)
	id := uint32(1)
	requireChatRenderError(t, err, ChatRenderStaleID, &id)
}

func TestRenderChatResponseRejectsEditIDMismatches(t *testing.T) {
	body := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"a","reasoning_content":"b"},"finish_reason":"stop"}]}`)
	projection, err := ProjectChatResponse(false, "", body)
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	image := chatRenderImage(projection.Facts)
	if len(image) != 2 {
		t.Fatalf("occurrences = %+v", image)
	}

	foreign := chatRenderImage(projection.Facts)
	foreign[0].ID = 2
	_, err = RenderChatResponse(false, "", body, foreign)
	id := uint32(2)
	requireChatRenderError(t, err, ChatRenderForeignID, &id)

	duplicate := chatRenderImage(projection.Facts)
	duplicate[1].ID = 0
	_, err = RenderChatResponse(false, "", body, duplicate)
	id = 0
	requireChatRenderError(t, err, ChatRenderDuplicateID, &id)

	stale := chatRenderImage(projection.Facts)
	stale[1].FieldName = "reasoning"
	_, err = RenderChatResponse(false, "", body, stale)
	id = 1
	requireChatRenderError(t, err, ChatRenderStaleID, &id)

	_, err = RenderChatResponse(false, "", body, image[:1])
	id = 1
	requireChatRenderError(t, err, ChatRenderMissingID, &id)

	reversed := chatRenderImage(projection.Facts)
	reversed[0], reversed[1] = reversed[1], reversed[0]
	rendered, err := RenderChatResponse(false, "", body, reversed)
	if err != nil {
		t.Fatalf("reversed unchanged image: %v", err)
	}
	if !rendered.Unchanged {
		t.Fatalf("reversed image = %+v", rendered)
	}
}

func TestRenderChatResponseInvalidBaseAndBounds(t *testing.T) {
	_, err := RenderChatResponse(false, "", []byte("not-json"), nil)
	requireChatRenderError(t, err, ChatRenderInvalidBase, nil)

	_, err = RenderChatResponse(false, strings.Repeat("x", ChatResponseMaxReasoningFieldBytes+1), []byte(`{}`), nil)
	if !errors.Is(err, ErrChatRenderTooLarge) {
		t.Fatalf("oversized reasoning field = %v", err)
	}
	_, err = RenderChatResponse(false, "", make([]byte, ChatResponseMaxBodyBytes+1), nil)
	if !errors.Is(err, ErrChatRenderTooLarge) {
		t.Fatalf("oversized body = %v", err)
	}
	_, err = RenderChatResponse(true, "", make([]byte, ChatResponseMaxStreamBytes+1), nil)
	if !errors.Is(err, ErrChatRenderTooLarge) {
		t.Fatalf("oversized stream frame = %v", err)
	}
	_, err = RenderChatResponse(false, "", nil, make([]ChatOccurrence, ChatRenderMaxOccurrences+1))
	if !errors.Is(err, ErrChatRenderTooLarge) {
		t.Fatalf("too many edits = %v", err)
	}
	_, err = RenderChatResponse(false, "", nil, []ChatOccurrence{{
		Kind:      ChatOccurrenceText,
		Field:     ChatOccurrenceFieldContent,
		FieldName: "content",
		Container: ChatContainerMessage,
		Value:     strings.Repeat("x", ChatRenderMaxStringBytes+1),
	}})
	if !errors.Is(err, ErrChatRenderTooLarge) {
		t.Fatalf("oversized edit strings = %v", err)
	}

	body := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"x"},"finish_reason":"stop"}]}`)
	projection, err := ProjectChatResponse(false, "", body)
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	image := chatRenderImage(projection.Facts)
	content := chatRenderOccurrence(t, projection.Facts, ChatOccurrenceFieldContent)
	image[content].Value = strings.Repeat("x", ChatResponseMaxBodyBytes)
	_, err = RenderChatResponse(false, "", body, image)
	var failure *ChatRenderError
	if !errors.As(err, &failure) || failure.Issue != ChatRenderTooLarge || failure.ID != nil {
		t.Fatalf("oversized render = %v", err)
	}

	if got := ChatRenderFormat(); got != ChatRenderFormatVersion {
		t.Fatalf("render format = %d", got)
	}
	if err := verifyChatRenderFormat(ChatRenderFormatVersion + 1); err == nil {
		t.Fatal("format mismatch was accepted")
	}
	if err := verifyChatRenderFormat(1); err == nil {
		t.Fatal("version 1 render envelope was accepted under the version 2 layout")
	}
}
