// SPDX-License-Identifier: Apache-2.0
//! Chat output-image conversion regressions.
//!
//! A Chat response can carry generated images through `message.images`,
//! `delta.images`, or an `image_url` content part. Responses receives a carried
//! inline image as a real `image_generation_call`; Messages and every source
//! the decoder cannot carry (an unsupported inline format, `http://` or an
//! HTTPS reference) receive one fixed text notice. The base64 payload and the
//! source URL never become text.

use serde_json::{json, Value};
use sluice_protocol::cross_response::translate_response;
use sluice_protocol::cross_stream::{ParsedFrame, StreamTranslator};
use sluice_protocol::response_events::{
    decode_response_events, decode_response_events_cross, decode_response_events_with_chat_images,
    ResponsePartKind,
};
use sluice_protocol::Protocol;

const PNG: &str = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==";
const PNG_TWO: &str =
    "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=";
const GIF: &str = "R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7";
const AVIF: &str = "U1lOVEhFVElDLUFWSUY=";
const NOTICE: &str = "An image was generated, but this interface cannot return it.";
const HTTPS: &str = "https://images.example.test/generated.png?sig=one";

fn data_url(payload: &str) -> String {
    format!("data:image/png;base64,{payload}")
}

fn typed_data_url(media_type: &str, payload: &str) -> String {
    format!("data:{media_type};base64,{payload}")
}

fn typed_image_part(media_type: &str, payload: &str) -> Value {
    json!({"type":"image_url","image_url":{"url":typed_data_url(media_type, payload)}})
}

fn image_part(payload: &str) -> Value {
    json!({"type":"image_url","image_url":{"url":data_url(payload)}})
}

fn chat_body(message: Value, finish: &str) -> Value {
    json!({
        "id": "chat_image",
        "object": "chat.completion",
        "created": 1,
        "model": "wire-model",
        "choices": [{"index": 0, "message": message, "finish_reason": finish}],
        "usage": {"prompt_tokens": 7, "completion_tokens": 3, "total_tokens": 10},
    })
}

fn translated(target: Protocol, body: &Value) -> Value {
    translate_response(Protocol::OpenAiChat, target, body).expect("Chat image conversion")
}

fn output_images(output: &Value) -> Vec<&Value> {
    output
        .as_array()
        .expect("output array")
        .iter()
        .filter(|item| item["type"] == "image_generation_call")
        .collect()
}

fn text_of(output: &Value) -> String {
    output
        .as_array()
        .expect("output array")
        .iter()
        .filter(|item| item["type"] == "message")
        .flat_map(|item| item["content"].as_array().into_iter().flatten())
        .filter_map(|part| part["text"].as_str())
        .collect::<Vec<_>>()
        .join("")
}

fn messages_text(body: &Value) -> String {
    body["content"]
        .as_array()
        .expect("Messages content array")
        .iter()
        .filter(|block| block["type"] == "text")
        .filter_map(|block| block["text"].as_str())
        .collect::<Vec<_>>()
        .join("")
}

fn assert_no_payload(body: &Value, payload: &str, url: &str) {
    let rendered = body.to_string();
    assert!(
        !rendered.contains(payload),
        "base64 payload leaked: {rendered}"
    );
    assert!(!rendered.contains(url), "source URL leaked: {rendered}");
}

#[test]
fn strict_same_wire_chat_keeps_rejecting_assistant_images() {
    let body = chat_body(
        json!({
            "role":"assistant",
            "content":[{"type":"text","text":"Here"}, image_part(PNG)],
        }),
        "stop",
    );
    decode_response_events(Protocol::OpenAiChat, body.to_string().as_bytes())
        .expect_err("same-wire Chat must keep its strict assistant shape");
    let body = chat_body(
        json!({
            "role":"assistant",
            "content":"Here",
            "images":[{"type":"image_url","image_url":{"url":HTTPS}}],
        }),
        "stop",
    );
    decode_response_events(Protocol::OpenAiChat, body.to_string().as_bytes())
        .expect_err("same-wire Chat must keep rejecting message.images");
}

#[test]
fn strict_chat_keeps_rejecting_annotations_in_an_image_free_refusal_array() {
    let body = chat_body(
        json!({"role":"assistant","content":[
            {"type":"refusal","refusal":"No"},
            {"type":"text","text":"Here","annotations":[]},
        ]}),
        "stop",
    )
    .to_string();
    for decode in [
        decode_response_events,
        decode_response_events_with_chat_images,
    ] {
        decode(Protocol::OpenAiChat, body.as_bytes()).expect_err("strict legacy refusal shape");
    }
}

