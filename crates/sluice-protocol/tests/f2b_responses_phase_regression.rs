// SPDX-License-Identifier: Apache-2.0
//! F2b regression: a native Responses message phase that the terminal snapshot
//! changes must still reach the withheld `response.output_item.done` record.
//!
//! These cases mirror the ten Go baseline cases in
//! `internal/gateway/f2b_stream_metadata_test.go`. The Go decoder is the
//! oracle: `response.output_item.done` is emitted just before
//! `response.completed`, after the terminal snapshot has had its chance to
//! change the item's phase tri-state. No phase, an explicit JSON null and a
//! string value (including the empty string) stay distinct.

use serde_json::{json, Value};
use sluice_protocol::cross_events::{
    DecodeOutcome, EventBlockKind, EventCodecIssue, EventEditMask, EventEdits, EventRecord,
    EventStream,
};
use sluice_protocol::cross_stream::{ParsedFrame, StreamTranslator};
use sluice_protocol::Protocol;

#[derive(Clone, Debug, PartialEq, Eq)]
enum Phase {
    Absent,
    Null,
    Value(String),
}

impl Phase {
    fn value(value: &str) -> Self {
        Self::Value(value.to_string())
    }

    fn apply(&self, item: &mut Value) {
        match self {
            Self::Absent => {}
            Self::Null => item["phase"] = Value::Null,
            Self::Value(value) => item["phase"] = Value::String(value.clone()),
        }
    }
}

fn message_item(phase: &Phase, text: &str, status: &str) -> Value {
    let mut item = json!({
        "type": "message",
        "id": "msg_upstream_phase",
        "status": status,
        "role": "assistant",
        "content": [{"type": "output_text", "text": text, "annotations": []}],
    });
    phase.apply(&mut item);
    item
}

/// One otherwise identical Responses stream whose message declares a phase
/// independently at item add, item done and the terminal snapshot.
fn phase_events(added: &Phase, done: &Phase, terminal: &Phase) -> Vec<(&'static str, Value)> {
    let mut added_item = message_item(added, "", "in_progress");
    added_item["content"] = json!([]);
    vec![
        (
            "response.created",
            json!({
                "type": "response.created",
                "response": {
                    "id": "resp_upstream_phase",
                    "object": "response",
                    "model": "wire-model",
                    "status": "in_progress",
                    "output": [],
                },
            }),
        ),
        (
            "response.output_item.added",
            json!({
                "type": "response.output_item.added",
                "output_index": 0,
                "item": added_item,
            }),
        ),
        (
            "response.content_part.added",
            json!({
                "type": "response.content_part.added",
                "item_id": "msg_upstream_phase",
                "output_index": 0,
                "content_index": 0,
                "part": {"type": "output_text", "text": "", "annotations": []},
            }),
        ),
        (
            "response.output_text.delta",
            json!({
                "type": "response.output_text.delta",
                "item_id": "msg_upstream_phase",
                "output_index": 0,
                "content_index": 0,
                "delta": "Hi",
            }),
        ),
        (
            "response.output_text.done",
            json!({
                "type": "response.output_text.done",
                "item_id": "msg_upstream_phase",
                "output_index": 0,
                "content_index": 0,
                "text": "Hi",
            }),
        ),
        (
            "response.content_part.done",
            json!({
                "type": "response.content_part.done",
                "item_id": "msg_upstream_phase",
                "output_index": 0,
                "content_index": 0,
                "part": {"type": "output_text", "text": "Hi", "annotations": []},
            }),
        ),
        (
            "response.output_item.done",
            json!({
                "type": "response.output_item.done",
                "output_index": 0,
                "item": message_item(done, "Hi", "completed"),
            }),
        ),
        (
            "response.completed",
            json!({
                "type": "response.completed",
                "response": {
                    "id": "resp_upstream_phase",
                    "object": "response",
                    "model": "wire-model",
                    "status": "completed",
                    "output": [message_item(terminal, "Hi", "completed")],
                    "usage": {"input_tokens": 3, "output_tokens": 4},
                },
            }),
        ),
    ]
}

