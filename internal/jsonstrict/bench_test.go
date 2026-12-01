package jsonstrict

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

type benchmarkToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type benchmarkMessage struct {
	Role       string              `json:"role"`
	Content    string              `json:"content,omitempty"`
	ToolCalls  []benchmarkToolCall `json:"tool_calls,omitempty"`
	ToolCallID string              `json:"tool_call_id,omitempty"`
}

type benchmarkTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	} `json:"function"`
}

type benchmarkRequest struct {
	Model         string             `json:"model"`
	Messages      []benchmarkMessage `json:"messages"`
	Tools         []benchmarkTool    `json:"tools,omitempty"`
	Stream        bool               `json:"stream"`
	StreamOptions map[string]bool    `json:"stream_options,omitempty"`
}

func benchmarkText(n int) string {
	if n <= 0 {
		return ""
	}
	const unit = "The quick brown fox jumps over the lazy dog. "
	return strings.Repeat(unit, n/len(unit)+1)[:n]
}

func benchmarkToolName() benchmarkTool {
	var tool benchmarkTool
	tool.Type = "function"
	tool.Function.Name = "lookup_weather"
	tool.Function.Description = "Look up the current weather for a city."
	tool.Function.Parameters = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"city": map[string]any{"type": "string"},
		},
		"required": []string{"city"},
	}
	return tool
}

func makeBenchmarkToolCall(i int, argumentText string) benchmarkToolCall {
	var call benchmarkToolCall
	call.ID = fmt.Sprintf("call_%08d", i)
	call.Type = "function"
	call.Function.Name = "lookup_weather"
	call.Function.Arguments = `{"city":"` + argumentText + `"}`
	return call
}

func benchmarkBaseRequest() benchmarkRequest {
	return benchmarkRequest{
		Model: "openai/gpt-5",
		Messages: []benchmarkMessage{
			{Role: "system", Content: "You are a concise weather assistant."},
			{Role: "user", Content: ""},
		},
		Tools:         []benchmarkTool{benchmarkToolName()},
		Stream:        true,
		StreamOptions: map[string]bool{"include_usage": true},
	}
}

// benchmarkLargeTextBody builds a chat-completions request dominated by one
// large user message, the shape that made the legacy scanner allocate once per
// value string.
func benchmarkLargeTextBody(target int) []byte {
	req := benchmarkBaseRequest()
	body, err := json.Marshal(req)
	if err != nil {
		panic(err)
	}
	filler := target - len(body)
	if filler < 0 {
		filler = 0
	}
	req.Messages[1].Content = benchmarkText(filler)
	body, err = json.Marshal(req)
	if err != nil {
		panic(err)
	}
	return body
}

// benchmarkManyMessageToolBody builds a chat-completions request with thousands
// of short user/assistant-tool/tool-result messages, so keys and small values
// dominate the scan.
func benchmarkManyMessageToolBody(target int) []byte {
	req := benchmarkBaseRequest()
	req.Messages = req.Messages[:1]
	const group = 1700
	groups := target / group
	if groups < 1 {
		groups = 1
	}
	for i := 0; i < groups; i++ {
		req.Messages = append(req.Messages,
			benchmarkMessage{Role: "user", Content: benchmarkText(420)},
			benchmarkMessage{Role: "assistant", ToolCalls: []benchmarkToolCall{makeBenchmarkToolCall(i, benchmarkText(420))}},
			benchmarkMessage{Role: "tool", ToolCallID: fmt.Sprintf("call_%08d", i), Content: benchmarkText(420)},
		)
	}
	body, err := json.Marshal(req)
	if err != nil {
		panic(err)
	}
	deficit := target - len(body)
	if deficit > len(`{"role":"user","content":""}`) {
		req.Messages = append(req.Messages, benchmarkMessage{Role: "user", Content: benchmarkText(deficit - len(`{"role":"user","content":""}`))})
		body, err = json.Marshal(req)
		if err != nil {
			panic(err)
		}
	}
	return body
}

func benchmarkScan(b *testing.B, body []byte, scan func([]byte) error) {
	b.Helper()
	if err := scan(body); err != nil {
		b.Fatalf("benchmark body rejected: %v", err)
	}
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := scan(body); err != nil {
			b.Fatalf("scan failed: %v", err)
		}
	}
}

func benchmarkNewScan(raw []byte) error {
	return checkNoDuplicateKeys(raw, defaultScanLimits)
}

func benchmarkLegacyScan(raw []byte) error {
	return legacyCheckNoDuplicateKeys(raw, defaultScanLimits)
}

func BenchmarkCheckNoDuplicateKeys(b *testing.B) {
	for _, size := range []int{1 << 20, 8 << 20} {
		largeText := benchmarkLargeTextBody(size)
		manyMessages := benchmarkManyMessageToolBody(size)
		label := fmt.Sprintf("%dMiB", size>>20)
		b.Run("LargeText/"+label+"/legacy", func(b *testing.B) {
			benchmarkScan(b, largeText, benchmarkLegacyScan)
		})
		b.Run("LargeText/"+label+"/new", func(b *testing.B) {
			benchmarkScan(b, largeText, benchmarkNewScan)
		})
		b.Run("ManyMessageTool/"+label+"/legacy", func(b *testing.B) {
			benchmarkScan(b, manyMessages, benchmarkLegacyScan)
		})
		b.Run("ManyMessageTool/"+label+"/new", func(b *testing.B) {
			benchmarkScan(b, manyMessages, benchmarkNewScan)
		})
	}
}