#[test]
fn cross_decode_admits_images_with_normal_cross_wire_tolerance() {
    let body = chat_body(
        json!({"role":"assistant","content":"Here","future_message":true,
            "images":[image_part(PNG)]}),
        "stop",
    );
    let events = decode_response_events_cross(Protocol::OpenAiChat, body.to_string().as_bytes())
        .expect("cross Chat image decode");
    assert_eq!(
        events
            .parts
            .iter()
            .filter(|part| part.kind == ResponsePartKind::Image)
            .count(),
        1
    );
}

#[test]
fn chat_message_images_become_responses_image_generation_calls() {
    let body = chat_body(
        json!({"role":"assistant","content":"Here it is","images":[image_part(PNG)]}),
        "stop",
    );
    let response = translated(Protocol::OpenAiResponses, &body);
    let output = &response["output"];
    assert_eq!(output[0]["type"], "message");
    assert_eq!(output[0]["content"][0]["text"], "Here it is");
    let images = output_images(output);
    assert_eq!(images.len(), 1);
    assert_eq!(images[0]["status"], "completed");
    assert_eq!(images[0]["result"], PNG);
    assert!(images[0]["id"]
        .as_str()
        .is_some_and(|id| id.starts_with("ig_")));
    assert_eq!(response["usage"]["input_tokens"], 7);
    assert_eq!(response["usage"]["output_tokens"], 3);
}

#[test]
fn content_image_parts_keep_text_and_multiple_images_in_order() {
    let body = chat_body(
        json!({
            "role":"assistant",
            "content":[
                {"type":"text","text":"one"},
                image_part(PNG),
                {"type":"text","text":"two"},
                image_part(PNG_TWO),
            ],
        }),
        "stop",
    );
    let response = translated(Protocol::OpenAiResponses, &body);
    let output = &response["output"];
    assert_eq!(text_of(output), "onetwo");
    let images = output_images(output);
    assert_eq!(images.len(), 2);
    assert_eq!(images[0]["result"], PNG);
    assert_eq!(images[1]["result"], PNG_TWO);
    assert_ne!(images[0]["id"], images[1]["id"]);
    assert_eq!(response["usage"]["input_tokens"], 7);
}

#[test]
fn tool_calls_survive_next_to_images() {
    let body = chat_body(
        json!({
            "role":"assistant",
            "content":null,
            "images":[image_part(PNG)],
            "tool_calls":[{"id":"call_a","type":"function",
                "function":{"name":"lookup","arguments":"{\"city\":\"A\"}"}}],
        }),
        "tool_calls",
    );
    let response = translated(Protocol::OpenAiResponses, &body);
    let output = &response["output"];
    let call = output
        .as_array()
        .unwrap()
        .iter()
        .find(|item| item["type"] == "function_call")
        .expect("function call");
    assert_eq!(call["name"], "lookup");
    assert_eq!(call["arguments"], "{\"city\":\"A\"}");
    assert_eq!(output_images(output).len(), 1);
    assert_eq!(response["status"], "completed");
}

#[test]
fn gif_and_mislabeled_supported_images_become_completed_responses_images() {
    let body = chat_body(
        json!({
            "role":"assistant",
            "content":[
                {"type":"text","text":"Here"},
                typed_image_part("image/gif", GIF),
                // PNG bytes are admitted under a supported but different
                // declaration; the canonical header wins.
                typed_image_part("image/jpeg", PNG),
            ],
        }),
        "stop",
    );
    let response = translated(Protocol::OpenAiResponses, &body);
    let images = output_images(&response["output"]);
    assert_eq!(images.len(), 2);
    assert_eq!(images[0]["status"], "completed");
    assert_eq!(images[0]["result"], GIF);
    assert_eq!(images[1]["result"], PNG);
    assert!(!response.to_string().contains("data:"));

    let messages = translated(Protocol::AnthropicMessages, &body);
    assert_eq!(messages_text(&messages), format!("Here{NOTICE}"));
    assert!(!messages.to_string().contains(GIF));
    assert!(!messages.to_string().contains(PNG));

    let events = stream_chat(
        Protocol::OpenAiResponses,
        &[
            delta(json!({"content":"Here"})),
            delta(json!({"images":[
                typed_image_part("image/gif", GIF),
                typed_image_part("image/jpeg", PNG),
            ]})),
        ],
    );
    let output = completed_output(&events);
    assert_eq!(text_of(output), "Here");
    let images = output_images(output);
    assert_eq!(images.len(), 2);
    assert_eq!(images[0]["result"], GIF);
    assert_eq!(images[1]["result"], PNG);

    let events = stream_chat(
        Protocol::AnthropicMessages,
        &[delta(
            json!({"images":[typed_image_part("image/gif", GIF)]}),
        )],
    );
    assert_eq!(
        events
            .iter()
            .filter_map(|event| event["delta"]["text"].as_str())
            .collect::<String>(),
        NOTICE
    );
}