fn sse_bytes(events: &[(&str, Value)]) -> Vec<u8> {
    let mut body = Vec::new();
    for (kind, event) in events {
        body.extend_from_slice(b"event: ");
        body.extend_from_slice(kind.as_bytes());
        body.extend_from_slice(b"\ndata: ");
        body.extend_from_slice(
            serde_json::to_string(event)
                .expect("a JSON value serializes")
                .as_bytes(),
        );
        body.extend_from_slice(b"\n\n");
    }
    body
}

fn client_events(frames: &[Vec<u8>]) -> Vec<Value> {
    let mut events = Vec::new();
    for frame in frames {
        for line in String::from_utf8_lossy(frame).lines() {
            let Some(data) = line.strip_prefix("data: ") else {
                continue;
            };
            events.push(serde_json::from_str(data).expect("a client frame is one JSON object"));
        }
    }
    events
}

fn drive_translator(events: &[(&str, Value)]) -> Vec<Vec<u8>> {
    let mut translator = StreamTranslator::new(
        Protocol::OpenAiResponses,
        Protocol::OpenAiResponses,
        "wire-model",
        "resp_phase_regression",
    );
    let mut frames = Vec::new();
    for (kind, value) in events {
        let step = translator
            .push(ParsedFrame::Json {
                event: Some(kind),
                value,
            })
            .expect("valid source event");
        frames.extend(step.into_frames().map(|frame| frame.to_vec()));
        while let Some(step) = translator.drain().expect("drained source event") {
            frames.extend(step.into_frames().map(|frame| frame.to_vec()));
        }
    }
    frames
}

/// Drive the linked event-codec handle the FFI exposes. This is the path the
/// direct Rust comparison measures: one decoded record at a time, then the
/// target's closes and genuine terminal from `end_output`.
fn drive_linked(events: &[(&str, Value)]) -> Vec<Vec<u8>> {
    let body = sse_bytes(events);
    let mut stream = EventStream::new(
        Protocol::OpenAiResponses,
        Protocol::OpenAiResponses,
        "wire-model",
        "resp_phase_regression",
    );
    let mut frames = Vec::new();
    let mut first = true;
    loop {
        let chunk = if first { body.as_slice() } else { &[] };
        first = false;
        let step = stream
            .decode_next(chunk, true)
            .expect("valid linked source event");
        match step.outcome {
            DecodeOutcome::Frame(frame) => {
                for record in frame.records {
                    let encoded = stream
                        .encode_one(record.index, None)
                        .expect("linked encode");
                    frames.extend(encoded.frames);
                }
            }
            DecodeOutcome::NeedInput => panic!("the linked decoder asked for input after EOF"),
            DecodeOutcome::End => break,
        }
    }
    let end = stream.end_output().expect("linked stream ends");
    assert!(
        end.terminal,
        "the linked end must carry the target terminal"
    );
    frames.extend(end.frames);
    frames
}

fn read_phase(item: &Value) -> Phase {
    match item.get("phase") {
        None => Phase::Absent,
        Some(Value::Null) => Phase::Null,
        Some(Value::String(value)) => Phase::Value(value.clone()),
        Some(_) => panic!("a message phase is neither a string nor null"),
    }
}

#[derive(Debug, PartialEq, Eq)]
struct Stages {
    added: Phase,
    done: Phase,
    terminal: Phase,
    done_index: usize,
    terminal_index: usize,
}

fn stages(events: &[Value]) -> Stages {
    let mut added = None;
    let mut done = None;
    let mut terminal = None;
    for (index, event) in events.iter().enumerate() {
        match event["type"].as_str() {
            Some("response.output_item.added") => added = Some((read_phase(&event["item"]), index)),
            Some("response.output_item.done") => done = Some((read_phase(&event["item"]), index)),
            Some("response.completed") => {
                let output = event["response"]["output"]
                    .as_array()
                    .expect("terminal snapshot has an output array");
                assert_eq!(output.len(), 1, "terminal snapshot has one output item");
                terminal = Some((read_phase(&output[0]), index));
            }
            _ => {}
        }
    }
    let (added, _) = added.expect("the client stream carries output_item.added");
    let (done, done_index) = done.expect("the client stream carries output_item.done");
    let (terminal, terminal_index) =
        terminal.expect("the client stream carries response.completed");
    assert!(
        done_index < terminal_index,
        "output_item.done must precede the terminal snapshot"
    );
    Stages {
        added,
        done,
        terminal,
        done_index,
        terminal_index,
    }
}

