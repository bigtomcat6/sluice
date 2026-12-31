// SPDX-License-Identifier: Apache-2.0
//! Cross-protocol translation of complete (non-stream) responses.
//!
//! The event-level primitives in [`crate::response_events`] own strict bounded
//! decoding into owned parts, original facts and Responses bypass information,
//! plus encoding from that representation. This module keeps the historical
//! value-in/value-out entry point for the current adapter callers and maps its
//! typed failures onto [`AdapterError`].

use serde_json::Value;

use crate::adapter::AdapterError;
use crate::protocol::Protocol;
use crate::response_events::{
    decode_response_events, decode_response_events_cross, decode_response_events_tolerant,
    encode_response_events_with_tool_names_counted, ResponseLosses,
};
use crate::tool_names::ToolNameMap;

/// Translate one complete successful response body between conversation wire
/// protocols. The body always passes through strict decoding and the shared
/// event representation; same-protocol conversion cannot bypass validation.
pub fn translate_response(
    from: Protocol,
    to: Protocol,
    body: &Value,
) -> Result<Value, AdapterError> {
    translate_response_with_tool_names(from, to, body, &ToolNameMap::default())
}

/// Translate one complete successful response body with the selected attempt's
/// tool-name alias map. A namespaced or custom alias for this attempt is
/// emitted to `openai-responses` as its original `name` plus `namespace`; a
/// plain ordinary alias is emitted to `anthropic-messages` as its original
/// name. Ordinary names outside the map stay unchanged.
pub fn translate_response_with_tool_names(
    from: Protocol,
    to: Protocol,
    body: &Value,
    tool_names: &ToolNameMap,
) -> Result<Value, AdapterError> {
    translate_response_with_tool_names_counted(from, to, body, tool_names)
        .map(|translated| translated.body)
}

/// One translated complete response plus the exact source content the target
/// wire omitted.
#[derive(Clone, Debug, PartialEq)]
pub struct TranslatedResponse {
    pub body: Value,
    pub losses: ResponseLosses,
}

/// Translate one complete successful response body and report the exact source
/// content the target wire omitted.
pub fn translate_response_counted(
    from: Protocol,
    to: Protocol,
    body: &Value,
) -> Result<TranslatedResponse, AdapterError> {
    translate_response_with_tool_names_counted(from, to, body, &ToolNameMap::default())
}

/// Translate one complete successful response body with the selected attempt's
/// namespace-tool map and report the exact source content the target wire
/// omitted.
pub fn translate_response_with_tool_names_counted(
    from: Protocol,
    to: Protocol,
    body: &Value,
    tool_names: &ToolNameMap,
) -> Result<TranslatedResponse, AdapterError> {
    let raw =
        serde_json::to_vec(body).map_err(|_| AdapterError::new("response must be valid JSON"))?;
    // Same-wire callers keep the historical strict decode so native shape and
    // finish guards still apply. A cross-wire conversion tolerates unknown
    // members, null-as-omitted, unknown presentation enums and one skipped
    // semantic variant.
    let events = if from == to {
        decode_response_events(from, &raw)
    } else if from == Protocol::OpenAiChat
        && matches!(to, Protocol::OpenAiResponses | Protocol::AnthropicMessages)
    {
        decode_response_events_cross(from, &raw)
    } else {
        decode_response_events_tolerant(from, &raw)
    }
    .map_err(|error| error.into_adapter_error())?;
    let encoded = encode_response_events_with_tool_names_counted(to, &events, tool_names)
        .map_err(|error| error.into_adapter_error())?;
    let body = serde_json::from_slice(&encoded.body)
        .map_err(|_| AdapterError::new("response encoding is not valid JSON"))?;
    Ok(TranslatedResponse {
        body,
        losses: encoded.losses,
    })
}