#[test]
fn unsupported_avif_images_use_one_notice_for_both_targets() {
    for target in [Protocol::OpenAiResponses, Protocol::AnthropicMessages] {
        let body = chat_body(
            json!({
                "role":"assistant",
                "content":"Here",
                "images":[
                    typed_image_part("image/avif", AVIF),
                    typed_image_part("image/avif", AVIF),
                ],
            }),
            "stop",
        );
        let response = translated(target, &body);
        let rendered = response.to_string();
        assert!(!rendered.contains(AVIF), "{target:?} leaked AVIF bytes");
        match target {
            Protocol::OpenAiResponses => {
                assert_eq!(text_of(&response["output"]), format!("Here{NOTICE}"));
                assert!(output_images(&response["output"]).is_empty());
            }
            Protocol::AnthropicMessages => {
                assert_eq!(messages_text(&response), format!("Here{NOTICE}"));
            }
            _ => unreachable!(),
        }

        let events = stream_chat(
            target,
            &[delta(json!({
                "content":[{"type":"text","text":"Here"}, typed_image_part("image/avif", AVIF)],
            }))],
        );
        let text: String = events
            .iter()
            .filter_map(|event| {
                event["delta"]["text"]
                    .as_str()
                    .or_else(|| event["item"]["content"][0]["text"].as_str())
            })
            .collect();
        match target {
            Protocol::OpenAiResponses => {
                assert_eq!(text_of(completed_output(&events)), format!("Here{NOTICE}"));
                assert!(output_images(completed_output(&events)).is_empty());
            }
            Protocol::AnthropicMessages => assert_eq!(text, format!("Here{NOTICE}")),
            _ => unreachable!(),
        }
        assert!(!events.iter().any(|event| event.to_string().contains(AVIF)));

        let events = stream_chat(
            target,
            &[delta(json!({
                "images":[typed_image_part("image/avif", AVIF)],
            }))],
        );
        match target {
            Protocol::OpenAiResponses => {
                assert_eq!(text_of(completed_output(&events)), NOTICE);
                assert!(output_images(completed_output(&events)).is_empty());
            }
            Protocol::AnthropicMessages => {
                let text: String = events
                    .iter()
                    .filter_map(|event| event["delta"]["text"].as_str())
                    .collect();
                assert_eq!(text, NOTICE);
            }
            _ => unreachable!(),
        }
        assert!(!events.iter().any(|event| event.to_string().contains(AVIF)));
    }
}