#[test]
fn native_message_phase_tri_state_survives_all_ten_baseline_cases() {
    struct Case {
        name: &'static str,
        added: Phase,
        done: Phase,
        terminal: Phase,
        want_added: Phase,
        want_done: Phase,
        want_terminal: Phase,
    }
    let cases = [
        Case {
            name: "absent everywhere",
            added: Phase::Absent,
            done: Phase::Absent,
            terminal: Phase::Absent,
            want_added: Phase::Absent,
            want_done: Phase::Absent,
            want_terminal: Phase::Absent,
        },
        Case {
            name: "value at item add",
            added: Phase::value("commentary"),
            done: Phase::Absent,
            terminal: Phase::Absent,
            want_added: Phase::value("commentary"),
            want_done: Phase::value("commentary"),
            want_terminal: Phase::value("commentary"),
        },
        Case {
            name: "null at item add",
            added: Phase::Null,
            done: Phase::Absent,
            terminal: Phase::Absent,
            want_added: Phase::Null,
            want_done: Phase::Null,
            want_terminal: Phase::Null,
        },
        Case {
            name: "late value at item done",
            added: Phase::Absent,
            done: Phase::value("commentary"),
            terminal: Phase::value("commentary"),
            want_added: Phase::Absent,
            want_done: Phase::value("commentary"),
            want_terminal: Phase::value("commentary"),
        },
        Case {
            name: "late null at item done",
            added: Phase::Absent,
            done: Phase::Null,
            terminal: Phase::Null,
            want_added: Phase::Absent,
            want_done: Phase::Null,
            want_terminal: Phase::Null,
        },
        Case {
            name: "added value then late null",
            added: Phase::value("commentary"),
            done: Phase::Null,
            terminal: Phase::Null,
            want_added: Phase::value("commentary"),
            want_done: Phase::Null,
            want_terminal: Phase::Null,
        },
        Case {
            name: "done value then terminal null",
            added: Phase::Absent,
            done: Phase::value("commentary"),
            terminal: Phase::Null,
            want_added: Phase::Absent,
            want_done: Phase::Null,
            want_terminal: Phase::Null,
        },
        Case {
            name: "done null then terminal value",
            added: Phase::Absent,
            done: Phase::Null,
            terminal: Phase::value("final_answer"),
            want_added: Phase::Absent,
            want_done: Phase::value("final_answer"),
            want_terminal: Phase::value("final_answer"),
        },
        Case {
            name: "terminal only value",
            added: Phase::Absent,
            done: Phase::Absent,
            terminal: Phase::value("commentary"),
            want_added: Phase::Absent,
            want_done: Phase::value("commentary"),
            want_terminal: Phase::value("commentary"),
        },
        Case {
            name: "empty value at item done",
            added: Phase::Absent,
            done: Phase::value(""),
            terminal: Phase::value(""),
            want_added: Phase::Absent,
            want_done: Phase::value(""),
            want_terminal: Phase::value(""),
        },
    ];

    for case in cases {
        let events = phase_events(&case.added, &case.done, &case.terminal);
        let output = client_events(&drive_translator(&events));
        let got = stages(&output);
        assert_eq!(
            (got.added, got.done, got.terminal),
            (case.want_added, case.want_done, case.want_terminal),
            "{}: phase stages changed",
            case.name
        );
        assert_eq!(
            output.last().expect("client output")["type"],
            "response.completed",
            "{}: the terminal snapshot must stay last",
            case.name
        );
    }
}

