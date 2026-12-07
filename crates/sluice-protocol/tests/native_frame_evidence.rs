// SPDX-License-Identifier: Apache-2.0
//! Parity tests for the raw-derived native frame facts.
//!
//! Every case below is read from the existing Go baseline:
//! `nativeAnswerBranch`/`nativeDroppedToolFrame` in
//! `internal/gateway/answer_timing.go`, the Go facts adapter in
//! `native_stream_codec.go`, and `parseNativeTerminalReasoning` in
//! `native_relay.go`.

use serde_json::Value;
use sluice_protocol::adapter::{project_native_frame, NativeFrameContext, NativeFrameEvidence};
use sluice_protocol::Protocol;

fn project<'a>(protocol: Protocol, value: &'a Value) -> NativeFrameEvidence<'a> {
    project_native_frame(
        value,
        NativeFrameContext {
            protocol,
            event: None,
            terminal: false,
        },
    )
}

fn project_terminal<'a>(protocol: Protocol, value: &'a Value) -> NativeFrameEvidence<'a> {
    project_native_frame(
        value,
        NativeFrameContext {
            protocol,
            event: None,
            terminal: true,
        },
    )
}

fn parse(body: &str) -> Value {
    serde_json::from_str(body).expect("test fixture is JSON")
}

fn branch(protocol: Protocol, body: &str) -> Option<i64> {
    project(protocol, &parse(body)).answer_branch
}

fn dropped(protocol: Protocol, body: &str) -> bool {
    project(protocol, &parse(body)).dropped_tool
}

fn reasoning(protocol: Protocol, body: &str) -> Vec<(String, u64, String, Protocol)> {
    let value = parse(body);
    project_terminal(protocol, &value)
        .terminal_reasoning
        .into_iter()
        .map(|item| {
            (
                item.id.to_string(),
                item.item_index,
                item.encrypted_content.to_string(),
                item.origin,
            )
        })
        .collect()
}