#[test]
fn malformed_and_nonimage_data_urls_keep_the_strict_fallback() {
    for source in [
        "data:image/png;base64,@@@@".to_string(),
        "data:text/plain;base64,AAAA".to_string(),
        "data:image/png,not-base64".to_string(),
        "data:image/avif;base64,@@@@".to_string(),
        "data:image/avif;base64,".to_string(),
        "http://".to_string(),
        "http:///a.png".to_string(),
        "https://".to_string(),
        "https:///a.png".to_string(),
        "http://user@images.example.test/a.png".to_string(),
        "http://images.example.test/a.png#fragment".to_string(),
        "ftp://images.example.test/a.png".to_string(),
    ] {
        let content_only = chat_body(
            json!({
                "role":"assistant",
                "content":[{"type":"image_url","image_url":{"url":source}}],
            }),
            "stop",
        );
        let error = translate_response(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            &content_only,
        )
        .expect_err("a malformed image part keeps the no-usable-content refusal");
        assert!(!error.detail().contains(&source));

        decode_response_events_with_chat_images(
            Protocol::OpenAiChat,
            content_only.to_string().as_bytes(),
        )
        .expect_err("the strict gateway path keeps rejecting a malformed image");

        let mut translator = StreamTranslator::new(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            "client-model",
            "resp",
        );
        let chunk = delta(json!({"content":[
            {"type":"text","text":"kept"},
            {"type":"image_url","image_url":{"url":source}},
        ]}));
        let Err(error) = translator.push(ParsedFrame::Json {
            event: None,
            value: &chunk,
        }) else {
            panic!("a malformed content image keeps the no-usable-image refusal");
        };
        assert!(!error.detail().contains(&source));

        let events = stream_chat(
            Protocol::OpenAiResponses,
            &[delta(json!({"images":[
                {"type":"image_url","image_url":{"url":source}},
            ]}))],
        );
        // A malformed message.images element is ignored, never the notice.
        assert_eq!(text_of(completed_output(&events)), "");
        assert!(!events
            .iter()
            .any(|event| event.to_string().contains("cannot return it")));
    }

    let images_only = chat_body(
        json!({
            "role":"assistant",
            "images":[{"type":"image_url","image_url":{"url":"data:image/avif;base64,@@@@"}}],
        }),
        "stop",
    );
    let events =
        decode_response_events_cross(Protocol::OpenAiChat, images_only.to_string().as_bytes())
            .expect("tolerant message.images keeps its previous empty decode");
    assert!(events
        .parts
        .iter()
        .all(|part| part.kind != ResponsePartKind::Image));
}

#[test]
fn malformed_unsupported_sources_do_not_become_the_notice() {
    for source in [
        "data:image/avif;base64,@@@@",
        "data:image/avif;base64,",
        "data:image/avif;garbage;base64,AAAA",
        "data:image/avif;charset=utf-8;base64,AAAA",
        "http://",
        "http:///a.png",
        "http://%zz/a.png",
        "https://%zz/a.png",
        "https://images%2Fexample.test/a.png",
        "https://images|example.test/a.png",
        "https://",
        "https:///a.png",
        "http://user@images.example.test/a.png",
        "http://images.example.test/a.png#fragment",
        "ftp://images.example.test/a.png",
    ] {
        let body = chat_body(
            json!({
                "role":"assistant",
                "content":[
                    {"type":"text","text":"kept"},
                    {"type":"image_url","image_url":{"url":source}},
                ],
            }),
            "stop",
        );
        let response = translated(Protocol::OpenAiResponses, &body);
        let rendered = response.to_string();
        assert_eq!(text_of(&response["output"]), "kept", "{source}");
        assert!(!rendered.contains(NOTICE), "{source} became the notice");
        assert!(!rendered.contains(source), "{source} leaked");
    }

    for source in [
        typed_data_url("image/avif", AVIF),
        "http://images.example.test/a.png".to_string(),
        "https://images.example.test/a.png".to_string(),
        "http://[fe80::1%25en%30]:8080/a.png".to_string(),
    ] {
        let body = chat_body(
            json!({
                "role":"assistant",
                "content":null,
                "images":[{"type":"image_url","image_url":{"url":source}}],
            }),
            "stop",
        );
        let response = translated(Protocol::OpenAiResponses, &body);
        assert_eq!(text_of(&response["output"]), NOTICE, "{source}");
        assert!(!response.to_string().contains(&source), "{source} leaked");
    }
}

#[test]
fn malformed_streamed_sources_do_not_become_the_notice() {
    for source in ["data:image/avif;garbage;base64,AAAA", "https://%zz/a.png"] {
        let events = stream_chat(
            Protocol::OpenAiResponses,
            &[delta(json!({
                "content":"kept",
                "images":[{"type":"image_url","image_url":{"url":source}}],
            }))],
        );
        assert_eq!(text_of(completed_output(&events)), "kept", "{source}");
        assert!(!events
            .iter()
            .any(|event| event.to_string().contains(source)));
    }
}