/// The withheld done record is still part of the default wire. With no phase
/// anywhere, the done item keeps its completed message shape and the terminal
/// follows it directly; no member is invented.
#[test]
fn default_output_withholds_done_without_inventing_a_phase() {
    let events = phase_events(&Phase::Absent, &Phase::Absent, &Phase::Absent);
    let output = drive_translator(&events);
    assert!(
        output
            .iter()
            .all(|frame| !String::from_utf8_lossy(frame).contains("\"phase\"")),
        "the default output must not grow a phase member"
    );

    let parsed = client_events(&output);
    let got = stages(&parsed);
    assert_eq!(got.added, Phase::Absent);
    assert_eq!(got.done, Phase::Absent);
    assert_eq!(got.terminal, Phase::Absent);
    assert_eq!(
        got.terminal_index,
        parsed.len() - 1,
        "response.completed must remain the last client event"
    );
    assert_eq!(
        got.done_index + 1,
        got.terminal_index,
        "the withheld done record is emitted immediately before the terminal"
    );

    let done = parsed
        .iter()
        .find(|event| event["type"] == "response.output_item.done")
        .expect("the default wire keeps output_item.done");
    assert_eq!(done["item"]["status"], "completed");
    assert_eq!(done["item"]["role"], "assistant");
    assert_eq!(done["item"]["content"][0]["text"], "Hi");
}

#[test]
fn a_late_terminal_phase_updates_each_withheld_done_in_output_order() {
    let message = |id: &str, phase: &Phase, text: &str| {
        let mut item = message_item(phase, text, "completed");
        item["id"] = Value::String(id.to_string());
        item
    };
    let mut first_added = message("msg_first", &Phase::Absent, "");
    first_added["status"] = json!("in_progress");
    first_added["content"] = json!([]);
    let mut second_added = message("msg_second", &Phase::Absent, "");
    second_added["status"] = json!("in_progress");
    second_added["content"] = json!([]);
    let events = vec![
        (
            "response.created",
            json!({
                "type": "response.created",
                "response": {
                    "id": "resp_upstream_phase",
                    "object": "response",
                    "model": "wire-model",
                    "status": "in_progress",
                    "output": [],
                },
            }),
        ),
        (
            "response.output_item.added",
            json!({"type": "response.output_item.added", "output_index": 0, "item": first_added}),
        ),
        (
            "response.content_part.added",
            json!({"type": "response.content_part.added", "item_id": "msg_first", "output_index": 0, "content_index": 0, "part": {"type": "output_text", "text": "", "annotations": []}}),
        ),
        (
            "response.output_text.delta",
            json!({"type": "response.output_text.delta", "item_id": "msg_first", "output_index": 0, "content_index": 0, "delta": "A"}),
        ),
        (
            "response.output_item.done",
            json!({"type": "response.output_item.done", "output_index": 0, "item": message("msg_first", &Phase::value("commentary"), "A")}),
        ),
        (
            "response.output_item.added",
            json!({"type": "response.output_item.added", "output_index": 1, "item": second_added}),
        ),
        (
            "response.content_part.added",
            json!({"type": "response.content_part.added", "item_id": "msg_second", "output_index": 1, "content_index": 0, "part": {"type": "output_text", "text": "", "annotations": []}}),
        ),
        (
            "response.output_text.delta",
            json!({"type": "response.output_text.delta", "item_id": "msg_second", "output_index": 1, "content_index": 0, "delta": "B"}),
        ),
        (
            "response.output_item.done",
            json!({"type": "response.output_item.done", "output_index": 1, "item": message("msg_second", &Phase::Absent, "B")}),
        ),
        (
            "response.completed",
            json!({
                "type": "response.completed",
                "response": {
                    "id": "resp_upstream_phase",
                    "object": "response",
                    "model": "wire-model",
                    "status": "completed",
                    "output": [
                        message("msg_first", &Phase::value("final_answer"), "A"),
                        message("msg_second", &Phase::Null, "B"),
                    ],
                },
            }),
        ),
    ];
    let output = client_events(&drive_translator(&events));
    let done: Vec<(usize, &Value)> = output
        .iter()
        .enumerate()
        .filter(|(_, event)| event["type"] == "response.output_item.done")
        .collect();
    assert_eq!(done.len(), 2, "both native messages carry a done record");
    assert_eq!(read_phase(&done[0].1["item"]), Phase::value("final_answer"));
    assert_eq!(read_phase(&done[1].1["item"]), Phase::Null);
    let terminal_index = output
        .iter()
        .position(|event| event["type"] == "response.completed")
        .expect("terminal snapshot");
    assert!(
        done.iter().all(|(index, _)| *index < terminal_index),
        "both done records precede the terminal snapshot"
    );
}