/// Validate a decoded native Responses body without converting it. The caller
/// has already parsed the body as one JSON value; this entry re-serializes it
/// only to run the strict bounded event decoder and keeps the exact diagnostic
/// classification out of the caller.
pub(crate) fn validate_native_responses(body: &Value) -> Result<(), AdapterError> {
    let raw =
        serde_json::to_vec(body).map_err(|_| AdapterError::new("response must be valid JSON"))?;
    decode_response_events(Protocol::OpenAiResponses, &raw)
        .map(|_| ())
        .map_err(|error| error.into_adapter_error())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::response_events::{
        decode_response_events, encode_response_events_with_context_and_tool_names,
        encode_response_events_with_tool_names, ResponseEncodeContext, ResponseLoss,
    };
    use crate::tool_names::ToolNameMap;
    use serde_json::json;

    const CHAT_TO_MESSAGES_TEXT: &str = include_str!(
        "../../../testdata/conformance/response/response-cross-up-openai-chat-to-anthropic-messages-text.json"
    );
    const CHAT_TO_MESSAGES_TOOLS: &str = include_str!(
        "../../../testdata/conformance/response/response-cross-up-openai-chat-to-anthropic-messages-tools.json"
    );
    const CHAT_TO_RESPONSES_TEXT: &str = include_str!(
        "../../../testdata/conformance/response/response-cross-up-openai-chat-to-openai-responses-text.json"
    );
    const CHAT_TO_RESPONSES_TOOLS: &str = include_str!(
        "../../../testdata/conformance/response/response-cross-up-openai-chat-to-openai-responses-tools.json"
    );
    const MESSAGES_TO_CHAT_TEXT: &str = include_str!(
        "../../../testdata/conformance/response/response-cross-up-anthropic-messages-to-openai-chat-text.json"
    );
    const MESSAGES_TO_CHAT_TOOLS: &str = include_str!(
        "../../../testdata/conformance/response/response-cross-up-anthropic-messages-to-openai-chat-tools.json"
    );
    const RESPONSES_TO_CHAT_TEXT: &str = include_str!(
        "../../../testdata/conformance/response/response-cross-up-openai-responses-to-openai-chat-text.json"
    );
    const RESPONSES_TO_CHAT_TOOLS: &str = include_str!(
        "../../../testdata/conformance/response/response-cross-up-openai-responses-to-openai-chat-tools.json"
    );
    const CACHE_MESSAGES_TO_CHAT: &str = include_str!(
        "../../../testdata/conformance/response/response-cache-up-anthropic-messages-to-openai-chat.json"
    );
    const CACHE_CHAT_TO_MESSAGES: &str = include_str!(
        "../../../testdata/conformance/response/response-cache-up-openai-chat-to-anthropic-messages.json"
    );
    const CACHE_MESSAGES_SAME: &str = include_str!(
        "../../../testdata/conformance/response/response-cache-up-anthropic-messages-same.json"
    );
    const HTTP_200_ERROR_ENVELOPE: &str =
        include_str!("../../../testdata/conformance/error/error-http200-error-envelope-chat.json");
    const UNMAPPED_FINISH: &str =
        include_str!("../../../testdata/conformance/error/error-unmapped-finish-messages.json");

    #[derive(Debug, PartialEq)]
    struct View {
        model: String,
        text: String,
        finish_reason: String,
        tool_calls: Vec<(String, String, String)>,
        usage: std::collections::BTreeMap<String, u64>,
    }

    #[test]
    fn cross_protocol_response_fixtures_match_the_client_wire_semantics() {
        let cases = [
            (
                Protocol::OpenAiChat,
                Protocol::AnthropicMessages,
                CHAT_TO_MESSAGES_TEXT,
            ),
            (
                Protocol::OpenAiChat,
                Protocol::AnthropicMessages,
                CHAT_TO_MESSAGES_TOOLS,
            ),
            (
                Protocol::OpenAiChat,
                Protocol::OpenAiResponses,
                CHAT_TO_RESPONSES_TEXT,
            ),
            (
                Protocol::OpenAiChat,
                Protocol::OpenAiResponses,
                CHAT_TO_RESPONSES_TOOLS,
            ),
            (
                Protocol::AnthropicMessages,
                Protocol::OpenAiChat,
                MESSAGES_TO_CHAT_TEXT,
            ),
            (
                Protocol::AnthropicMessages,
                Protocol::OpenAiChat,
                MESSAGES_TO_CHAT_TOOLS,
            ),
            (
                Protocol::OpenAiResponses,
                Protocol::OpenAiChat,
                RESPONSES_TO_CHAT_TEXT,
            ),
            (
                Protocol::OpenAiResponses,
                Protocol::OpenAiChat,
                RESPONSES_TO_CHAT_TOOLS,
            ),
            (
                Protocol::AnthropicMessages,
                Protocol::OpenAiChat,
                CACHE_MESSAGES_TO_CHAT,
            ),
            (
                Protocol::OpenAiChat,
                Protocol::AnthropicMessages,
                CACHE_CHAT_TO_MESSAGES,
            ),
        ];
        for (from, to, fixture) in cases {
            let case: Value = serde_json::from_str(fixture).expect("fixture JSON");
            let body: Value =
                serde_json::from_str(case["upstream_body"].as_str().expect("upstream body"))
                    .expect("upstream JSON");
            let translated = translate_response(from, to, &body).expect("translation succeeds");
            let mut actual = response_view(to, &translated);
            let mut expected = expected_view(&case);
            for (index, expected_call) in expected.tool_calls.iter_mut().enumerate() {
                if expected_call.0.is_empty() {
                    assert!(
                        !actual.tool_calls[index].0.is_empty(),
                        "generated tool call ID is empty"
                    );
                    expected_call.0 = actual.tool_calls[index].0.clone();
                }
            }
            // The fixture asserts the counters it names; a protocol may carry
            // an additional total the fixture does not spell out.
            actual
                .usage
                .retain(|key, _| expected.usage.contains_key(key));
            assert_eq!(
                actual,
                expected,
                "{} ({from:?} -> {to:?})",
                case["id"].as_str().unwrap_or_default()
            );
        }
    }

    #[test]
    fn focused_text_tools_and_reasoning_convert() {
        let chat = json!({
            "id": "chat-1",
            "model": "m",
            "choices": [{
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": "done",
                    "tool_calls": [{
                        "id": "call_a",
                        "type": "function",
                        "function": {"name": "read", "arguments": "{\"path\":\"a\"}"}
                    }]
                },
                "finish_reason": "tool_calls"
            }],
            "usage": {
                "prompt_tokens": 10,
                "completion_tokens": 4,
                "prompt_tokens_details": {"cached_tokens": 2},
                "completion_tokens_details": {"reasoning_tokens": 1}
            }
        });
        let messages =
            translate_response(Protocol::OpenAiChat, Protocol::AnthropicMessages, &chat).unwrap();
        assert_eq!(messages["content"][0]["type"], "text");
        assert_eq!(messages["content"][0]["text"], "done");
        assert_eq!(messages["content"][1]["type"], "tool_use");
        assert_eq!(messages["content"][1]["id"], "call_a");
        assert_eq!(messages["content"][1]["input"], json!({"path": "a"}));
        assert_eq!(messages["stop_reason"], "tool_use");
        assert_eq!(messages["usage"]["input_tokens"], 8);
        assert_eq!(messages["usage"]["cache_read_input_tokens"], 2);
        assert_eq!(messages["usage"]["output_tokens"], 4);

        let responses =
            translate_response(Protocol::OpenAiChat, Protocol::OpenAiResponses, &chat).unwrap();
        let output = responses["output"].as_array().unwrap();
        assert_eq!(output[0]["type"], "message");
        assert_eq!(output[0]["content"][0]["text"], "done");
        assert_eq!(output[1]["type"], "function_call");
        assert_eq!(output[1]["call_id"], "call_a");
        assert_eq!(responses["status"], "completed");
        assert_eq!(responses["usage"]["input_tokens"], 10);
        assert_eq!(responses["usage"]["output_tokens"], 4);
        assert_eq!(responses["usage"]["total_tokens"], 14);
        assert_eq!(
            responses["usage"]["output_tokens_details"]["reasoning_tokens"],
            1
        );

        let messages_reasoning = json!({
            "id": "msg-1",
            "type": "message",
            "role": "assistant",
            "model": "m",
            "content": [
                {"type": "thinking", "thinking": "plan", "signature": "sig"},
                {"type": "text", "text": "done"}
            ],
            "stop_reason": "end_turn",
            "usage": {"input_tokens": 3, "cache_creation_input_tokens": 1, "cache_read_input_tokens": 1, "output_tokens": 2}
        });
        assert!(
            translate_response(
                Protocol::AnthropicMessages,
                Protocol::OpenAiResponses,
                &messages_reasoning
            )
            .is_err(),
            "a foreign thinking signature must not be stripped into Responses"
        );

        let messages_own = translate_response(
            Protocol::AnthropicMessages,
            Protocol::AnthropicMessages,
            &messages_reasoning,
        )
        .unwrap();
        assert_eq!(messages_own["content"][0]["type"], "thinking");
        assert_eq!(messages_own["content"][0]["signature"], "sig");

        let responses_reasoning = json!({
            "id": "resp-1",
            "object": "response",
            "status": "completed",
            "model": "m",
            "output": [
                {"type": "reasoning", "id": "rs_1", "summary": [{"type": "summary_text", "text": "plan"}]},
                {"type": "message", "id": "msg_1", "status": "completed", "role": "assistant",
                 "content": [{"type": "output_text", "text": "done", "annotations": []}]}
            ],
            "usage": {"input_tokens": 3, "output_tokens": 2}
        });
        let responses_to_chat = translate_response(
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            &responses_reasoning,
        )
        .unwrap();
        assert_eq!(
            responses_to_chat["choices"][0]["message"]["reasoning_content"],
            "plan"
        );
        assert_eq!(
            responses_to_chat["choices"][0]["message"]["content"],
            "done"
        );

        let responses_to_messages = translate_response(
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            &responses_reasoning,
        );
        assert!(
            responses_to_messages.is_err(),
            "a Responses summary has no exact Anthropic thinking spelling"
        );

        let sealed = json!({
            "id": "resp-2",
            "object": "response",
            "status": "completed",
            "model": "m",
            "output": [{"type": "reasoning", "summary": [], "encrypted_content": "ENC"}]
        });
        let sealed_same = translate_response(
            Protocol::OpenAiResponses,
            Protocol::OpenAiResponses,
            &sealed,
        )
        .unwrap();
        assert_eq!(sealed_same["output"][0]["type"], "reasoning");
        assert_eq!(sealed_same["output"][0]["encrypted_content"], "ENC");
        assert!(
            translate_response(
                Protocol::OpenAiResponses,
                Protocol::AnthropicMessages,
                &sealed
            )
            .is_err(),
            "sealed foreign reasoning must not be converted into Messages"
        );
    }

    #[test]
    fn plain_chat_reasoning_is_omitted_with_an_exact_loss_when_output_remains() {
        let chat = json!({
            "id": "chat-reasoning",
            "model": "m",
            "choices": [{
                "index": 0,
                "message": {"role": "assistant", "reasoning_content": "plan", "content": "done"},
                "finish_reason": "stop"
            }]
        });
        for target in [Protocol::AnthropicMessages, Protocol::OpenAiResponses] {
            let translated = translate_response_counted(Protocol::OpenAiChat, target, &chat)
                .expect("text companion allows omission");
            assert_eq!(
                translated.losses.count(ResponseLoss::ChatReasoningContent),
                1
            );
            assert_eq!(
                translated.losses.iter().collect::<Vec<_>>(),
                vec![(ResponseLoss::ChatReasoningContent, 1)]
            );
            assert!(
                !translated.body.to_string().contains("plan"),
                "{target:?} kept the plain reasoning text"
            );
            assert_eq!(
                translate_response(Protocol::OpenAiChat, target, &chat).unwrap(),
                translated.body,
                "the historical entry point returns the same body"
            );
        }
        let chat_same =
            translate_response_counted(Protocol::OpenAiChat, Protocol::OpenAiChat, &chat).unwrap();
        assert!(chat_same.losses.is_empty());
        assert_eq!(
            chat_same.body["choices"][0]["message"]["reasoning_content"],
            "plan"
        );

        let reasoning_only = json!({
            "id": "chat-reasoning-only",
            "model": "m",
            "choices": [{
                "index": 0,
                "message": {"role": "assistant", "reasoning_content": "plan", "content": null},
                "finish_reason": "stop"
            }]
        });
        for target in [Protocol::AnthropicMessages, Protocol::OpenAiResponses] {
            assert!(
                translate_response_counted(Protocol::OpenAiChat, target, &reasoning_only).is_err(),
                "reasoning-only has no safe omission for {target:?}"
            );
        }

        let alias = json!({
            "id": "chat-alias",
            "model": "m",
            "choices": [{
                "index": 0,
                "message": {"role": "assistant", "reasoning": "plan", "content": "done"},
                "finish_reason": "stop"
            }]
        });
        for target in [Protocol::AnthropicMessages, Protocol::OpenAiResponses] {
            let translated = translate_response_counted(Protocol::OpenAiChat, target, &alias)
                .expect("the legacy alias uses the same plain-field loss");
            assert_eq!(
                translated.losses.count(ResponseLoss::ChatReasoningContent),
                1,
                "{target:?}"
            );
            assert!(!translated.body.to_string().contains("plan"), "{target:?}");
        }

        let structured = json!({
            "id": "chat-structured",
            "model": "m",
            "choices": [{
                "index": 0,
                "message": {"role": "assistant", "content": [
                    {"type": "thinking", "thinking": "plan"},
                    {"type": "text", "text": "done"}
                ]},
                "finish_reason": "stop"
            }]
        });
        for target in [Protocol::AnthropicMessages, Protocol::OpenAiResponses] {
            assert!(
                translate_response_counted(Protocol::OpenAiChat, target, &structured).is_err(),
                "structured Chat thinking must remain unrepresentable for {target:?}"
            );
        }
    }

    #[test]
    fn unsigned_and_empty_anthropic_thinking_stay_strict_across_families() {
        let messages = json!({
            "id": "msg-unsigned",
            "type": "message",
            "role": "assistant",
            "model": "m",
            "content": [
                {"type": "thinking", "thinking": "unsigned plan"},
                {"type": "text", "text": "done"}
            ],
            "stop_reason": "end_turn"
        });
        assert!(
            translate_response(
                Protocol::AnthropicMessages,
                Protocol::OpenAiResponses,
                &messages
            )
            .is_err(),
            "unsigned Anthropic thinking must not be stripped into Responses"
        );

        let empty_messages = json!({
            "id": "msg-empty-thinking",
            "type": "message",
            "role": "assistant",
            "model": "m",
            "content": [
                {"type": "thinking", "thinking": ""},
                {"type": "text", "text": "done"}
            ],
            "stop_reason": "end_turn"
        });
        let responses = translate_response(
            Protocol::AnthropicMessages,
            Protocol::OpenAiResponses,
            &empty_messages,
        )
        .unwrap();
        let generated_id = responses["output"][0]["id"]
            .as_str()
            .expect("generated message id");
        let hex = generated_id
            .strip_prefix("msg_")
            .expect("generated message id keeps Go's target prefix");
        assert!(
            hex.len() == 24
                && hex
                    .bytes()
                    .all(|byte| byte.is_ascii_digit() || (b'a'..=b'f').contains(&byte)),
            "generated message id is Go's msg_ plus 24 lowercase hex digits: {generated_id}"
        );
        let mut output = responses["output"].clone();
        output[0]["id"] = json!("msg_cross_0");
        assert_eq!(
            output,
            json!([{
                "type": "message",
                "id": "msg_cross_0",
                "status": "completed",
                "role": "assistant",
                "content": [{"type": "output_text", "text": "done", "annotations": []}]
            }])
        );
    }

    #[test]
    fn legacy_chat_function_call_is_rejected() {
        let chat = json!({
            "id": "chat-legacy",
            "model": "m",
            "choices": [{
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": null,
                    "function_call": {"name": "read", "arguments": "{}"}
                },
                "finish_reason": "function_call"
            }]
        });
        assert!(
            translate_response(Protocol::OpenAiChat, Protocol::AnthropicMessages, &chat).is_err(),
            "the legacy single function_call has no equivalent tool list"
        );
        assert!(
            translate_response(Protocol::OpenAiChat, Protocol::OpenAiResponses, &chat).is_err(),
            "the legacy single function_call has no equivalent tool list"
        );
    }

    #[test]
    fn responses_async_and_non_direct_calls_are_skipped_but_malformed_metadata_is_typed() {
        let response = |extra: Value, with_text: bool| {
            let mut item = json!({
                "type": "function_call",
                "id": "fc_1",
                "call_id": "call_1",
                "name": "read",
                "arguments": "{}",
                "status": "completed"
            });
            item.as_object_mut()
                .unwrap()
                .extend(extra.as_object().unwrap().clone());
            let mut output = Vec::new();
            if with_text {
                output.push(json!({
                    "type": "message",
                    "role": "assistant",
                    "content": [{"type": "output_text", "text": "answer"}]
                }));
            }
            output.push(item);
            json!({
                "id": "resp-1",
                "object": "response",
                "status": "completed",
                "model": "m",
                "output": output
            })
        };

        // A recognized but non-runnable call variant is skipped; its usable
        // text sibling still converts and no tool is invented.
        for extra in [
            json!({"async": true}),
            json!({"caller": {"type": "external"}}),
        ] {
            let translated = translate_response(
                Protocol::OpenAiResponses,
                Protocol::OpenAiChat,
                &response(extra.clone(), true),
            )
            .unwrap_or_else(|error| panic!("{extra}: {error}"));
            assert_eq!(translated["choices"][0]["message"]["content"], "answer");
            assert!(
                translated["choices"][0]["message"]
                    .get("tool_calls")
                    .is_none(),
                "{extra}: skipped call became executable"
            );
        }

        // A wrong JSON type is malformed input, not an unknown variant.
        assert!(translate_response(
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            &response(json!({"async": "yes"}), true)
        )
        .is_err());

        // Unknown caller members are ignored. Explicit null bookkeeping means
        // "absent" in the native Go decoder and is not an asynchronous or
        // foreign call.
        let direct_extra = translate_response(
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            &response(json!({"caller": {"type": "direct", "extra": 1}}), false),
        )
        .unwrap();
        assert_eq!(direct_extra["choices"][0]["finish_reason"], "tool_calls");
        assert_eq!(
            direct_extra["choices"][0]["message"]["tool_calls"][0]["id"],
            "call_1"
        );

        let null_bookkeeping = translate_response(
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            &response(json!({"async": null, "caller": null}), false),
        )
        .unwrap();
        assert_eq!(
            null_bookkeeping["choices"][0]["message"]["tool_calls"][0]["id"],
            "call_1"
        );

        let synchronous = translate_response(
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            &response(json!({"async": false, "caller": {"type": "direct"}}), false),
        )
        .unwrap();
        assert_eq!(synchronous["choices"][0]["finish_reason"], "tool_calls");
        assert_eq!(
            synchronous["choices"][0]["message"]["tool_calls"][0]["id"],
            "call_1"
        );
    }

    #[test]
    fn citations_and_logprobs_are_dropped_cross_wire_and_strict_same_wire_keeps_them() {
        let responses_text = |part: Value| {
            json!({
                "id": "resp-1",
                "object": "response",
                "status": "completed",
                "model": "m",
                "output": [{
                    "type": "message",
                    "role": "assistant",
                    "content": [part]
                }]
            })
        };
        for part in [
            json!({
                "type": "output_text",
                "text": "x",
                "annotations": [{"type": "url_citation"}]
            }),
            json!({
                "type": "output_text",
                "text": "x",
                "logprobs": [{"token": "x"}]
            }),
        ] {
            let body = responses_text(part);
            let chat = translate_response(Protocol::OpenAiResponses, Protocol::OpenAiChat, &body)
                .expect("cross-wire citations are presentation metadata");
            assert_eq!(chat["choices"][0]["message"]["content"], "x");
            assert!(
                translate_response(Protocol::OpenAiResponses, Protocol::OpenAiResponses, &body)
                    .is_err(),
                "same-wire validation stays strict"
            );
        }
        translate_response(
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            &responses_text(json!({
                "type": "output_text",
                "text": "x",
                "annotations": [],
                "logprobs": null
            })),
        )
        .unwrap();

        let chat = json!({
            "model": "m",
            "choices": [{
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": "x",
                    "annotations": [{"type": "url_citation"}]
                },
                "finish_reason": "stop"
            }]
        });
        let messages = translate_response(Protocol::OpenAiChat, Protocol::AnthropicMessages, &chat)
            .expect("cross-wire citations are dropped");
        assert_eq!(messages["content"][0]["text"], "x");
        assert!(
            translate_response(Protocol::OpenAiChat, Protocol::OpenAiChat, &chat).is_err(),
            "same-wire validation stays strict"
        );

        let messages = json!({
            "id": "msg-1",
            "type": "message",
            "role": "assistant",
            "model": "m",
            "content": [{
                "type": "text",
                "text": "x",
                "citations": [{"type": "char_location"}]
            }],
            "stop_reason": "end_turn"
        });
        let chat = translate_response(Protocol::AnthropicMessages, Protocol::OpenAiChat, &messages)
            .expect("cross-wire citations are dropped");
        assert_eq!(chat["choices"][0]["message"]["content"], "x");
        assert!(
            translate_response(
                Protocol::AnthropicMessages,
                Protocol::AnthropicMessages,
                &messages
            )
            .is_err(),
            "same-wire validation stays strict"
        );
    }

    #[test]
    fn responses_text_items_around_tools_have_distinct_ids() {
        let messages = json!({
            "id": "msg-1",
            "type": "message",
            "role": "assistant",
            "model": "m",
            "content": [
                {"type": "text", "text": "before"},
                {"type": "tool_use", "id": "call_a", "name": "read", "input": {}},
                {"type": "text", "text": "after"}
            ],
            "stop_reason": "tool_use"
        });
        let responses = translate_response(
            Protocol::AnthropicMessages,
            Protocol::OpenAiResponses,
            &messages,
        )
        .unwrap();
        let output = responses["output"].as_array().unwrap();
        assert_eq!(output.len(), 3);
        assert_eq!(output[0]["type"], "message");
        assert_eq!(output[0]["content"][0]["text"], "before");
        assert_eq!(output[1]["type"], "function_call");
        assert_eq!(output[2]["type"], "message");
        assert_eq!(output[2]["content"][0]["text"], "after");
        let first = output[0]["id"].as_str().unwrap();
        let second = output[2]["id"].as_str().unwrap();
        assert!(!first.is_empty() && !second.is_empty());
        assert_ne!(
            first, second,
            "text items separated by a tool call must not share an item ID"
        );
    }

    #[test]
    fn chat_usage_accepts_the_prompt_cache_hit_alias() {
        let chat = |usage: Value| {
            json!({
                "id": "chat-cache",
                "model": "m",
                "choices": [{
                    "index": 0,
                    "message": {"role": "assistant", "content": "x"},
                    "finish_reason": "stop"
                }],
                "usage": usage
            })
        };
        let alias_only = translate_response(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            &chat(json!({
                "prompt_tokens": 10,
                "completion_tokens": 2,
                "prompt_cache_hit_tokens": 4
            })),
        )
        .unwrap();
        assert_eq!(
            alias_only["usage"]["input_tokens_details"]["cached_tokens"],
            4
        );
        assert_eq!(alias_only["usage"]["input_tokens"], 10);

        let primary_zero_wins = translate_response(
            Protocol::OpenAiChat,
            Protocol::OpenAiChat,
            &chat(json!({
                "prompt_tokens": 10,
                "completion_tokens": 2,
                "prompt_tokens_details": {"cached_tokens": 0},
                "prompt_cache_hit_tokens": 4
            })),
        )
        .unwrap();
        assert_eq!(
            primary_zero_wins["usage"]["prompt_tokens_details"]["cached_tokens"],
            0
        );

        let unknown_alias = translate_response(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            &chat(json!({
                "prompt_tokens": 10,
                "completion_tokens": 2,
                "prompt_cache_hit_tokens": null
            })),
        )
        .unwrap();
        assert_eq!(unknown_alias["usage"]["input_tokens"], 10);
        assert!(unknown_alias["usage"].get("input_tokens_details").is_none());

        let invalid_primary = translate_response(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            &chat(json!({
                "prompt_tokens": 10,
                "completion_tokens": 2,
                "prompt_tokens_details": {"cached_tokens": "bad"},
                "prompt_cache_hit_tokens": 4
            })),
        )
        .unwrap();
        assert!(
            invalid_primary.get("usage").is_none(),
            "invalid primary cache data must not be masked by the alias"
        );

        let alias_exceeds_input = translate_response(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            &chat(json!({
                "prompt_tokens": 10,
                "completion_tokens": 2,
                "prompt_cache_hit_tokens": 11
            })),
        )
        .unwrap();
        assert!(
            alias_exceeds_input.get("usage").is_none(),
            "an inconsistent cache counter keeps usage unknown, never zero"
        );
    }

    #[test]
    fn messages_and_responses_exchange_text_and_tools() {
        let messages = json!({
            "id": "msg-1",
            "type": "message",
            "role": "assistant",
            "model": "m",
            "content": [
                {"type": "text", "text": "done"},
                {"type": "tool_use", "id": "call_a", "name": "read", "input": {"path": "a"}}
            ],
            "stop_reason": "tool_use",
            "stop_sequence": null,
            "usage": {"input_tokens": 2, "cache_creation_input_tokens": 1, "cache_read_input_tokens": 1, "output_tokens": 2}
        });
        let responses = translate_response(
            Protocol::AnthropicMessages,
            Protocol::OpenAiResponses,
            &messages,
        )
        .unwrap();
        let output = responses["output"].as_array().unwrap();
        assert_eq!(output[0]["type"], "message");
        assert_eq!(output[0]["content"][0]["type"], "output_text");
        assert_eq!(output[0]["content"][0]["text"], "done");
        assert_eq!(output[1]["type"], "function_call");
        assert_eq!(output[1]["call_id"], "call_a");
        assert_eq!(output[1]["name"], "read");
        assert_eq!(output[1]["arguments"], "{\"path\":\"a\"}");
        assert_eq!(responses["status"], "completed");
        assert_eq!(responses["usage"]["input_tokens"], 4);
        assert_eq!(
            responses["usage"]["input_tokens_details"]["cached_tokens"],
            1
        );
        assert_eq!(responses["usage"]["total_tokens"], 6);

        let messages = translate_response(
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            &responses,
        )
        .unwrap();
        assert_eq!(messages["content"][0]["type"], "text");
        assert_eq!(messages["content"][1]["type"], "tool_use");
        assert_eq!(messages["content"][1]["id"], "call_a");
        assert_eq!(messages["content"][1]["name"], "read");
        assert_eq!(messages["content"][1]["input"], json!({"path": "a"}));
        assert_eq!(messages["stop_reason"], "tool_use");
    }

    #[test]
    fn chat_extension_and_null_regressions_convert_cross_wire() {
        let chat = json!({
            "id": "chat_ext",
            "object": "chat.completion",
            "model": "m",
            "provider": "relay-a",
            "service_tier": null,
            "choices": [{
                "index": 0,
                "native_finish_reason": "stop",
                "logprobs": null,
                "message": {
                    "role": "assistant",
                    "content": "done",
                    "function_call": null,
                    "tool_calls": null,
                    "reasoning": "plan",
                    "reasoning_details": [
                        {"type": "reasoning.text", "text": "OPAQUE_DETAIL"}
                    ],
                    "annotations": []
                },
                "finish_reason": "end_turn"
            }],
            "usage": {
                "prompt_tokens": 3,
                "completion_tokens": 1,
                "cost": 0.001,
                "prompt_tokens_details": {"cached_tokens": 1}
            }
        });

        let messages =
            translate_response_counted(Protocol::OpenAiChat, Protocol::AnthropicMessages, &chat)
                .expect("extension members are ignored");
        assert_eq!(messages.losses.count(ResponseLoss::ChatReasoningContent), 1);
        assert_eq!(messages.body["content"][0]["text"], "done");
        assert_eq!(messages.body["stop_reason"], "end_turn");
        let messages_text = messages.body.to_string();
        for absent in ["plan", "OPAQUE_DETAIL", "relay-a"] {
            assert!(!messages_text.contains(absent), "{absent}: {messages_text}");
        }

        let responses = translate_response(Protocol::OpenAiChat, Protocol::OpenAiResponses, &chat)
            .expect("extension members are ignored");
        assert_eq!(responses["status"], "completed");
        assert_eq!(responses["output"][0]["content"][0]["text"], "done");
        assert!(!responses.to_string().contains("plan"));

        let max_tokens = json!({
            "model": "m",
            "choices": [{
                "index": 0,
                "message": {"role": "assistant", "content": "partial"},
                "finish_reason": "max_tokens"
            }]
        });
        let messages = translate_response(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            &max_tokens,
        )
        .unwrap();
        assert_eq!(messages["stop_reason"], "max_tokens");
    }

    #[test]
    fn unknown_finish_reasons_default_cross_wire_and_stay_strict_same_wire() {
        let messages: Value = serde_json::from_str(UNMAPPED_FINISH).unwrap();
        let body: Value =
            serde_json::from_str(messages["upstream_body"].as_str().unwrap()).unwrap();
        // The fixture is a same-wire Messages error case; that native guard
        // stays. The same body is tolerated across a protocol boundary.
        assert!(translate_response(
            Protocol::AnthropicMessages,
            Protocol::AnthropicMessages,
            &body
        )
        .is_err());
        let chat =
            translate_response(Protocol::AnthropicMessages, Protocol::OpenAiChat, &body).unwrap();
        assert_eq!(chat["choices"][0]["finish_reason"], "stop");
        assert_eq!(chat["choices"][0]["message"]["content"], "partial");

        let chat = |reason: &str, tool: bool| {
            let mut message = json!({"role": "assistant", "content": "x"});
            if tool {
                message["tool_calls"] = json!([{
                    "id": "call_a",
                    "type": "function",
                    "function": {"name": "read", "arguments": "{}"}
                }]);
            }
            json!({
                "model": "m",
                "choices": [{"index": 0, "message": message, "finish_reason": reason}]
            })
        };
        for (reason, expected) in [
            ("end_turn", "end_turn"),
            ("max_tokens", "max_tokens"),
            ("sparkle", "end_turn"),
        ] {
            let messages = translate_response(
                Protocol::OpenAiChat,
                Protocol::AnthropicMessages,
                &chat(reason, false),
            )
            .unwrap();
            assert_eq!(messages["stop_reason"], expected, "{reason}");
        }
        let tool_finish = translate_response(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            &chat("sparkle", true),
        )
        .unwrap();
        assert_eq!(tool_finish["stop_reason"], "tool_use");

        let responses = json!({
            "id": "r",
            "object": "response",
            "status": "incomplete",
            "incomplete_details": {"reason": "wat"},
            "model": "m",
            "output": []
        });
        // An unknown status defaults to incomplete rather than a successful
        // terminal; an unknown incomplete reason defaults to length.
        let chat = translate_response(Protocol::OpenAiResponses, Protocol::OpenAiChat, &responses)
            .unwrap();
        assert_eq!(chat["choices"][0]["finish_reason"], "length");
        assert!(
            translate_response(
                Protocol::OpenAiResponses,
                Protocol::OpenAiResponses,
                &responses
            )
            .is_err(),
            "same-wire Responses validation stays strict"
        );

        let in_progress = json!({
            "id": "r",
            "object": "response",
            "status": "in_progress",
            "model": "m",
            "output": []
        });
        let chat = translate_response(
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            &in_progress,
        )
        .unwrap();
        assert_eq!(chat["choices"][0]["finish_reason"], "length");
    }

    #[test]
    fn cache_usage_crosses_as_inclusive_input() {
        let source: Value = serde_json::from_str(CACHE_MESSAGES_SAME).unwrap();
        let body: Value = serde_json::from_str(source["upstream_body"].as_str().unwrap()).unwrap();
        let chat =
            translate_response(Protocol::AnthropicMessages, Protocol::OpenAiChat, &body).unwrap();
        assert_eq!(chat["usage"]["prompt_tokens"], 20);
        assert_eq!(chat["usage"]["prompt_tokens_details"]["cached_tokens"], 5);
        assert_eq!(chat["usage"]["completion_tokens"], 9);
        assert_eq!(chat["usage"]["total_tokens"], 29);

        let responses = translate_response(
            Protocol::AnthropicMessages,
            Protocol::OpenAiResponses,
            &body,
        )
        .unwrap();
        assert_eq!(responses["usage"]["input_tokens"], 20);
        assert_eq!(
            responses["usage"]["input_tokens_details"]["cached_tokens"],
            5
        );
        assert_eq!(responses["usage"]["output_tokens"], 9);
        assert_eq!(responses["usage"]["total_tokens"], 29);

        let messages = translate_response(
            Protocol::AnthropicMessages,
            Protocol::AnthropicMessages,
            &body,
        )
        .unwrap();
        assert_eq!(messages["usage"]["input_tokens"], 12);
        assert_eq!(messages["usage"]["cache_creation_input_tokens"], 3);
        assert_eq!(messages["usage"]["cache_read_input_tokens"], 5);
        assert_eq!(messages["usage"]["output_tokens"], 9);
    }

    #[test]
    fn source_cache_write_moves_out_of_messages_input() {
        let chat = json!({
            "id": "chat-write",
            "model": "m",
            "choices": [{
                "index": 0,
                "message": {"role": "assistant", "content": "x"},
                "finish_reason": "stop"
            }],
            "usage": {
                "prompt_tokens": 100,
                "completion_tokens": 9,
                "prompt_tokens_details": {
                    "cached_tokens": 25,
                    "cache_creation_input_tokens": 40
                }
            }
        });
        let messages =
            translate_response(Protocol::OpenAiChat, Protocol::AnthropicMessages, &chat).unwrap();
        assert_eq!(messages["usage"]["input_tokens"], 35);
        assert_eq!(messages["usage"]["cache_creation_input_tokens"], 40);
        assert_eq!(messages["usage"]["cache_read_input_tokens"], 25);
        assert_eq!(messages["usage"]["output_tokens"], 9);

        let responses = json!({
            "id": "resp-write",
            "object": "response",
            "status": "completed",
            "model": "m",
            "output": [{
                "type": "message",
                "role": "assistant",
                "content": [{"type": "output_text", "text": "x", "annotations": []}]
            }],
            "usage": {
                "input_tokens": 100,
                "output_tokens": 9,
                "input_tokens_details": {
                    "cached_tokens": 25,
                    "cache_write_tokens": 40
                }
            }
        });
        let messages = translate_response(
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            &responses,
        )
        .unwrap();
        assert_eq!(messages["usage"]["input_tokens"], 35);
        assert_eq!(messages["usage"]["cache_creation_input_tokens"], 40);
        assert_eq!(messages["usage"]["cache_read_input_tokens"], 25);
        assert_eq!(messages["usage"]["output_tokens"], 9);
    }

    #[test]
    fn chat_cache_write_aliases_are_selected_once_for_messages() {
        let chat = |usage: Value| {
            json!({
                "id": "chat-write-alias",
                "model": "m",
                "choices": [{
                    "index": 0,
                    "message": {"role": "assistant", "content": "x"},
                    "finish_reason": "stop"
                }],
                "usage": usage
            })
        };
        let top_level = translate_response(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            &chat(json!({
                "prompt_tokens": 100,
                "completion_tokens": 9,
                "cache_creation_input_tokens": 12,
                "prompt_tokens_details": {
                    "cache_creation_input_tokens": 7,
                    "cache_write_tokens": 9
                }
            })),
        )
        .unwrap();
        assert_eq!(top_level["usage"]["cache_creation_input_tokens"], 12);
        assert_eq!(top_level["usage"]["input_tokens"], 88);

        let nested_alias = translate_response(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            &chat(json!({
                "prompt_tokens": 100,
                "completion_tokens": 9,
                "prompt_tokens_details": {"cache_write_tokens": 9}
            })),
        )
        .unwrap();
        assert_eq!(nested_alias["usage"]["cache_creation_input_tokens"], 9);
        assert_eq!(nested_alias["usage"]["input_tokens"], 91);
    }

    #[test]
    fn malformed_new_nested_cache_write_detail_is_unusable_not_invalid_usage() {
        let chat = |usage: Value| {
            json!({
                "id": "chat-write-bad",
                "model": "m",
                "choices": [{
                    "index": 0,
                    "message": {"role": "assistant", "content": "x"},
                    "finish_reason": "stop"
                }],
                "usage": usage
            })
        };
        let bad_primary = translate_response(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            &chat(json!({
                "prompt_tokens": 100,
                "completion_tokens": 9,
                "prompt_tokens_details": {
                    "cached_tokens": 25,
                    "cache_creation_input_tokens": "bad",
                    "cache_write_tokens": 40
                }
            })),
        )
        .unwrap();
        assert_eq!(bad_primary["usage"]["input_tokens"], 35);
        assert_eq!(bad_primary["usage"]["cache_creation_input_tokens"], 40);
        assert_eq!(bad_primary["usage"]["cache_read_input_tokens"], 25);

        let bad_only = translate_response(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            &chat(json!({
                "prompt_tokens": 100,
                "completion_tokens": 9,
                "prompt_tokens_details": {
                    "cached_tokens": 25,
                    "cache_write_tokens": "bad"
                }
            })),
        )
        .unwrap();
        assert_eq!(bad_only["usage"]["input_tokens"], 75);
        assert_eq!(bad_only["usage"]["cache_read_input_tokens"], 25);
        assert!(bad_only["usage"]
            .get("cache_creation_input_tokens")
            .is_none());

        let responses = json!({
            "id": "resp-write-bad",
            "object": "response",
            "status": "completed",
            "model": "m",
            "output": [{
                "type": "message",
                "role": "assistant",
                "content": [{"type": "output_text", "text": "x", "annotations": []}]
            }],
            "usage": {
                "input_tokens": 100,
                "output_tokens": 9,
                "input_tokens_details": {"cached_tokens": 25, "cache_write_tokens": "bad"}
            }
        });
        let bad_responses = translate_response(
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            &responses,
        )
        .unwrap();
        assert_eq!(bad_responses["usage"]["input_tokens"], 75);
        assert_eq!(bad_responses["usage"]["cache_read_input_tokens"], 25);
        assert!(bad_responses["usage"]
            .get("cache_creation_input_tokens")
            .is_none());
    }

    #[test]
    fn incompatible_cache_write_split_does_not_inflate_nonstream_source_total() {
        let chat = json!({
            "id": "chat-write-incompatible",
            "model": "m",
            "choices": [{
                "index": 0,
                "message": {"role": "assistant", "content": "x"},
                "finish_reason": "stop"
            }],
            "usage": {
                "prompt_tokens": 100,
                "completion_tokens": 9,
                "prompt_tokens_details": {"cached_tokens": 80, "cache_write_tokens": 30}
            }
        });
        let messages =
            translate_response(Protocol::OpenAiChat, Protocol::AnthropicMessages, &chat).unwrap();
        assert_eq!(messages["usage"]["input_tokens"], 20);
        assert_eq!(messages["usage"]["cache_read_input_tokens"], 80);
        assert!(messages["usage"]
            .get("cache_creation_input_tokens")
            .is_none());
        assert_eq!(messages["usage"]["output_tokens"], 9);

        let responses = json!({
            "id": "resp-write-incompatible",
            "object": "response",
            "status": "completed",
            "model": "m",
            "output": [{
                "type": "message",
                "role": "assistant",
                "content": [{"type": "output_text", "text": "x", "annotations": []}]
            }],
            "usage": {
                "input_tokens": 100,
                "output_tokens": 9,
                "input_tokens_details": {"cached_tokens": 80, "cache_write_tokens": 30}
            }
        });
        let messages = translate_response(
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            &responses,
        )
        .unwrap();
        assert_eq!(messages["usage"]["input_tokens"], 20);
        assert_eq!(messages["usage"]["cache_read_input_tokens"], 80);
        assert!(messages["usage"]
            .get("cache_creation_input_tokens")
            .is_none());
        assert_eq!(messages["usage"]["output_tokens"], 9);
    }

    #[test]
    fn finish_reasons_map_to_each_target_wire() {
        let chat_length = json!({
            "model": "m",
            "choices": [{"index": 0, "message": {"role": "assistant", "content": "x"}, "finish_reason": "length"}]
        });
        let messages = translate_response(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            &chat_length,
        )
        .unwrap();
        assert_eq!(messages["stop_reason"], "max_tokens");

        let responses = translate_response(
            Protocol::AnthropicMessages,
            Protocol::OpenAiResponses,
            &messages,
        )
        .unwrap();
        assert_eq!(responses["status"], "incomplete");
        assert_eq!(
            responses["incomplete_details"]["reason"],
            "max_output_tokens"
        );

        let chat_filter = json!({
            "model": "m",
            "choices": [{"index": 0, "message": {"role": "assistant", "content": "x"}, "finish_reason": "content_filter"}]
        });
        let messages = translate_response(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            &chat_filter,
        )
        .unwrap();
        assert_eq!(messages["stop_reason"], "refusal");

        let chat = translate_response(Protocol::AnthropicMessages, Protocol::OpenAiChat, &messages)
            .unwrap();
        assert_eq!(chat["choices"][0]["finish_reason"], "content_filter");
    }

    #[test]
    fn upstream_error_envelopes_are_not_successes() {
        let case: Value = serde_json::from_str(HTTP_200_ERROR_ENVELOPE).unwrap();
        let body: Value = serde_json::from_str(case["upstream_body"].as_str().unwrap()).unwrap();
        assert!(
            translate_response(Protocol::OpenAiChat, Protocol::AnthropicMessages, &body).is_err()
        );
    }

    fn expected_view(case: &Value) -> View {
        let expected = &case["expect"]["response"];
        let usage = expected["usage"]
            .as_object()
            .map(|usage| {
                usage
                    .iter()
                    .filter_map(|(key, value)| value.as_u64().map(|value| (key.clone(), value)))
                    .collect()
            })
            .unwrap_or_default();
        let tool_calls = expected["tool_calls"]
            .as_array()
            .map(|calls| {
                calls
                    .iter()
                    .map(|call| {
                        (
                            call["id"].as_str().unwrap_or_default().to_string(),
                            call["name"].as_str().unwrap_or_default().to_string(),
                            compact_arguments(&call["arguments"]),
                        )
                    })
                    .collect()
            })
            .unwrap_or_default();
        View {
            model: expected["model"].as_str().unwrap_or_default().to_string(),
            text: expected["text"].as_str().unwrap_or_default().to_string(),
            finish_reason: expected["finish_reason"]
                .as_str()
                .unwrap_or_default()
                .to_string(),
            tool_calls,
            usage,
        }
    }

    fn response_view(protocol: Protocol, body: &Value) -> View {
        let mut view = View {
            model: body["model"].as_str().unwrap_or_default().to_string(),
            text: String::new(),
            finish_reason: String::new(),
            tool_calls: Vec::new(),
            usage: std::collections::BTreeMap::new(),
        };
        match protocol {
            Protocol::OpenAiChat => {
                let choice = &body["choices"][0];
                let message = &choice["message"];
                view.text = message["content"].as_str().unwrap_or_default().to_string();
                if let Some(calls) = message["tool_calls"].as_array() {
                    view.tool_calls = calls
                        .iter()
                        .map(|call| {
                            (
                                call["id"].as_str().unwrap_or_default().to_string(),
                                call["function"]["name"]
                                    .as_str()
                                    .unwrap_or_default()
                                    .to_string(),
                                call["function"]["arguments"]
                                    .as_str()
                                    .unwrap_or_default()
                                    .to_string(),
                            )
                        })
                        .collect();
                }
                view.finish_reason = choice["finish_reason"]
                    .as_str()
                    .unwrap_or_default()
                    .to_string();
                let usage = &body["usage"];
                insert_count(&mut view.usage, "input", &usage["prompt_tokens"]);
                insert_count(
                    &mut view.usage,
                    "cached",
                    &usage["prompt_tokens_details"]["cached_tokens"],
                );
                insert_count(&mut view.usage, "output", &usage["completion_tokens"]);
                insert_count(
                    &mut view.usage,
                    "reasoning",
                    &usage["completion_tokens_details"]["reasoning_tokens"],
                );
                insert_count(&mut view.usage, "total", &usage["total_tokens"]);
            }
            Protocol::OpenAiResponses => {
                if let Some(output) = body["output"].as_array() {
                    for item in output {
                        match item["type"].as_str() {
                            Some("message") => {
                                if let Some(content) = item["content"].as_array() {
                                    for part in content {
                                        view.text
                                            .push_str(part["text"].as_str().unwrap_or_default());
                                        if part["type"] == "refusal" {
                                            view.text.push_str(
                                                part["refusal"].as_str().unwrap_or_default(),
                                            );
                                        }
                                    }
                                }
                            }
                            Some("function_call") => {
                                view.tool_calls.push((
                                    item["call_id"].as_str().unwrap_or_default().to_string(),
                                    item["name"].as_str().unwrap_or_default().to_string(),
                                    item["arguments"].as_str().unwrap_or_default().to_string(),
                                ));
                            }
                            _ => {}
                        }
                    }
                }
                view.finish_reason = body["status"].as_str().unwrap_or_default().to_string();
                let usage = &body["usage"];
                insert_count(&mut view.usage, "input", &usage["input_tokens"]);
                insert_count(
                    &mut view.usage,
                    "cached",
                    &usage["input_tokens_details"]["cached_tokens"],
                );
                insert_count(&mut view.usage, "output", &usage["output_tokens"]);
                insert_count(
                    &mut view.usage,
                    "reasoning",
                    &usage["output_tokens_details"]["reasoning_tokens"],
                );
                insert_count(&mut view.usage, "total", &usage["total_tokens"]);
            }
            Protocol::AnthropicMessages => {
                if let Some(content) = body["content"].as_array() {
                    for block in content {
                        match block["type"].as_str() {
                            Some("text") => {
                                view.text
                                    .push_str(block["text"].as_str().unwrap_or_default());
                            }
                            Some("tool_use") => {
                                view.tool_calls.push((
                                    block["id"].as_str().unwrap_or_default().to_string(),
                                    block["name"].as_str().unwrap_or_default().to_string(),
                                    compact_arguments(&block["input"]),
                                ));
                            }
                            _ => {}
                        }
                    }
                }
                view.finish_reason = body["stop_reason"].as_str().unwrap_or_default().to_string();
                let usage = &body["usage"];
                insert_count(&mut view.usage, "input", &usage["input_tokens"]);
                insert_count(&mut view.usage, "cached", &usage["cache_read_input_tokens"]);
                insert_count(
                    &mut view.usage,
                    "cache_write",
                    &usage["cache_creation_input_tokens"],
                );
                insert_count(&mut view.usage, "output", &usage["output_tokens"]);
            }
            Protocol::Gemini | Protocol::Ollama => unreachable!(),
        }
        view
    }

    fn insert_count(
        target: &mut std::collections::BTreeMap<String, u64>,
        key: &str,
        value: &Value,
    ) {
        if let Some(value) = value.as_u64() {
            target.insert(key.to_string(), value);
        }
    }

    fn compact_arguments(value: &Value) -> String {
        match value {
            Value::String(text) => text.clone(),
            other => other.to_string(),
        }
    }

    fn gemini_body(parts: Value) -> Value {
        json!({
            "candidates": [{
                "content": {"role": "model", "parts": parts},
                "finishReason": "STOP",
            }],
            "usageMetadata": {
                "promptTokenCount": 1,
                "candidatesTokenCount": 1,
                "thoughtsTokenCount": 0,
            },
        })
    }

    #[test]
    fn gemini_signatures_stay_on_their_visible_or_tool_part() {
        let visible = gemini_body(json!([
            {"text": "visible", "thoughtSignature": "TEXT_SIG"},
        ]));
        let converted = translate_response(Protocol::Gemini, Protocol::Gemini, &visible).unwrap();
        assert_eq!(
            converted["candidates"][0]["content"]["parts"][0],
            json!({"text": "visible", "thoughtSignature": "TEXT_SIG"})
        );

        let tool = gemini_body(json!([{
            "functionCall": {"id": "call_1", "name": "echo", "args": {"text": "hi"}},
            "thoughtSignature": "CALL_SIG",
        }]));
        let converted = translate_response(Protocol::Gemini, Protocol::Gemini, &tool).unwrap();
        let part = &converted["candidates"][0]["content"]["parts"][0];
        assert_eq!(part["functionCall"]["name"], "echo");
        assert_eq!(part["thoughtSignature"], "CALL_SIG");

        let thinking = gemini_body(json!([
            {"text": "hidden", "thought": true, "thoughtSignature": "THINK_SIG"},
        ]));
        let converted = translate_response(Protocol::Gemini, Protocol::Gemini, &thinking).unwrap();
        assert_eq!(
            converted["candidates"][0]["content"]["parts"][0],
            json!({"text": "hidden", "thought": true, "thoughtSignature": "THINK_SIG"})
        );

        for target in [
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            Protocol::Ollama,
        ] {
            let text_error =
                translate_response(Protocol::Gemini, target, &visible).expect_err("text signature");
            assert!(
                text_error.to_string().contains("signature")
                    && text_error.to_string().contains("text"),
                "{target:?}: {text_error}"
            );
            let tool_error =
                translate_response(Protocol::Gemini, target, &tool).expect_err("tool signature");
            assert!(
                tool_error.to_string().contains("signature")
                    && tool_error.to_string().contains("tool"),
                "{target:?}: {tool_error}"
            );
        }
    }

    #[test]
    fn responses_target_restores_the_selected_attempt_tool_namespace() {
        let chat = json!({
            "id": "chat-ns",
            "model": "m",
            "choices": [{
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": "done",
                    "tool_calls": [
                        {
                            "id": "call_a",
                            "type": "function",
                            "function": {"name": "alias_lookup", "arguments": "{\"q\":1}"}
                        },
                        {
                            "id": "call_b",
                            "type": "function",
                            "function": {"name": "alias_unknown", "arguments": "{}"}
                        },
                        {
                            "id": "call_c",
                            "type": "function",
                            "function": {"name": "plain_call", "arguments": "{}"}
                        }
                    ]
                },
                "finish_reason": "tool_calls"
            }]
        });
        let selected = {
            let mut map = ToolNameMap::default();
            map.insert(
                "alias_lookup".to_string(),
                "synthetic_namespace".to_string(),
                "lookup".to_string(),
            );
            map
        };
        assert_eq!(
            selected.alias("synthetic_namespace", "lookup"),
            Some("alias_lookup")
        );
        assert_eq!(
            selected.iter().collect::<Vec<_>>(),
            vec![("alias_lookup", "synthetic_namespace", "lookup")]
        );

        let responses = translate_response_with_tool_names(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            &chat,
            &selected,
        )
        .expect("mapped conversion");
        let output = responses["output"].as_array().unwrap();
        assert_eq!(output[1]["name"], "lookup");
        assert_eq!(output[1]["namespace"], "synthetic_namespace");
        assert_eq!(output[2]["name"], "alias_unknown");
        assert!(output[2].get("namespace").is_none());
        assert_eq!(output[3]["name"], "plain_call");
        assert!(output[3].get("namespace").is_none());

        // An unselected attempt's map must not rewrite this attempt's names.
        let other = {
            let mut map = ToolNameMap::default();
            map.insert(
                "alias_other".to_string(),
                "other_namespace".to_string(),
                "other".to_string(),
            );
            map
        };
        let other = translate_response_with_tool_names(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            &chat,
            &other,
        )
        .expect("other attempt conversion");
        let output = other["output"].as_array().unwrap();
        assert_eq!(output[1]["name"], "alias_lookup");
        assert!(output[1].get("namespace").is_none());

        // The existing entry point and a non-Responses target never restore.
        let plain = translate_response(Protocol::OpenAiChat, Protocol::OpenAiResponses, &chat)
            .expect("plain conversion");
        assert_eq!(plain["output"][1]["name"], "alias_lookup");
        assert!(plain["output"][1].get("namespace").is_none());
        let chat_target = translate_response_with_tool_names(
            Protocol::OpenAiChat,
            Protocol::OpenAiChat,
            &chat,
            &selected,
        )
        .expect("same-protocol conversion");
        assert_eq!(
            chat_target["choices"][0]["message"]["tool_calls"][0]["function"]["name"],
            "alias_lookup"
        );

        // The event-level complete response entry points carry the same map.
        let raw = serde_json::to_vec(&chat).unwrap();
        let events = decode_response_events(Protocol::OpenAiChat, &raw).unwrap();
        let encoded =
            encode_response_events_with_tool_names(Protocol::OpenAiResponses, &events, &selected)
                .unwrap();
        let encoded: Value = serde_json::from_slice(&encoded).unwrap();
        assert_eq!(encoded["output"][1]["name"], "lookup");
        assert_eq!(encoded["output"][1]["namespace"], "synthetic_namespace");
        let encoded = encode_response_events_with_context_and_tool_names(
            Protocol::OpenAiResponses,
            &events,
            &ResponseEncodeContext::default(),
            &selected,
        )
        .unwrap();
        let encoded: Value = serde_json::from_slice(&encoded).unwrap();
        assert_eq!(encoded["output"][1]["name"], "lookup");
        assert_eq!(encoded["output"][1]["namespace"], "synthetic_namespace");
    }

    #[test]
    fn native_responses_namespace_wins_over_the_attempt_map() {
        let responses = json!({
            "id": "resp_ns",
            "object": "response",
            "status": "completed",
            "model": "m",
            "output": [{
                "type": "function_call",
                "id": "fc_1",
                "call_id": "call_a",
                "name": "lookup",
                "namespace": "synthetic_namespace",
                "arguments": "{\"q\":1}",
                "status": "completed"
            }]
        });
        let selected = {
            let mut map = ToolNameMap::default();
            map.insert(
                "lookup".to_string(),
                "other_namespace".to_string(),
                "other_name".to_string(),
            );
            map
        };
        for map in [&selected, &ToolNameMap::default()] {
            let translated = translate_response_with_tool_names(
                Protocol::OpenAiResponses,
                Protocol::OpenAiResponses,
                &responses,
                map,
            )
            .expect("native namespace conversion");
            assert_eq!(translated["output"][0]["name"], "lookup");
            assert_eq!(translated["output"][0]["namespace"], "synthetic_namespace");
        }

        let chat = translate_response_with_tool_names(
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            &responses,
            &selected,
        )
        .expect("namespace drops on Chat");
        assert_eq!(
            chat["choices"][0]["message"]["tool_calls"][0]["function"]["name"],
            "lookup"
        );
        assert!(
            chat["choices"][0]["message"]["tool_calls"][0]
                .get("namespace")
                .is_none(),
            "Chat has no namespace member"
        );

        let mut invalid = responses.clone();
        invalid["output"][0]["namespace"] = json!(1);
        assert!(
            translate_response(
                Protocol::OpenAiResponses,
                Protocol::OpenAiResponses,
                &invalid
            )
            .is_err(),
            "a non-string namespace is still rejected"
        );
    }
}