#[test]
fn unsupported_images_keep_sibling_tool_calls_and_usage() {
    let body = chat_body(
        json!({
            "role":"assistant",
            "content":null,
            "images":[typed_image_part("image/avif", AVIF)],
            "tool_calls":[{"id":"call_a","type":"function",
                "function":{"name":"lookup","arguments":"{\"city\":\"A\"}"}}],
        }),
        "tool_calls",
    );
    let response = translated(Protocol::OpenAiResponses, &body);
    let output = &response["output"];
    assert_eq!(text_of(output), NOTICE);
    assert!(output_images(output).is_empty());
    let call = output
        .as_array()
        .unwrap()
        .iter()
        .find(|item| item["type"] == "function_call")
        .expect("function call");
    assert_eq!(call["name"], "lookup");
    assert_eq!(call["arguments"], "{\"city\":\"A\"}");
    assert_eq!(response["usage"]["input_tokens"], 7);
    assert_eq!(response["usage"]["output_tokens"], 3);
    assert!(!response.to_string().contains(AVIF));

    let messages = translated(Protocol::AnthropicMessages, &body);
    let blocks = messages["content"].as_array().expect("content blocks");
    assert_eq!(blocks[0]["type"], "text");
    assert_eq!(blocks[0]["text"], NOTICE);
    assert_eq!(blocks[1]["type"], "tool_use");
    assert_eq!(blocks[1]["name"], "lookup");
    assert_eq!(messages["stop_reason"], "tool_use");
    assert_eq!(messages["usage"]["input_tokens"], 7);
    assert!(!messages.to_string().contains(AVIF));
}

#[test]
fn https_images_become_the_fixed_responses_notice_without_the_url() {
    let body = chat_body(
        json!({
            "role":"assistant",
            "content":"Here it is",
            "images":[{"type":"image_url","image_url":{"url":HTTPS}}],
        }),
        "stop",
    );
    let response = translated(Protocol::OpenAiResponses, &body);
    assert_eq!(text_of(&response["output"]), format!("Here it is{NOTICE}"));
    assert!(output_images(&response["output"]).is_empty());
    assert_no_payload(&response, PNG, HTTPS);
}

#[test]
fn messages_replaces_any_image_count_with_one_fixed_notice() {
    let body = chat_body(
        json!({
            "role":"assistant",
            "content":[
                {"type":"text","text":"Here"},
                image_part(PNG),
                image_part(PNG_TWO),
                {"type":"image_url","image_url":{"url":HTTPS}},
            ],
        }),
        "stop",
    );
    let messages = translated(Protocol::AnthropicMessages, &body);
    assert_eq!(messages_text(&messages), format!("Here{NOTICE}"));
    assert_eq!(messages["content"].as_array().unwrap().len(), 2);
    assert_no_payload(&messages, PNG, HTTPS);
    assert!(!messages
        .to_string()
        .contains(NOTICE.to_string().repeat(2).as_str()));
    assert_eq!(messages["usage"]["input_tokens"], 7);
    assert_eq!(messages["usage"]["output_tokens"], 3);
}

#[test]
fn messages_keeps_tool_use_next_to_the_notice() {
    let body = chat_body(
        json!({
            "role":"assistant",
            "content":null,
            "images":[image_part(PNG)],
            "tool_calls":[{"id":"call_a","type":"function",
                "function":{"name":"lookup","arguments":"{\"city\":\"A\"}"}}],
        }),
        "tool_calls",
    );
    let messages = translated(Protocol::AnthropicMessages, &body);
    let blocks = messages["content"].as_array().expect("content blocks");
    assert_eq!(blocks[0]["type"], "text");
    assert_eq!(blocks[0]["text"], NOTICE);
    assert_eq!(blocks[1]["type"], "tool_use");
    assert_eq!(blocks[1]["name"], "lookup");
    assert_eq!(messages["stop_reason"], "tool_use");
}

#[test]
fn non_target_pairs_keep_their_previous_image_loss() {
    let body = chat_body(
        json!({"role":"assistant","content":"kept","images":[image_part(PNG)]}),
        "stop",
    );
    for target in [Protocol::Gemini, Protocol::Ollama] {
        let response = translated(target, &body);
        let rendered = response.to_string();
        assert!(!rendered.contains(PNG), "{target:?} leaked the image");
        assert!(!rendered.contains(NOTICE), "{target:?} emitted the notice");
    }
}

#[test]
fn streamed_non_target_pairs_keep_their_previous_image_loss() {
    for target in [Protocol::Gemini, Protocol::Ollama] {
        let rendered = stream_chat_raw(
            target,
            &[
                delta(json!({"content":"kept"})),
                delta(json!({"images":[image_part(PNG)]})),
            ],
        );
        assert!(rendered.contains("kept"), "{target:?} lost its text");
        assert!(!rendered.contains(PNG), "{target:?} leaked the image");
        assert!(!rendered.contains(NOTICE), "{target:?} emitted the notice");
    }
}