#[test]
fn chat_and_gemini_branch_distinguishes_unknown_from_zero() {
    for (protocol, key) in [
        (Protocol::OpenAiChat, "choices"),
        (Protocol::Gemini, "candidates"),
    ] {
        for (body, want) in [
            (format!(r#"{{"{key}":[{{"index":0}}]}}"#), Some(0)),
            (format!(r#"{{"{key}":[{{"index":7}}]}}"#), Some(7)),
            // A single branch with no index is the implicit branch zero.
            (format!(r#"{{"{key}":[{{}}]}}"#), Some(0)),
            (format!(r#"{{"{key}":[]}}"#), None),
            (format!(r#"{{"{key}":[null]}}"#), None),
            (format!(r#"{{"{key}":[{{"index":null}}]}}"#), None),
            (format!(r#"{{"{key}":[{{"index":-1}}]}}"#), None),
            (format!(r#"{{"{key}":[{{"index":0.5}}]}}"#), None),
            (format!(r#"{{"{key}":[{{"index":"0"}}]}}"#), None),
            (format!(r#"{{"{key}":[{{"index":0}},5]}}"#), None),
            (format!(r#"{{"{key}":[5]}}"#), None),
            (format!(r#"{{"{key}":"x"}}"#), None),
            // Two entries are not one answer branch even when the indexes
            // happen to agree.
            (
                format!(r#"{{"{key}":[{{"index":0}},{{"index":0}}]}}"#),
                None,
            ),
            (format!(r#"{{"{key}":{{}}}}"#), None),
            (format!(r#"{{"{key}":null}}"#), None),
        ] {
            assert_eq!(branch(protocol, &body), want, "{protocol:?} fixture {body}");
        }
    }
}

#[test]
fn responses_branch_requires_an_explicit_output_index() {
    for (body, want) in [
        (r#"{"output_index":0}"#, Some(0)),
        (r#"{"output_index":3}"#, Some(3)),
        (r#"{"output_index":0,"choices":[{"index":3}]}"#, Some(0)),
        (r#"{}"#, None),
        (r#"{"output_index":null}"#, None),
        (r#"{"output_index":-1}"#, None),
        (r#"{"output_index":0.5}"#, None),
        (r#"{"output_index":"0"}"#, None),
        (r#"{"choices":[{"index":0}]}"#, None),
        ("null", None),
        ("[]", None),
    ] {
        assert_eq!(
            branch(Protocol::OpenAiResponses, body),
            want,
            "responses fixture {body}"
        );
    }
}

#[test]
fn messages_and_ollama_are_one_sequential_branch() {
    for protocol in [Protocol::AnthropicMessages, Protocol::Ollama] {
        assert_eq!(branch(protocol, "null"), Some(0));
        assert_eq!(branch(protocol, r#"{"choices":[{"index":3}]}"#), Some(0));
        assert_eq!(branch(protocol, r#"{"candidates":[{"index":2}]}"#), Some(0));
    }
}

#[test]
fn chat_dropped_tool_covers_empty_and_non_text_fragments() {
    for (body, want) in [
        (
            r#"{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":""}}]}}]}"#,
            true,
        ),
        (
            r#"{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0}]}}]}"#,
            true,
        ),
        (
            r#"{"choices":[{"index":0,"delta":{"tool_calls":[]}}]}"#,
            false,
        ),
        (
            r#"{"choices":[{"index":0,"delta":{"tool_calls":null}}]}"#,
            false,
        ),
        (
            r#"{"choices":[{"index":0,"delta":{"tool_calls":{}}}]}"#,
            true,
        ),
        (
            r#"{"choices":[{"index":0,"delta":{"function_call":{}}}]}"#,
            true,
        ),
        (
            r#"{"choices":[{"index":0,"delta":{"function_call":null}}]}"#,
            false,
        ),
        (r#"{"choices":[{"index":0,"delta":{"audio":{}}}]}"#, true),
        (r#"{"choices":[{"index":0,"delta":{"audio":null}}]}"#, false),
        (r#"{"choices":[{"index":0}]}"#, false),
        (r#"{"choices":[{"index":0,"delta":null}]}"#, false),
        (r#"{"choices":[{"index":0,"delta":"text"}]}"#, false),
        (r#"{"choices":[]}"#, false),
        (r#"{"choices":null}"#, false),
        (r#"{"choices":{}}"#, false),
        // A malformed element makes the Go array decode fail as a whole, so a
        // tool in another element does not establish the fact.
        (
            r#"{"choices":[5,{"index":0,"delta":{"tool_calls":[{"index":0}]}}]}"#,
            false,
        ),
        (
            r#"{"choices":[{"index":0},{"index":1,"delta":{"tool_calls":[{"index":0}]}}]}"#,
            true,
        ),
        (r#"{"choices":[null]}"#, false),
        ("null", false),
        ("[]", false),
    ] {
        assert_eq!(
            dropped(Protocol::OpenAiChat, body),
            want,
            "chat fixture {body}"
        );
    }
}

#[test]
fn messages_dropped_tool_is_only_the_argument_delta_shape() {
    for (body, want) in [
        (
            r#"{"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":""}}"#,
            true,
        ),
        (
            r#"{"type":"content_block_delta","delta":{"type":"text_delta","text":""}}"#,
            false,
        ),
        (
            r#"{"type":"content_block_start","delta":{"type":"input_json_delta","partial_json":""}}"#,
            false,
        ),
        (r#"{"type":"content_block_delta"}"#, false),
        (r#"{"type":"content_block_delta","delta":null}"#, false),
        (
            r#"{"type":"content_block_delta","delta":{"type":"input_json_delta"}}"#,
            true,
        ),
        (
            r#"{"type":"content_block_delta","delta":{"type":5}}"#,
            false,
        ),
        ("null", false),
        ("[]", false),
    ] {
        assert_eq!(
            dropped(Protocol::AnthropicMessages, body),
            want,
            "messages fixture {body}"
        );
    }
}

#[test]
fn responses_dropped_tool_covers_dropped_arguments_and_output_items() {
    for (body, want) in [
        (
            r#"{"type":"response.function_call_arguments.delta","output_index":1,"delta":""}"#,
            true,
        ),
        (
            r#"{"type":"response.function_call_arguments.done","arguments":""}"#,
            true,
        ),
        (r#"{"type":"response.function_call_arguments."}"#, true),
        (r#"{"type":"response.function_call_argument.delta"}"#, false),
        (r#"{"type":"response.output_item.done","item":null}"#, true),
        (
            r#"{"type":"response.output_item.done","item":{"type":"message","content":[]}}"#,
            false,
        ),
        (
            r#"{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_text","text":"answer"}]}}"#,
            false,
        ),
        (
            r#"{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_text","text":""}]}}"#,
            false,
        ),
        (
            r#"{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_text"}]}}"#,
            true,
        ),
        (
            r#"{"type":"response.output_item.done","item":{"type":"message","content":[null]}}"#,
            true,
        ),
        (
            r#"{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"refusal","refusal":""}]}}"#,
            false,
        ),
        (
            r#"{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"refusal","refusal":"no"}]}}"#,
            false,
        ),
        (
            r#"{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_audio","data":"x"}]}}"#,
            true,
        ),
        (
            r#"{"type":"response.output_item.done","item":{"type":"message","content":null}}"#,
            true,
        ),
        (
            r#"{"type":"response.output_item.done","item":{"type":"message","content":{}}}"#,
            true,
        ),
        (
            r#"{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_text","text":null}]}}"#,
            true,
        ),
        (
            r#"{"type":"response.output_item.done","item":{"type":"reasoning","summary":[{"type":"summary_text","text":"think"}]}}"#,
            false,
        ),
        (
            r#"{"type":"response.output_item.done","item":{"type":"reasoning","content":[{"type":"reasoning_text","text":"think"}]}}"#,
            false,
        ),
        (
            r#"{"type":"response.output_item.done","item":{"type":"reasoning","content":[{"type":"text","text":"think"}]}}"#,
            false,
        ),
        (
            r#"{"type":"response.output_item.done","item":{"type":"reasoning","content":[{"type":"text"}]}}"#,
            true,
        ),
        (
            r#"{"type":"response.output_item.done","item":{"type":"reasoning","summary":[{"type":"image","text":"x"}]}}"#,
            true,
        ),
        (
            r#"{"type":"response.output_item.done","item":{"type":"future_output","id":"x"}}"#,
            true,
        ),
        (r#"{"type":"response.output_item.done","item":5}"#, true),
        (
            r#"{"type":"response.completed","response":{"output":null}}"#,
            true,
        ),
        (
            r#"{"type":"response.completed","response":{"output":{}}}"#,
            true,
        ),
        (
            r#"{"type":"response.completed","response":{"output":[{"type":"function_call","name":"f","arguments":""}]}}"#,
            true,
        ),
        (
            r#"{"type":"response.completed","response":{"output":[{"type":"message","content":[{"type":"output_text","text":"answer"}]},{"type":"reasoning","summary":[]}]}}"#,
            false,
        ),
        (r#"{"type":"response.completed","response":null}"#, false),
        (r#"{"type":"response.completed"}"#, false),
        (
            r#"{"type":"response.completed","item":{"type":"message","content":[]},"response":{"output":[{"type":"function_call"}]}}"#,
            true,
        ),
    ] {
        assert_eq!(
            dropped(Protocol::OpenAiResponses, body),
            want,
            "responses fixture {body}"
        );
    }
}

#[test]
fn gemini_and_ollama_never_report_dropped_tool_output() {
    for protocol in [Protocol::Gemini, Protocol::Ollama] {
        for body in [
            r#"{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0}]}}]}"#,
            r#"{"type":"response.function_call_arguments.delta","delta":""}"#,
            r#"{"type":"content_block_delta","delta":{"type":"input_json_delta"}}"#,
            r#"{"candidates":[{"content":{"parts":[{"functionCall":{"name":"f","args":{}}}]}}]}"#,
        ] {
            assert!(!dropped(protocol, body), "{protocol:?} fixture {body}");
        }
    }
}

#[test]
fn terminal_reasoning_keeps_original_index_id_value_and_origin() {
    let body = r#"{"type":"response.completed","response":{"output":[
        {"type":"message","id":"msg_1","content":[{"type":"output_text","text":"answer"}]},
        {"type":"reasoning","id":"rs_1","encrypted_content":"sealed-1"},
        {"type":"function_call","id":"fc_1","name":"f","arguments":"{}"},
        {"type":"reasoning","id":"rs_2","encrypted_content":"sealed-2"}
    ]}}"#;
    assert_eq!(
        reasoning(Protocol::OpenAiResponses, body),
        vec![
            (
                "rs_1".to_string(),
                1,
                "sealed-1".to_string(),
                Protocol::OpenAiResponses
            ),
            (
                "rs_2".to_string(),
                3,
                "sealed-2".to_string(),
                Protocol::OpenAiResponses
            ),
        ]
    );
}

#[test]
fn terminal_reasoning_is_only_extracted_for_terminal_responses() {
    let body = r#"{"type":"response.completed","response":{"output":[
        {"type":"reasoning","id":"rs_1","encrypted_content":"sealed"}
    ]}}"#;
    let value = parse(body);
    assert!(project_native_frame(
        &value,
        NativeFrameContext {
            protocol: Protocol::OpenAiResponses,
            event: None,
            // The source decoder has not marked this frame terminal.
            terminal: false,
        },
    )
    .terminal_reasoning
    .is_empty());
    for protocol in [
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        Protocol::Gemini,
        Protocol::Ollama,
    ] {
        assert!(
            project_terminal(protocol, &value)
                .terminal_reasoning
                .is_empty(),
            "{protocol:?} must not project Responses terminal reasoning"
        );
    }
}

#[test]
fn terminal_reasoning_skips_incomplete_items_but_never_filters_seen_ids() {
    let body = r#"{"response":{"output":[
        {"type":"reasoning"},
        {"type":"reasoning","id":"rs_empty_id","encrypted_content":""},
        {"type":"reasoning","id":"","encrypted_content":"sealed"},
        {"type":"reasoning","id":null,"encrypted_content":"sealed"},
        {"type":"reasoning","id":"rs_1","encrypted_content":null},
        {"type":"reasoning","id":"rs_2","encrypted_content":"sealed"}
    ]}}"#;
    // `rs_2` is deliberately an id the caller might never have seen. This
    // module still reports it: filtering and event injection stay with Go.
    assert_eq!(
        reasoning(Protocol::OpenAiResponses, body),
        vec![(
            "rs_2".to_string(),
            5,
            "sealed".to_string(),
            Protocol::OpenAiResponses
        )]
    );
}

#[test]
fn terminal_reasoning_rejects_the_whole_snapshot_on_a_bad_member() {
    for body in [
        // A non-object output entry fails the Go slice decode.
        r#"{"response":{"output":[{"type":"reasoning","id":"rs_1","encrypted_content":"sealed"},5]}}"#,
        // A present field with the wrong JSON type fails the Go struct decode,
        // even before the item is known to be a reasoning item.
        r#"{"response":{"output":[{"type":"reasoning","id":"rs_1","encrypted_content":"sealed"},{"type":"message","id":5}]}}"#,
        r#"{"response":{"output":[{"type":"reasoning","id":"rs_1","encrypted_content":"sealed"},{"type":5}]}}"#,
        r#"{"response":{"output":{"type":"reasoning"}}}"#,
        r#"{"response":[]}"#,
        "[]",
    ] {
        assert!(
            reasoning(Protocol::OpenAiResponses, body).is_empty(),
            "fixture must produce no partial reasoning: {body}"
        );
    }
}

#[test]
fn terminal_reasoning_tolerates_null_snapshots() {
    for body in [
        "null",
        r#"{"response":null}"#,
        r#"{"response":{"output":null}}"#,
        r#"{"response":{"output":[]}}"#,
        r#"{"response":{"output":[null]}}"#,
    ] {
        assert!(
            reasoning(Protocol::OpenAiResponses, body).is_empty(),
            "fixture has no reasoning items: {body}"
        );
    }
}

#[test]
fn source_event_and_context_event_are_preserved() {
    for (protocol, body, want) in [
        (
            Protocol::OpenAiChat,
            r#"{"object":"chat.completion.chunk"}"#,
            None,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"type":"content_block_delta"}"#,
            Some("content_block_delta"),
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"type":"response.output_text.delta"}"#,
            Some("response.output_text.delta"),
        ),
        (Protocol::Gemini, r#"{"candidates":[]}"#, None),
        (Protocol::Ollama, r#"{"done":false}"#, None),
        (Protocol::AnthropicMessages, r#"{}"#, None),
        (Protocol::OpenAiResponses, r#"{"type":null}"#, None),
        (Protocol::OpenAiResponses, r#"{"type":5}"#, None),
    ] {
        let value = parse(body);
        let evidence = project_native_frame(
            &value,
            NativeFrameContext {
                protocol,
                event: Some("wire.event.name"),
                terminal: false,
            },
        );
        assert_eq!(evidence.protocol, protocol);
        assert_eq!(evidence.event, Some("wire.event.name"));
        assert_eq!(evidence.source_event, want, "fixture {body}");
    }
}

#[test]
fn non_object_frames_still_establish_the_safe_defaults() {
    for body in ["null", "[]", "\"text\"", "5", "true"] {
        let value = parse(body);
        for protocol in [
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            Protocol::OpenAiResponses,
            Protocol::Gemini,
            Protocol::Ollama,
        ] {
            let evidence = project_terminal(protocol, &value);
            assert_eq!(evidence.protocol, protocol);
            assert_eq!(evidence.event, None);
            assert_eq!(evidence.source_event, None);
            assert!(!evidence.dropped_tool);
            assert!(evidence.terminal_reasoning.is_empty());
            assert!(evidence.recovered);
            match protocol {
                Protocol::AnthropicMessages | Protocol::Ollama => {
                    assert_eq!(evidence.answer_branch, Some(0));
                }
                Protocol::OpenAiChat | Protocol::OpenAiResponses | Protocol::Gemini => {
                    assert_eq!(evidence.answer_branch, None);
                }
            }
        }
    }
}

#[test]
fn a_verified_success_frame_is_the_whole_recovery_fact() {
    // The existing production classifier has no vendor recovery rule and always
    // returns its ordinary candidate coverage for a verified success. This
    // module reports only the verified-success fact; it never maps a class mask.
    for (protocol, body) in [
        (Protocol::OpenAiChat, r#"{"choices":[]}"#),
        (Protocol::AnthropicMessages, r#"{"type":"ping"}"#),
        (
            Protocol::OpenAiResponses,
            r#"{"type":"response.completed","response":{"output":[]}}"#,
        ),
        (Protocol::Gemini, r#"{"candidates":[]}"#),
        (Protocol::Ollama, r#"{"done":true}"#),
    ] {
        assert!(project(protocol, &parse(body)).recovered);
        assert!(project_terminal(protocol, &parse(body)).recovered);
    }
}