/// Item closes keep output-slot order even when a message done record is
/// waiting for the terminal: a later tool done may not overtake it.
#[test]
fn withheld_message_done_stays_before_a_later_tool_done() {
    let mut added_message = message_item(&Phase::Absent, "", "in_progress");
    added_message["content"] = json!([]);
    let events = vec![
        (
            "response.created",
            json!({
                "type": "response.created",
                "response": {
                    "id": "resp_upstream_phase",
                    "object": "response",
                    "model": "wire-model",
                    "status": "in_progress",
                    "output": [],
                },
            }),
        ),
        (
            "response.output_item.added",
            json!({"type": "response.output_item.added", "output_index": 0, "item": added_message}),
        ),
        (
            "response.content_part.added",
            json!({"type": "response.content_part.added", "item_id": "msg_upstream_phase", "output_index": 0, "content_index": 0, "part": {"type": "output_text", "text": "", "annotations": []}}),
        ),
        (
            "response.output_text.delta",
            json!({"type": "response.output_text.delta", "item_id": "msg_upstream_phase", "output_index": 0, "content_index": 0, "delta": "Hi"}),
        ),
        (
            "response.output_item.done",
            json!({"type": "response.output_item.done", "output_index": 0, "item": message_item(&Phase::value("commentary"), "Hi", "completed")}),
        ),
        (
            "response.output_item.added",
            json!({
                "type": "response.output_item.added",
                "output_index": 1,
                "item": {
                    "type": "function_call",
                    "id": "fc_upstream",
                    "call_id": "call_upstream",
                    "name": "lookup",
                    "arguments": "",
                    "status": "in_progress",
                },
            }),
        ),
        (
            "response.function_call_arguments.delta",
            json!({"type": "response.function_call_arguments.delta", "item_id": "fc_upstream", "output_index": 1, "delta": "{}"}),
        ),
        (
            "response.function_call_arguments.done",
            json!({"type": "response.function_call_arguments.done", "item_id": "fc_upstream", "output_index": 1, "arguments": "{}"}),
        ),
        (
            "response.output_item.done",
            json!({
                "type": "response.output_item.done",
                "output_index": 1,
                "item": {
                    "type": "function_call",
                    "id": "fc_upstream",
                    "call_id": "call_upstream",
                    "name": "lookup",
                    "arguments": "{}",
                    "status": "completed",
                },
            }),
        ),
        (
            "response.completed",
            json!({
                "type": "response.completed",
                "response": {
                    "id": "resp_upstream_phase",
                    "object": "response",
                    "model": "wire-model",
                    "status": "completed",
                    "output": [
                        message_item(&Phase::value("final_answer"), "Hi", "completed"),
                        {
                            "type": "function_call",
                            "id": "fc_upstream",
                            "call_id": "call_upstream",
                            "name": "lookup",
                            "arguments": "{}",
                            "status": "completed",
                        },
                    ],
                },
            }),
        ),
    ];
    let output = client_events(&drive_translator(&events));
    let done: Vec<(usize, &Value)> = output
        .iter()
        .enumerate()
        .filter(|(_, event)| event["type"] == "response.output_item.done")
        .collect();
    assert_eq!(done.len(), 2, "both items close exactly once");
    assert_eq!(done[0].1["output_index"], 0);
    assert_eq!(read_phase(&done[0].1["item"]), Phase::value("final_answer"));
    assert_eq!(done[1].1["output_index"], 1);
    assert!(
        done[0].0 < done[1].0,
        "a later tool done overtook the withheld message done"
    );
    let terminal_index = output
        .iter()
        .position(|event| event["type"] == "response.completed")
        .expect("terminal snapshot");
    assert!(done[1].0 < terminal_index, "the terminal must stay last");
}