#[test]
fn streamed_unsupported_images_use_the_fixed_notice_in_every_shape() {
    let http = json!({"type":"image_url","image_url":{"url":"http://images.example.test/a.png"}});
    let events = stream_chat(
        Protocol::OpenAiResponses,
        &[delta(json!({"images":[http.clone()]}))],
    );
    let output = completed_output(&events);
    assert!(output_images(output).is_empty());
    assert_eq!(text_of(output), NOTICE);
    assert!(!events
        .iter()
        .any(|event| event.to_string().contains("images.example.test")));

    let kept = stream_chat(
        Protocol::OpenAiResponses,
        &[delta(
            json!({"content":[{"type":"text","text":"kept"}, http]}),
        )],
    );
    let output = completed_output(&kept);
    assert_eq!(text_of(output), format!("kept{NOTICE}"));
    assert!(output_images(output).is_empty());

    let mut finished = StreamTranslator::new(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        "client-model",
        "resp",
    );
    push(&mut finished, &finish_chat());
    let error = finished
        .push(ParsedFrame::Json {
            event: None,
            value: &delta(json!({"images":[http]})),
        })
        .expect_err("an image after the finish reason is still content after finish");
    assert!(!error.detail().contains("images.example.test"));
}

#[test]
fn http_answer_media_use_the_fixed_notice() {
    let body = chat_body(
        json!({
            "role":"assistant",
            "content":null,
            "images":[{"type":"image_url","image_url":{"url":"http://images.example.test/a.png"}}],
        }),
        "stop",
    );
    let response = translated(Protocol::OpenAiResponses, &body);
    assert!(output_images(&response["output"]).is_empty());
    assert_eq!(text_of(&response["output"]), NOTICE);
    assert!(!response.to_string().contains("images.example.test"));

    let content_only = chat_body(
        json!({
            "role":"assistant",
            "content":[{"type":"image_url","image_url":{"url":"http://images.example.test/a.png"}}],
        }),
        "stop",
    );
    let response = translated(Protocol::OpenAiResponses, &content_only);
    assert_eq!(text_of(&response["output"]), NOTICE);
    assert!(!response.to_string().contains("images.example.test"));

    let messages = translated(Protocol::AnthropicMessages, &content_only);
    assert_eq!(messages_text(&messages), NOTICE);
    assert!(!messages.to_string().contains("images.example.test"));
}

