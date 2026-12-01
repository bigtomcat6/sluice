package privacy

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"sluice/internal/jsonstrict"
	"sluice/internal/protocol"
)

// TestNativePrivacyPaths covers each native request's text-bearing semantic
// slots. It checks the exact collected slot list before masking, because a
// masked-body assertion alone would not catch a silently skipped or duplicated
// slot.
func TestNativePrivacyPaths(t *testing.T) {
	const (
		chatText         = "CHAT_TEXT"
		chatBadArgs      = "not json CHAT_ARG"
		chatArgSig       = "CHAT_ARG_SIG"
		chatArgModel     = "CHAT_ARG_MODEL"
		chatToolDesc     = "CHAT_TOOL_DESC"
		chatSchemaDesc   = "CHAT_SCHEMA_DESC"
		chatExtSig       = "CHAT_EXT_SIG"
		chatExtModel     = "CHAT_EXT_MODEL"
		chatToolName     = "chat_tool"
		chatConst        = "CHAT_CONST"
		chatEnum         = "CHAT_ENUM"
		chatDefault      = "CHAT_DEFAULT"
		respInstructions = "RESP_INSTRUCTIONS"
		respUserText     = "RESP_USER_TEXT"
		respArgSig       = "RESP_ARG_SIG"
		respArgModel     = "RESP_ARG_MODEL"
		respToolOutput   = "RESP_TOOL_OUTPUT"
		respReasoning    = "RESP_REASONING"
		respToolDesc     = "RESP_TOOL_DESC"
		respSchemaDesc   = "RESP_SCHEMA_DESC"
		respSealed       = "RESP_SEALED"
		respToolName     = "resp_tool"
		respConst        = "RESP_CONST"
		respEnum         = "RESP_ENUM"
		respDefault      = "RESP_DEFAULT"
		msgSystem        = "MSG_SYSTEM"
		msgUser          = "MSG_USER"
		msgThinking      = "MSG_THINKING"
		msgSignature     = "MSG_SIGNATURE"
		msgAnswer        = "MSG_ANSWER"
		msgArgSig        = "MSG_ARG_SIG"
		msgArgModel      = "MSG_ARG_MODEL"
		msgToolResult    = "MSG_TOOL_RESULT"
		msgToolDesc      = "MSG_TOOL_DESC"
		msgSchemaDesc    = "MSG_SCHEMA_DESC"
		msgToolName      = "msg_tool"
		msgEnum          = "MSG_ENUM"
		msgDefault       = "MSG_DEFAULT"
		msgStop          = "MSG_STOP"
		msgArgStop       = "MSG_ARG_STOP"
		gemUser          = "GEM_USER"
		gemThinking      = "GEM_THINKING"
		gemSignature     = "GEM_SIGNATURE"
		gemAnswer        = "GEM_ANSWER"
		gemArgSig        = "GEM_ARG_SIG"
		gemArgModel      = "GEM_ARG_MODEL"
		gemToolResult    = "GEM_TOOL_RESULT"
		gemResultSig     = "GEM_RESULT_SIG"
		gemResultModel   = "GEM_RESULT_MODEL"
		gemSystem        = "GEM_SYSTEM"
		msgSystemString  = "MSG_SYSTEM_STRING"
		gemToolDesc      = "GEM_TOOL_DESC"
		gemSchemaDesc    = "GEM_SCHEMA_DESC"
		gemToolName      = "gem_tool"
		gemEnum          = "GEM_ENUM"
		gemDefault       = "GEM_DEFAULT"
		ollSystem        = "OLL_SYSTEM"
		ollUser          = "OLL_USER"
		ollAnswer        = "OLL_ANSWER"
		ollThinking      = "OLL_THINKING"
		ollArgSig        = "OLL_ARG_SIG"
		ollArgModel      = "OLL_ARG_MODEL"
		ollToolResult    = "OLL_TOOL_RESULT"
		ollToolDesc      = "OLL_TOOL_DESC"
		ollSchemaDesc    = "OLL_SCHEMA_DESC"
		ollToolName      = "oll_tool"
		ollEnum          = "OLL_ENUM"
		ollDefault       = "OLL_DEFAULT"
		ollStop          = "OLL_STOP"
		ollFormatUser    = "OLL_FORMAT_USER"
		ollFormatRoot    = "OLL_FORMAT_ROOT_DESC"
		ollFormatDesc    = "OLL_FORMAT_DESC"
		ollFormatConst   = "OLL_FORMAT_CONST_DESC"
		ollFormatEnum    = "OLL_FORMAT_ENUM_DESC"
		ollFormatDefault = "OLL_FORMAT_DEFAULT_DESC"
		ollFormatArg     = "OLL_FORMAT_ARG_DESC"
		gemSchemaUser    = "GEM_SCHEMA_USER"
		gemSchemaTool    = "GEM_SCHEMA_TOOL_DESC"
		gemSchemaParam   = "GEM_SCHEMA_PARAM_DESC"
		gemSchemaResp    = "GEM_SCHEMA_RESP_DESC"
		gemSchemaConst   = "GEM_SCHEMA_CONST_DESC"
		gemSchemaRespCst = "GEM_SCHEMA_RESP_CONST_DESC"
		gemSchemaEnum    = "GEM_SCHEMA_ENUM_DESC"
		gemSchemaDefault = "GEM_SCHEMA_DEFAULT_DESC"
		gemSchemaArg     = "GEM_SCHEMA_ARG_DESC"
	)

	chatBody := []byte(`{
  "model": "chat-model",
  "messages": [
    {"role": "user", "content": "` + chatText + `"},
    {"role": "assistant", "tool_calls": [
      {"id": "call_1", "type": "function", "function": {"name": "` + chatToolName + `", "arguments": "` + chatBadArgs + `"}},
      {"id": "call_2", "type": "function", "function": {"name": "` + chatToolName + `", "arguments": "{\"signature\":\"` + chatArgSig + `\",\"model\":\"` + chatArgModel + `\"}"}}
    ]}
  ],
  "tools": [{"type": "function", "function": {"name": "` + chatToolName + `", "description": "` + chatToolDesc + `", "parameters": {"type": "object", "properties": {"x": {"type": "string", "const": "` + chatConst + `", "enum": ["` + chatEnum + `"], "default": "` + chatDefault + `", "description": "` + chatSchemaDesc + `"}}}}}],
  "extensions": {"signature": "` + chatExtSig + `", "model": "` + chatExtModel + `"}
}`)
	responsesBody := []byte(`{
  "model": "responses-model",
  "instructions": "` + respInstructions + `",
  "input": [
    {"type": "message", "role": "user", "content": [{"type": "input_text", "text": "` + respUserText + `"}]},
    {"type": "function_call", "id": "fc_1", "call_id": "call_resp", "name": "` + respToolName + `", "arguments": "{\"signature\":\"` + respArgSig + `\",\"model\":\"` + respArgModel + `\"}"},
    {"type": "function_call_output", "call_id": "call_resp", "output": "` + respToolOutput + `"},
    {"type": "reasoning", "id": "rs_1", "summary": [{"type": "summary_text", "text": "` + respReasoning + `"}], "encrypted_content": "` + respSealed + `"}
  ],
  "tools": [{"type": "function", "name": "` + respToolName + `", "description": "` + respToolDesc + `", "parameters": {"type": "object", "properties": {"city": {"type": "string", "description": "` + respSchemaDesc + `", "enum": ["` + respEnum + `"], "const": "` + respConst + `", "default": "` + respDefault + `"}}}}]
}`)
	messagesBody := []byte(`{
  "model": "messages-model",
  "max_tokens": 128,
  "system": [{"type": "text", "text": "` + msgSystem + `"}],
  "messages": [
    {"role": "user", "content": "` + msgUser + `"},
    {"role": "assistant", "content": [
      {"type": "thinking", "thinking": "` + msgThinking + `", "signature": "` + msgSignature + `"},
      {"type": "text", "text": "` + msgAnswer + `"},
      {"type": "tool_use", "id": "toolu_1", "name": "` + msgToolName + `", "input": {"signature": "` + msgArgSig + `", "model": "` + msgArgModel + `", "stop_sequences": "` + msgArgStop + `"}}
    ]},
    {"role": "user", "content": [{"type": "tool_result", "tool_use_id": "toolu_1", "content": "` + msgToolResult + `"}]}
  ],
  "stop_sequences": ["` + msgStop + `"],
  "tools": [{"name": "` + msgToolName + `", "description": "` + msgToolDesc + `", "input_schema": {"type": "object", "properties": {"x": {"type": "string", "description": "` + msgSchemaDesc + `", "enum": ["` + msgEnum + `"], "default": "` + msgDefault + `"}}}}]
}`)
	geminiBody := []byte(`{
  "contents": [
    {"role": "user", "parts": [{"text": "` + gemUser + `"}]},
    {"role": "model", "parts": [
      {"text": "` + gemThinking + `", "thought": true, "thoughtSignature": "` + gemSignature + `"},
      {"text": "` + gemAnswer + `"},
      {"functionCall": {"name": "` + gemToolName + `", "args": {"signature": "` + gemArgSig + `", "model": "` + gemArgModel + `"}}},
      {"functionResponse": {"name": "` + gemToolName + `", "response": {"signature": "` + gemResultSig + `", "model": "` + gemResultModel + `", "result": "` + gemToolResult + `"}}}
    ]}
  ],
  "systemInstruction": {"parts": [{"text": "` + gemSystem + `"}]},
  "tools": [{"functionDeclarations": [{"name": "` + gemToolName + `", "description": "` + gemToolDesc + `", "parameters": {"type": "object", "properties": {"x": {"type": "string", "description": "` + gemSchemaDesc + `", "enum": ["` + gemEnum + `"], "default": "` + gemDefault + `"}}}}]}],
  "generationConfig": {"temperature": 0.3}
}`)
	ollamaBody := []byte(`{
  "model": "ollama-model",
  "messages": [
    {"role": "system", "content": "` + ollSystem + `"},
    {"role": "user", "content": "` + ollUser + `"},
    {"role": "assistant", "content": "` + ollAnswer + `", "thinking": "` + ollThinking + `", "tool_calls": [{"id": "call_oll", "type": "function", "function": {"name": "` + ollToolName + `", "arguments": {"signature": "` + ollArgSig + `", "model": "` + ollArgModel + `"}}}]},
    {"role": "tool", "tool_name": "` + ollToolName + `", "tool_call_id": "call_oll", "content": "` + ollToolResult + `"}
  ],
  "tools": [{"type": "function", "function": {"name": "` + ollToolName + `", "description": "` + ollToolDesc + `", "parameters": {"type": "object", "properties": {"x": {"type": "string", "description": "` + ollSchemaDesc + `", "enum": ["` + ollEnum + `"], "default": "` + ollDefault + `"}}}}}],
  "format": "json",
  "options": {"temperature": 0.2, "stop": ["` + ollStop + `"]},
  "think": true
}`)

	cases := []struct {
		name string
		id   protocol.ID
		body []byte
		scan []string
		keep []string
	}{
		{
			name: "chat-raw-and-invalid-arguments",
			id:   protocol.OpenAIChat,
			body: chatBody,
			scan: []string{chatText, chatBadArgs, chatArgSig, chatArgModel, chatToolDesc, chatSchemaDesc, chatExtSig, chatExtModel},
			keep: []string{"chat-model", chatToolName, "call_1", "call_2", chatConst, chatEnum, chatDefault},
		},
		{
			name: "responses-input-instructions-and-tools",
			id:   protocol.OpenAIResponses,
			body: responsesBody,
			scan: []string{respInstructions, respUserText, respArgSig, respArgModel, respToolOutput, respReasoning, respToolDesc, respSchemaDesc},
			keep: []string{"responses-model", "call_resp", respToolName, respSealed, respConst, respEnum, respDefault},
		},
		{
			name: "messages-system-blocks-and-tools",
			id:   protocol.AnthropicMessages,
			body: messagesBody,
			scan: []string{msgSystem, msgUser, msgAnswer, msgArgSig, msgArgModel, msgArgStop, msgToolResult, msgToolDesc, msgSchemaDesc},
			keep: []string{"messages-model", "toolu_1", msgToolName, msgThinking, msgSignature, msgStop, msgEnum, msgDefault},
		},
		{
			name: "messages-system-string",
			id:   protocol.AnthropicMessages,
			body: []byte(`{"model":"messages-model","max_tokens":8,"system":"` + msgSystemString + `","messages":[{"role":"user","content":"` + msgUser + `"}]}`),
			scan: []string{msgSystemString, msgUser},
			keep: []string{"messages-model"},
		},
		{
			name: "gemini-system-contents-and-tools",
			id:   protocol.Gemini,
			body: geminiBody,
			scan: []string{gemUser, gemAnswer, gemArgSig, gemArgModel, gemResultSig, gemResultModel, gemToolResult, gemSystem, gemToolDesc, gemSchemaDesc},
			keep: []string{gemThinking, gemSignature, gemToolName, gemEnum, gemDefault},
		},
		{
			name: "ollama-messages-and-tools",
			id:   protocol.Ollama,
			body: ollamaBody,
			scan: []string{ollSystem, ollUser, ollAnswer, ollThinking, ollArgSig, ollArgModel, ollToolResult, ollToolDesc, ollSchemaDesc},
			keep: []string{"ollama-model", "call_oll", ollToolName, ollEnum, ollDefault, ollStop},
		},
		{
			name: "ollama-format-schema-literals",
			id:   protocol.Ollama,
			body: []byte(`{
  "model": "ollama-format-model",
  "messages": [
    {"role": "user", "content": "` + ollFormatUser + `"},
    {"role": "assistant", "tool_calls": [
      {"id": "call_fmt", "type": "function", "function": {"name": "fmt_tool", "arguments": "{\"format\":{\"const\":{\"description\":\"` + ollFormatArg + `\"}}}"}}
    ]}
  ],
  "format": {
    "type": "object",
    "description": "` + ollFormatRoot + `",
    "properties": {
      "x": {
        "type": "string",
        "description": "` + ollFormatDesc + `",
        "const": {"description": "` + ollFormatConst + `"},
        "enum": [{"description": "` + ollFormatEnum + `"}],
        "default": {"description": "` + ollFormatDefault + `"}
      }
    }
  }
}`),
			scan: []string{ollFormatUser, ollFormatArg, ollFormatRoot, ollFormatDesc},
			keep: []string{"ollama-format-model", "fmt_tool", ollFormatConst, ollFormatEnum, ollFormatDefault},
		},
		{
			name: "gemini-json-schema-literals",
			id:   protocol.Gemini,
			body: []byte(`{
  "model": "gem-schema-model",
  "contents": [
    {"role": "user", "parts": [{"text": "` + gemSchemaUser + `"}]},
    {"role": "model", "parts": [
      {"functionCall": {"name": "gem_schema_tool", "args": {"parametersJsonSchema": {"const": {"description": "` + gemSchemaArg + `"}}}}}
    ]}
  ],
  "tools": [{"functionDeclarations": [{
    "name": "gem_schema_tool",
    "description": "` + gemSchemaTool + `",
    "parametersJsonSchema": {
      "type": "object",
      "description": "` + gemSchemaParam + `",
      "properties": {
        "x": {
          "type": "string",
          "const": {"description": "` + gemSchemaConst + `"},
          "enum": [{"description": "` + gemSchemaEnum + `"}],
          "default": {"description": "` + gemSchemaDefault + `"}
        }
      }
    }
  }]}],
  "generationConfig": {
    "responseJsonSchema": {
      "type": "object",
      "description": "` + gemSchemaResp + `",
      "properties": {"y": {"const": {"description": "` + gemSchemaRespCst + `"}}}
    }
  }
}`),
			scan: []string{gemSchemaUser, gemSchemaArg, gemSchemaTool, gemSchemaParam, gemSchemaResp},
			keep: []string{"gem-schema-model", "gem_schema_tool", gemSchemaConst, gemSchemaRespCst, gemSchemaEnum, gemSchemaDefault},
		},
	}

	words := make([]string, 0)
	for _, tc := range cases {
		words = append(words, tc.scan...)
		words = append(words, tc.keep...)
	}
	policy := privacyTestPolicy(t, func(settings *Settings) {
		settings.Words = append([]string(nil), words...)
	})
	engine := NewEngine(mustEngineStore(t), nil)
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			if !json.Valid(tc.body) {
				t.Fatal("fixture is not valid JSON")
			}
			texts, err := collectProtocolTexts(tc.id, tc.body)
			if err != nil {
				t.Fatalf("collect failed: %v", err)
			}
			if len(texts) != len(tc.scan) {
				t.Fatalf("collected %d texts, want %d: %q", len(texts), len(tc.scan), texts)
			}
			for i := range texts {
				if texts[i] != tc.scan[i] {
					t.Fatalf("collected text %d = %q, want %q", i, texts[i], tc.scan[i])
				}
			}

			prep, err := engine.MaskProtocolJSON(context.Background(), policy, Scope{SessionHMAC: "synthetic-native-paths"}, tc.id, tc.body, RequestPriority)
			if err != nil || prep == nil {
				t.Fatalf("mask failed: prep=%t err=%v", prep != nil, err)
			}
			defer prep.Close()
			out := prep.Body()
			if out == nil || !json.Valid(out) || jsonstrict.CheckNoDuplicateKeys(out) != nil {
				t.Fatal("masked body is not strict JSON")
			}
			for _, value := range tc.scan {
				if bytes.Contains(out, []byte(value)) {
					t.Fatalf("scanned value survived: %q", value)
				}
			}
			for _, value := range tc.keep {
				if !bytes.Contains(out, []byte(value)) {
					t.Fatalf("opaque/control value changed: %q", value)
				}
			}
			if len(prep.Hits()) == 0 || prep.Restorer() == nil {
				t.Fatal("native masking produced no mapping or restorer")
			}
		})
	}
}