/// An empty reasoning item that closes behind a withheld native message is
/// non-emitting progress at the source boundary: the reasoning close stages no
/// frame of its own until the terminal, but it must not panic the encoder or
/// stop the drain before every withheld done record and the terminal are out.
#[test]
fn empty_reasoning_behind_a_withheld_message_drains_to_the_terminal() {
    let mut added_message = message_item(&Phase::Absent, "", "in_progress");
    added_message["content"] = json!([]);
    let reasoning_added = json!({
        "type": "reasoning",
        "id": "rs_empty",
        "status": "in_progress",
        "summary": [],
    });
    let reasoning_done = json!({
        "type": "reasoning",
        "id": "rs_empty",
        "status": "completed",
        "summary": [],
    });
    let events = vec![
        (
            "response.created",
            json!({
                "type": "response.created",
                "response": {
                    "id": "resp_empty_reasoning",
                    "object": "response",
                    "model": "wire-model",
                    "status": "in_progress",
                    "output": [],
                },
            }),
        ),
        (
            "response.output_item.added",
            json!({"type": "response.output_item.added", "output_index": 0, "item": added_message}),
        ),
        (
            "response.content_part.added",
            json!({"type": "response.content_part.added", "item_id": "msg_upstream_phase", "output_index": 0, "content_index": 0, "part": {"type": "output_text", "text": "", "annotations": []}}),
        ),
        (
            "response.output_text.delta",
            json!({"type": "response.output_text.delta", "item_id": "msg_upstream_phase", "output_index": 0, "content_index": 0, "delta": "Hi"}),
        ),
        (
            "response.output_item.done",
            json!({"type": "response.output_item.done", "output_index": 0, "item": message_item(&Phase::Absent, "Hi", "completed")}),
        ),
        (
            "response.output_item.added",
            json!({"type": "response.output_item.added", "output_index": 1, "item": reasoning_added}),
        ),
        (
            "response.output_item.done",
            json!({"type": "response.output_item.done", "output_index": 1, "item": reasoning_done.clone()}),
        ),
        (
            "response.completed",
            json!({
                "type": "response.completed",
                "response": {
                    "id": "resp_empty_reasoning",
                    "object": "response",
                    "model": "wire-model",
                    "status": "completed",
                    "output": [
                        message_item(&Phase::Absent, "Hi", "completed"),
                        reasoning_done,
                    ],
                },
            }),
        ),
    ];

    for (name, frames) in [
        ("translator", drive_translator(&events)),
        ("linked", drive_linked(&events)),
    ] {
        let output = client_events(&frames);
        let done: Vec<&Value> = output
            .iter()
            .filter(|event| event["type"] == "response.output_item.done")
            .collect();
        assert_eq!(
            done.len(),
            2,
            "{name}: both item closes must survive: {output:?}"
        );
        assert_eq!(done[0]["output_index"], 0, "{name}");
        assert_eq!(done[0]["item"]["type"], "message", "{name}");
        assert_eq!(done[1]["output_index"], 1, "{name}");
        assert_eq!(done[1]["item"]["type"], "reasoning", "{name}");
        assert_eq!(done[1]["item"]["summary"], json!([]), "{name}");
        let terminal = output.last().expect("the terminal snapshot is last");
        assert_eq!(terminal["type"], "response.completed", "{name}");
        assert_eq!(
            terminal["response"]["output"]
                .as_array()
                .expect("terminal output array")
                .len(),
            2,
            "{name}"
        );
    }
}