#[test]
fn where_an_image_interrupts_tool_arguments_the_item_done_is_adjacent() {
    let mut translator = StreamTranslator::new(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        "client-model",
        "resp",
    );
    let mut events = push(&mut translator, &delta(json!({"role":"assistant"})));
    events.extend(push(
        &mut translator,
        &delta(
            json!({"tool_calls":[{"index":0,"id":"call_a","type":"function",
            "function":{"name":"lookup","arguments":"{\"a\":"}}]}),
        ),
    ));
    events.extend(push(
        &mut translator,
        &delta(json!({"images":[image_part(PNG)]})),
    ));
    events.extend(push(
        &mut translator,
        &delta(json!({"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]})),
    ));
    events.extend(push(
        &mut translator,
        &json!({"id":"c1","object":"chat.completion.chunk","created":1,"model":"wire-a",
            "choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}),
    ));
    events.extend(finish(&mut translator));

    let responses = responses_events(&events);
    let added_at = responses
        .iter()
        .position(|event| {
            event["type"] == "response.output_item.added"
                && event["item"]["type"] == "image_generation_call"
        })
        .expect("image added");
    assert_eq!(responses[added_at + 1]["type"], "response.output_item.done");
    assert_eq!(
        responses[added_at + 1]["output_index"],
        responses[added_at]["output_index"]
    );

    let output = completed_output(&events);
    assert_eq!(output[0]["type"], "function_call");
    assert_eq!(output[0]["arguments"], "{\"a\":1}");
    assert_eq!(output[1]["type"], "image_generation_call");
    assert_eq!(output[1]["result"], PNG);
}

#[test]
fn streamed_https_notice_carries_an_output_text_delta() {
    let events = stream_chat(
        Protocol::OpenAiResponses,
        &[delta(
            json!({"images":[{"type":"image_url","image_url":{"url":HTTPS}}]}),
        )],
    );
    let delta = events
        .iter()
        .find(|event| event["type"] == "response.output_text.delta" && event["delta"] == NOTICE)
        .expect("notice delta");
    assert_eq!(delta["output_index"], 0);
}

#[test]
fn mixed_content_array_keeps_text_with_empty_annotations() {
    let body = chat_body(
        json!({
            "role":"assistant",
            "content":[
                {"type":"text","text":"kept","annotations":[]},
                image_part(PNG),
            ],
        }),
        "stop",
    );
    let response = translated(Protocol::OpenAiResponses, &body);
    assert_eq!(text_of(&response["output"]), "kept");
    assert_eq!(output_images(&response["output"]).len(), 1);
}

#[test]
fn plain_http_content_images_keep_sibling_text_and_add_the_notice() {
    let body = chat_body(
        json!({
            "role":"assistant",
            "content":[
                {"type":"text","text":"kept"},
                {"type":"image_url","image_url":{"url":"http://images.example.test/a.png"}},
            ],
        }),
        "stop",
    );
    let response = translated(Protocol::OpenAiResponses, &body);
    assert_eq!(text_of(&response["output"]), format!("kept{NOTICE}"));
    assert!(output_images(&response["output"]).is_empty());
    assert!(!response.to_string().contains("images.example.test"));
}

fn frame_json(frames: impl IntoIterator<Item = bytes::Bytes>) -> Vec<Value> {
    let mut values = Vec::new();
    for frame in frames {
        let text = std::str::from_utf8(&frame).expect("SSE frame UTF-8");
        let data = text
            .split_once("data: ")
            .expect("SSE data field")
            .1
            .trim_end_matches('\n');
        if data == "[DONE]" {
            continue;
        }
        values.push(serde_json::from_str(data).expect("frame JSON"));
    }
    values
}

fn push(translator: &mut StreamTranslator, value: &Value) -> Vec<Value> {
    let mut out = frame_json(
        translator
            .push(ParsedFrame::Json { event: None, value })
            .expect("source frame converts")
            .into_frames(),
    );
    while let Some(step) = translator.drain().expect("drain") {
        out.extend(frame_json(step.into_frames()));
    }
    out
}

fn finish(translator: &mut StreamTranslator) -> Vec<Value> {
    let mut out = frame_json(
        translator
            .push(ParsedFrame::Done)
            .expect("Chat done")
            .into_frames(),
    );
    while let Some(step) = translator.drain().expect("drain") {
        out.extend(frame_json(step.into_frames()));
    }
    out
}

fn delta(value: Value) -> Value {
    json!({"id":"c1","object":"chat.completion.chunk","created":1,"model":"wire-a",
        "choices":[{"index":0,"delta":value,"finish_reason":null}]})
}

fn finish_chat() -> Value {
    json!({"id":"c1","object":"chat.completion.chunk","created":1,"model":"wire-a",
        "choices":[{"index":0,"delta":{},"finish_reason":"stop"}]})
}

fn stream_chat_raw(to: Protocol, deltas: &[Value]) -> String {
    fn collect(
        translator: &mut StreamTranslator,
        step: sluice_protocol::cross_stream::StreamStep,
        out: &mut String,
    ) {
        for frame in step.into_frames() {
            out.push_str(&String::from_utf8_lossy(&frame));
        }
        while let Some(step) = translator.drain().expect("drain") {
            for frame in step.into_frames() {
                out.push_str(&String::from_utf8_lossy(&frame));
            }
        }
    }
    let mut translator = StreamTranslator::new(Protocol::OpenAiChat, to, "client-model", "resp");
    let mut out = String::new();
    let step = translator
        .push(ParsedFrame::Json {
            event: None,
            value: &delta(json!({"role":"assistant","content":""})),
        })
        .expect("start");
    collect(&mut translator, step, &mut out);
    for value in deltas {
        let step = translator
            .push(ParsedFrame::Json { event: None, value })
            .expect("delta");
        collect(&mut translator, step, &mut out);
    }
    let step = translator
        .push(ParsedFrame::Json {
            event: None,
            value: &finish_chat(),
        })
        .expect("finish");
    collect(&mut translator, step, &mut out);
    let step = translator.push(ParsedFrame::Done).expect("done");
    collect(&mut translator, step, &mut out);
    out
}

fn stream_chat(to: Protocol, deltas: &[Value]) -> Vec<Value> {
    let mut translator = StreamTranslator::new(Protocol::OpenAiChat, to, "client-model", "resp");
    let mut out = push(
        &mut translator,
        &delta(json!({"role":"assistant","content":""})),
    );
    for value in deltas {
        out.extend(push(&mut translator, value));
    }
    out.extend(push(&mut translator, &finish_chat()));
    out.extend(finish(&mut translator));
    out
}

fn responses_events(events: &[Value]) -> Vec<&Value> {
    events
        .iter()
        .filter(|event| {
            event["type"]
                .as_str()
                .is_some_and(|kind| kind.starts_with("response."))
        })
        .collect()
}

fn completed_output(events: &[Value]) -> &Value {
    let completed = events
        .iter()
        .find(|event| event["type"] == "response.completed")
        .expect("response.completed");
    &completed["response"]["output"]
}

#[test]
fn streamed_chat_images_use_added_done_and_the_final_output() {
    let events = stream_chat(
        Protocol::OpenAiResponses,
        &[
            delta(json!({"content":"Here"})),
            delta(json!({"images":[image_part(PNG), image_part(PNG_TWO)]})),
        ],
    );
    let responses = responses_events(&events);
    for (index, event) in responses.iter().enumerate() {
        assert_eq!(
            event["sequence_number"].as_u64(),
            Some(index as u64),
            "sequence numbers stay contiguous: {event}"
        );
    }
    let added: Vec<&Value> = responses
        .iter()
        .copied()
        .filter(|event| event["type"] == "response.output_item.added")
        .collect();
    let done: Vec<&Value> = responses
        .iter()
        .copied()
        .filter(|event| event["type"] == "response.output_item.done")
        .collect();
    assert_eq!(added.len(), 3, "message plus two images");
    assert_eq!(done.len(), 3);
    assert_eq!(added[0]["item"]["type"], "message");
    assert_eq!(added[1]["item"]["type"], "image_generation_call");
    assert_eq!(added[1]["output_index"], 1);
    assert_eq!(added[2]["output_index"], 2);
    assert_eq!(done[1]["item"]["status"], "completed");
    assert_eq!(done[1]["item"]["result"], PNG);
    assert_eq!(done[2]["item"]["result"], PNG_TWO);
    let output = completed_output(&events);
    assert_eq!(output.as_array().unwrap().len(), 3);
    assert_eq!(output[0]["content"][0]["text"], "Here");
    assert_eq!(output_images(output).len(), 2);
    assert!(!events
        .iter()
        .filter(|event| event["type"] != "response.output_item.done"
            && event["type"] != "response.completed")
        .any(|event| event.to_string().contains(PNG)));
}

#[test]
fn streamed_content_arrays_keep_text_and_image_parts() {
    let events = stream_chat(
        Protocol::OpenAiResponses,
        &[delta(json!({"content":[
            {"type":"text","text":"Here"},
            image_part(PNG),
        ]}))],
    );
    let output = completed_output(&events);
    assert_eq!(text_of(output), "Here");
    let images = output_images(output);
    assert_eq!(images.len(), 1);
    assert_eq!(images[0]["result"], PNG);
}

#[test]
fn streamed_https_image_is_one_notice_without_the_url() {
    let events = stream_chat(
        Protocol::OpenAiResponses,
        &[delta(
            json!({"images":[{"type":"image_url","image_url":{"url":HTTPS}}]}),
        )],
    );
    let output = completed_output(&events);
    assert_eq!(text_of(output), NOTICE);
    assert!(output_images(output).is_empty());
    assert!(!events
        .iter()
        .any(|event| event.to_string().contains("images.example.test")));
}

#[test]
fn streamed_chat_images_become_one_messages_notice() {
    let events = stream_chat(
        Protocol::AnthropicMessages,
        &[
            delta(json!({"content":"Here"})),
            delta(json!({"images":[image_part(PNG), image_part(PNG_TWO)]})),
        ],
    );
    let blocks: Vec<&Value> = events
        .iter()
        .filter(|event| event["type"] == "content_block_start")
        .collect();
    assert_eq!(blocks.len(), 2, "text then one notice block");
    assert_eq!(blocks[0]["content_block"]["type"], "text");
    assert_eq!(blocks[1]["content_block"]["type"], "text");
    let text: String = events
        .iter()
        .filter(|event| event["type"] == "content_block_delta")
        .filter_map(|event| event["delta"]["text"].as_str())
        .collect();
    assert_eq!(text, format!("Here{NOTICE}"));
    assert!(!events.iter().any(|event| event.to_string().contains(PNG)));
    assert!(!events
        .iter()
        .any(|event| event.to_string().contains("images.example.test")));
}