#[test]
fn session_eof_drains_multiple_skipped_empty_reasoning_ends() {
    let final_phase = Phase::value("final_answer");
    let mut events = phase_events(&Phase::Absent, &Phase::Absent, &final_phase);
    let (kind, mut terminal) = events.pop().expect("source terminal");
    let items = terminal["response"]["output"].as_array_mut().unwrap();
    for index in 1..=3 {
        let item = json!({"type": "reasoning", "id": format!("rs_empty_{index}"), "summary": []});
        events.push((
            "response.output_item.added",
            json!({"type": "response.output_item.added", "output_index": index, "item": item}),
        ));
        events.push((
            "response.output_item.done",
            json!({"type": "response.output_item.done", "output_index": index, "item": item}),
        ));
        items.push(item);
    }
    events.push((kind, terminal));

    let body = sse_bytes(&events);
    let mut stream = EventStream::new(
        Protocol::OpenAiResponses,
        Protocol::OpenAiResponses,
        "wire-model",
        "resp_phase_regression",
    );
    let mut prefix = Vec::new();
    let mut reasoning_blocks = Vec::new();
    let mut skipped = 0;
    let mut chunk = body.as_slice();
    loop {
        let step = stream
            .decode_frame(chunk, true)
            .expect("valid source frame");
        chunk = &[];
        match step.outcome {
            DecodeOutcome::Frame(frame) => {
                for record in frame.records {
                    match record.record {
                        EventRecord::BlockStart {
                            block,
                            kind: EventBlockKind::Thinking,
                        } => {
                            reasoning_blocks.push(block);
                        }
                        EventRecord::BlockEnd { block } if reasoning_blocks.contains(&block) => {
                            skipped += 1;
                            continue;
                        }
                        _ => {}
                    }
                    let step = stream
                        .emit(record.index, EventEditMask::NONE, EventEdits::default())
                        .expect("emit retained ref");
                    assert!(!step.terminal);
                    prefix.extend(step.frames);
                }
                stream.finish_frame().expect("release skipped refs");
            }
            DecodeOutcome::NeedInput => panic!("the session decoder asked for input after EOF"),
            DecodeOutcome::End => break,
        }
    }
    assert_eq!(reasoning_blocks.len(), 3);
    assert_eq!(skipped, 3);
    assert!(client_events(&prefix)
        .iter()
        .all(|event| event["type"] != "response.output_item.done"));

    let end = stream.end_output().expect("drain all skipped ends");
    assert!(end.terminal, "the small tail must finish in one call");
    let output = client_events(&end.frames);
    assert_eq!(output.len(), 5, "four ordered closes and one terminal");
    let terminal = &output[4];
    assert_eq!(terminal["type"], "response.completed");
    let items = terminal["response"]["output"].as_array().unwrap();
    assert_eq!(items.len(), 4);
    for (index, done) in output[..4].iter().enumerate() {
        assert_eq!(done["type"], "response.output_item.done");
        assert_eq!(done["output_index"], index);
        assert_eq!(items[index], done["item"]);
        if index == 0 {
            assert_eq!(done["item"]["type"], "message");
            assert_eq!(read_phase(&done["item"]), final_phase);
        } else {
            assert_eq!(done["item"]["type"], "reasoning");
            assert_eq!(done["item"]["summary"], json!([]));
        }
    }
}

/// A source that ends before its typed terminal never produces a success item
/// close or terminal, even though the item's content already streamed.
#[test]
fn missing_terminal_never_emits_the_withheld_done_or_a_success_terminal() {
    let events = phase_events(&Phase::Absent, &Phase::Null, &Phase::Null);
    let mut translator = StreamTranslator::new(
        Protocol::OpenAiResponses,
        Protocol::OpenAiResponses,
        "wire-model",
        "resp_phase_regression",
    );
    let mut frames = Vec::new();
    for (kind, value) in events.iter().take(events.len() - 1) {
        let step = translator
            .push(ParsedFrame::Json {
                event: Some(kind),
                value,
            })
            .expect("valid prefix event");
        frames.extend(step.into_frames().map(|frame| frame.to_vec()));
        while let Some(step) = translator.drain().expect("drained prefix event") {
            frames.extend(step.into_frames().map(|frame| frame.to_vec()));
        }
    }
    let error = translator
        .push(ParsedFrame::CleanEof)
        .expect_err("Responses requires its typed terminal");
    assert!(
        error.to_string().contains("requires an explicit terminal"),
        "unexpected truncation error: {error}"
    );

    let output = client_events(&frames);
    let text = String::from_utf8_lossy(&frames.concat()).into_owned();
    assert!(text.contains("\"delta\":\"Hi\""), "valid prefix is missing");
    assert!(
        !text.contains("response.output_item.done"),
        "the withheld done record escaped an aborted stream: {text}"
    );
    assert!(
        !text.contains("response.completed"),
        "an aborted stream invented a success terminal: {text}"
    );
    assert!(
        output
            .iter()
            .all(|event| event["type"] != "response.output_item.done"),
        "the withheld done record escaped an aborted stream"
    );
}

/// The linked event-codec path wraps the same encoder but also buffers target
/// closes. The three measured terminal/done disagreements must still resolve to
/// the terminal snapshot's tri-state, exactly as the Go oracle does.
#[test]
fn linked_event_stream_applies_the_terminal_phase_to_the_withheld_done() {
    let cases = [
        (
            "terminal only",
            Phase::Absent,
            Phase::Absent,
            Phase::value("commentary"),
        ),
        (
            "done value then terminal null",
            Phase::Absent,
            Phase::value("commentary"),
            Phase::Null,
        ),
        (
            "done null then terminal value",
            Phase::Absent,
            Phase::Null,
            Phase::value("final_answer"),
        ),
    ];
    for (name, added, done, terminal) in cases {
        let events = phase_events(&added, &done, &terminal);
        let output = client_events(&drive_linked(&events));
        let got = stages(&output);
        assert_eq!(got.added, added, "{name}: added stage changed");
        assert_eq!(
            got.done, terminal,
            "{name}: done stage ignored the terminal"
        );
        assert_eq!(got.terminal, terminal, "{name}: terminal stage changed");
        assert_eq!(
            output.last().expect("client output")["type"],
            "response.completed",
            "{name}: the linked path must keep the terminal last"
        );
    }
}

/// The linked path defers target closes, but a source that never sends its
/// typed terminal still must not release the withheld done record or invent a
/// success terminal.
#[test]
fn linked_truncation_keeps_the_prefix_without_the_withheld_done() {
    let events = phase_events(&Phase::Absent, &Phase::Null, &Phase::Null);
    let body = sse_bytes(&events[..events.len() - 1]);
    let mut stream = EventStream::new(
        Protocol::OpenAiResponses,
        Protocol::OpenAiResponses,
        "wire-model",
        "resp_phase_regression",
    );
    let mut frames = Vec::new();
    let mut first = true;
    let failure = loop {
        let chunk = if first { body.as_slice() } else { &[] };
        first = false;
        match stream.decode_next(chunk, true) {
            Ok(step) => match step.outcome {
                DecodeOutcome::Frame(frame) => {
                    for record in frame.records {
                        let encoded = stream
                            .encode_one(record.index, None)
                            .expect("valid linked prefix encodes");
                        frames.extend(encoded.frames);
                    }
                }
                DecodeOutcome::NeedInput => panic!("the linked decoder asked for input after EOF"),
                DecodeOutcome::End => panic!("a missing terminal must not end cleanly"),
            },
            Err(error) => break error,
        }
    };
    assert_eq!(failure.issue, EventCodecIssue::Truncated);
    assert!(
        String::from_utf8_lossy(&frames.concat()).contains("\"delta\":\"Hi\""),
        "the linked path lost the valid prefix"
    );
    assert!(
        !String::from_utf8_lossy(&frames.concat()).contains("response.output_item.done"),
        "the linked path released a success done record while aborting"
    );
    assert!(
        !String::from_utf8_lossy(&frames.concat()).contains("response.completed"),
        "the linked path invented a success terminal while aborting"
    );
    assert_eq!(
        stream
            .end_output()
            .expect_err("a truncated source has no clean end")
            .issue,
        EventCodecIssue::Truncated
    );
}
