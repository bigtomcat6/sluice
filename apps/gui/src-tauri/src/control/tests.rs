use super::*;
use crate::settings::Settings;
use base64::{
    engine::general_purpose::{STANDARD, URL_SAFE_NO_PAD},
    Engine,
};
use std::{
    fs,
    io::{Read, Write},
    net::{TcpListener, TcpStream},
    os::unix::fs::PermissionsExt,
    sync::mpsc,
    thread,
    time::{Duration, Instant},
};
use tokio::sync::mpsc::{unbounded_channel, UnboundedReceiver};

#[test]
fn privacy_route_limits_and_no_arbitrary_url() {
    let route = Route::PrivacyGet {};
    assert!(route.validate().is_ok());
    assert_eq!(route.privacy_policy(), Some((264192, 30)));
    assert_eq!(
        Route::PrivacyPreview {
            body: r#"{"base_revision":"r","text":""}"#.into()
        }
        .privacy_policy(),
        Some((1024 * 1024, 125))
    );
    assert_eq!(
        Route::MaskingPayload { id: "r".into() }.privacy_policy(),
        Some((8 * 1024 * 1024, 30))
    );
    for kind in ["snapshot", "config_get", "routing_extensions"] {
        let old: Route = serde_json::from_value(serde_json::json!({"kind":kind})).unwrap();
        assert_eq!(old.privacy_policy(), None);
    }
    for value in [
        serde_json::json!({"kind":"privacy_get","url":"http://example.invalid"}),
        serde_json::json!({"kind":"privacy_model","operation":"other"}),
    ] {
        assert!(serde_json::from_value::<Route>(value).is_err());
    }
    for id in ["../r", "r/payload", "%72", "r?x=1", "r\n"] {
        assert!(Route::MaskingPayload { id: id.into() }.validate().is_err());
    }
}

#[test]
fn privacy_dot_segments_cannot_cross_native_record_routes() {
    // reqwest normalizes this spelling into a different endpoint; it must
    // never reach URL construction with the payload route's 8 MiB allowance.
    assert_eq!(
        reqwest::Url::parse("http://127.0.0.1/api/v3/privacy/masking/records/./payload")
            .unwrap()
            .path(),
        "/api/v3/privacy/masking/records/payload"
    );
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    listener.set_nonblocking(true).unwrap();
    let fixture = Fixture::new(&listener.local_addr().unwrap().to_string());
    for id in [".", "..", "%2e", "r/other"] {
        for route in [
            Route::MaskingRecord { id: id.into() },
            Route::MaskingPayload { id: id.into() },
            Route::MaskingReveal {
                id: id.into(),
                body: r#"{"hit_id":"h1"}"#.into(),
            },
        ] {
            let result = fixture.client.open(route, Channel::new(|_| Ok(())));
            if let Ok(ref request_id) = result {
                fixture.client.cancel(request_id).unwrap();
            }
            assert_eq!(result, Err(Code::SettingsInvalid));
        }
    }
    assert!(matches!(listener.accept(), Err(e) if e.kind() == std::io::ErrorKind::WouldBlock));
}

#[test]
fn privacy_warning_passes_as_success() {
    let body = r#"{"revision":"new","available":true,"error_code":"","warning_code":"privacy_cleanup_pending"}"#;
    for (route, prefix) in [
        (Route::PrivacyGet {}, "GET /api/v3/privacy "),
        (
            Route::PrivacyPut { body: "{}".into() },
            "PUT /api/v3/privacy ",
        ),
    ] {
        let (addr, server) = fake(move |mut stream, request| {
            assert!(request.starts_with(prefix));
            assert!(request
                .to_ascii_lowercase()
                .contains("\r\nauthorization: bearer "));
            // The native transport opts into additive detector-failure details
            // and the newer document wire shape with fixed headers; the legacy
            // GUI never sends them.
            assert!(request
                .to_ascii_lowercase()
                .contains("\r\nx-modelrouter-privacy-details: 1"));
            assert!(request
                .to_ascii_lowercase()
                .contains("\r\nx-modelrouter-privacy-wire: 1"));
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                body.len()
            )
            .unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_, mut rx) = fixture.open(route);
        let events = tauri::async_runtime::block_on(collect(&mut rx));
        assert_eq!(events.first(), Some(&ControlEvent::Head { status: 200 }));
        assert_eq!(events.last(), Some(&ControlEvent::End));
        let bytes: Vec<u8> = events
            .iter()
            .flat_map(|event| match event {
                ControlEvent::Chunk { base64 } => STANDARD.decode(base64).unwrap(),
                _ => vec![],
            })
            .collect();
        assert!(bytes == body.as_bytes());
        server.join().unwrap();
    }
}

#[test]
fn privacy_model_route_envelope_and_revision_bounds() {
    // The legacy route omits both fields and must keep deserializing.
    let legacy: Route = serde_json::from_value(serde_json::json!({
        "kind":"privacy_model","operation":"download"
    }))
    .unwrap();
    let Route::PrivacyModel {
        model_id,
        base_revision,
        ..
    } = legacy
    else {
        panic!("privacy_model must remain a typed route");
    };
    assert_eq!(model_id, None);
    assert_eq!(base_revision, None);
    assert_eq!(
        serde_json::from_value::<Route>(serde_json::json!({
            "kind":"privacy_model","operation":"cancel","model_id":"astrlink-guard","base_revision":"a".repeat(64)
        }))
        .unwrap()
        .validate(),
        Ok(())
    );
    assert_eq!(
        serde_json::from_value::<Route>(serde_json::json!({
            "kind":"privacy_model","operation":"remove","model_id":"privacy-filter-q8","base_revision":"r".repeat(256)
        }))
        .unwrap()
        .validate(),
        Ok(())
    );
    for model_id in [
        serde_json::json!("other"),
        serde_json::json!("Astrlink-Guard"),
        serde_json::json!(1),
        serde_json::json!(true),
        serde_json::json!(null),
        serde_json::json!({}),
        serde_json::json!([]),
        serde_json::json!({"astrlink-guard":null}),
        serde_json::json!({"astrlink-guard":[]}),
        serde_json::json!({"privacy-filter-q8":null}),
    ] {
        assert!(
            serde_json::from_value::<Route>(serde_json::json!({
                "kind":"privacy_model","operation":"download","model_id":model_id
            }))
            .is_err(),
            "accepted model_id {model_id}"
        );
    }
    for base_revision in [
        serde_json::json!(1),
        serde_json::json!(true),
        serde_json::json!(null),
        serde_json::json!({}),
        serde_json::json!([]),
    ] {
        assert!(
            serde_json::from_value::<Route>(serde_json::json!({
                "kind":"privacy_model","operation":"download","base_revision":base_revision
            }))
            .is_err(),
            "accepted base_revision {base_revision}"
        );
    }
    let overlong = "r".repeat(257);
    for base_revision in ["", overlong.as_str()] {
        let route: Route = serde_json::from_value(serde_json::json!({
            "kind":"privacy_model","operation":"download","base_revision":base_revision
        }))
        .unwrap();
        assert_eq!(
            route.validate(),
            Err(Code::SettingsInvalid),
            "{base_revision}"
        );
    }
    assert!(serde_json::from_value::<Route>(serde_json::json!({
        "kind":"privacy_model","operation":"download","url":"http://example.invalid"
    }))
    .is_err());
}

#[test]
fn privacy_model_invalid_route_never_contacts_core() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    listener.set_nonblocking(true).unwrap();
    let fixture = Fixture::new(&listener.local_addr().unwrap().to_string());
    let overlong = "r".repeat(257);
    for base_revision in ["", overlong.as_str()] {
        let route: Route = serde_json::from_value(serde_json::json!({
            "kind":"privacy_model","operation":"download","base_revision":base_revision
        }))
        .unwrap();
        assert_eq!(
            fixture.client.open(route, Channel::new(|_| Ok(()))).err(),
            Some(Code::SettingsInvalid)
        );
    }
    assert!(matches!(listener.accept(), Err(e) if e.kind() == std::io::ErrorKind::WouldBlock));
}

#[test]
fn privacy_model_posts_only_present_target_fields_and_legacy_empty_body() {
    let revision = "a".repeat(64);
    let cases = [
        (
            serde_json::json!({"kind":"privacy_model","operation":"download"}),
            "/api/v3/privacy/model/download",
            serde_json::json!({}),
        ),
        (
            serde_json::json!({"kind":"privacy_model","operation":"cancel"}),
            "/api/v3/privacy/model/cancel",
            serde_json::json!({}),
        ),
        (
            serde_json::json!({"kind":"privacy_model","operation":"remove"}),
            "/api/v3/privacy/model/remove",
            serde_json::json!({}),
        ),
        (
            serde_json::json!({"kind":"privacy_model","operation":"download","model_id":"astrlink-guard"}),
            "/api/v3/privacy/model/download",
            serde_json::json!({"model_id":"astrlink-guard"}),
        ),
        (
            serde_json::json!({
                "kind":"privacy_model","operation":"cancel","model_id":"privacy-filter-q8","base_revision":revision
            }),
            "/api/v3/privacy/model/cancel",
            serde_json::json!({"model_id":"privacy-filter-q8","base_revision":revision}),
        ),
        (
            serde_json::json!({"kind":"privacy_model","operation":"remove","base_revision":revision}),
            "/api/v3/privacy/model/remove",
            serde_json::json!({"base_revision":revision}),
        ),
        (
            serde_json::json!({"kind":"masking_clear"}),
            "/api/v3/privacy/masking/clear",
            serde_json::json!({}),
        ),
    ];
    for (value, path, expected) in cases {
        let prefix = format!("POST {path} HTTP/1.1\r\n");
        let (addr, server) = fake(move |mut stream, request| {
            assert!(request.starts_with(&prefix), "request was {request}");
            assert!(request
                .to_ascii_lowercase()
                .contains("\r\nauthorization: bearer "));
            let body = request.split_once("\r\n\r\n").unwrap().1;
            let actual: serde_json::Value = serde_json::from_str(body).unwrap();
            let expected = expected.as_object().unwrap();
            assert_eq!(actual, serde_json::Value::Object(expected.clone()));
            assert_eq!(actual.as_object().unwrap().len(), expected.len());
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{{}}"
            )
            .unwrap();
        });
        let fixture = Fixture::new(&addr);
        let route: Route = serde_json::from_value(value).unwrap();
        let (_, mut rx) = fixture.open(route);
        assert_eq!(
            tauri::async_runtime::block_on(collect(&mut rx)).last(),
            Some(&ControlEvent::End)
        );
        server.join().unwrap();
    }
}

#[test]
fn privacy_all_routes_have_exact_paths_methods_and_budgets() {
    let cases = [
        (
            serde_json::json!({"kind":"privacy_get"}),
            "GET /api/v3/privacy ",
            264192,
            30,
        ),
        (
            serde_json::json!({"kind":"privacy_put","body":"{}"}),
            "PUT /api/v3/privacy ",
            264192,
            30,
        ),
        (
            serde_json::json!({"kind":"privacy_preview","body":"{\"base_revision\":\"r\",\"text\":\"\"}"}),
            "POST /api/v3/privacy/preview ",
            1024 * 1024,
            125,
        ),
        (
            serde_json::json!({"kind":"privacy_model","operation":"download"}),
            "POST /api/v3/privacy/model/download ",
            256 * 1024,
            30,
        ),
        (
            serde_json::json!({"kind":"privacy_model","operation":"cancel"}),
            "POST /api/v3/privacy/model/cancel ",
            256 * 1024,
            30,
        ),
        (
            serde_json::json!({"kind":"privacy_model","operation":"remove"}),
            "POST /api/v3/privacy/model/remove ",
            256 * 1024,
            30,
        ),
        (
            serde_json::json!({"kind":"masking_summary","days":30}),
            "GET /api/v3/privacy/masking/summary?days=30 ",
            256 * 1024,
            30,
        ),
        (
            serde_json::json!({"kind":"masking_records","query":{}}),
            "GET /api/v3/privacy/masking/records?limit=50 ",
            256 * 1024,
            30,
        ),
        (
            serde_json::json!({"kind":"masking_record","id":"r.1"}),
            "GET /api/v3/privacy/masking/records/r.1 ",
            256 * 1024,
            30,
        ),
        (
            serde_json::json!({"kind":"masking_payload","id":"r.1"}),
            "GET /api/v3/privacy/masking/records/r.1/payload ",
            8 * 1024 * 1024,
            30,
        ),
        (
            serde_json::json!({"kind":"masking_reveal","id":"r.1","body":"{\"hit_id\":\"h1\"}"}),
            "POST /api/v3/privacy/masking/records/r.1/reveal ",
            8 * 1024 * 1024,
            30,
        ),
        (
            serde_json::json!({"kind":"masking_clear"}),
            "POST /api/v3/privacy/masking/clear ",
            256 * 1024,
            30,
        ),
    ];
    for (value, prefix, limit, seconds) in cases {
        let route: Route = serde_json::from_value(value).unwrap();
        assert_eq!(route.privacy_policy(), Some((limit, seconds)));
        let (addr, server) = fake(move |mut stream, request| {
            assert!(request.starts_with(prefix));
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{{}}"
            )
            .unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_, mut rx) = fixture.open(route);
        assert_eq!(
            tauri::async_runtime::block_on(collect(&mut rx)).last(),
            Some(&ControlEvent::End)
        );
        server.join().unwrap();
    }
}

#[test]
fn privacy_wire_opt_in_is_fixed_to_document_and_record_routes() {
    let cases = [
        (serde_json::json!({"kind":"privacy_get"}), true),
        (serde_json::json!({"kind":"privacy_put","body":"{}"}), true),
        (
            serde_json::json!({"kind":"privacy_preview","body":"{\"base_revision\":\"r\",\"text\":\"\"}"}),
            false,
        ),
        (
            serde_json::json!({"kind":"masking_records","query":{}}),
            true,
        ),
        (
            serde_json::json!({"kind":"masking_record","id":"r.1"}),
            true,
        ),
        (
            serde_json::json!({"kind":"masking_summary","days":30}),
            false,
        ),
        (
            serde_json::json!({"kind":"masking_payload","id":"r.1"}),
            false,
        ),
        (
            serde_json::json!({"kind":"privacy_model","operation":"cancel"}),
            false,
        ),
    ];
    for (value, expected) in cases {
        let (addr, server) = fake(move |mut stream, request| {
            let lower = request.to_ascii_lowercase();
            assert_eq!(
                lower.contains("\r\nx-modelrouter-privacy-wire: 1"),
                expected,
                "request was {request}"
            );
            // The baseline details opt-in keeps the exact same route set.
            assert_eq!(
                lower.contains("\r\nx-modelrouter-privacy-details: 1"),
                expected,
                "request was {request}"
            );
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{{}}"
            )
            .unwrap();
        });
        let fixture = Fixture::new(&addr);
        let route: Route = serde_json::from_value(value).unwrap();
        let (_, mut rx) = fixture.open(route);
        assert_eq!(
            tauri::async_runtime::block_on(collect(&mut rx)).last(),
            Some(&ControlEvent::End)
        );
        server.join().unwrap();
    }
}

#[test]
fn privacy_cores_opt_in_is_fixed_to_document_and_bare_model_status_routes() {
    let cases = [
        (serde_json::json!({"kind":"privacy_get"}), true, true),
        (
            serde_json::json!({"kind":"privacy_put","body":"{}"}),
            true,
            true,
        ),
        (
            serde_json::json!({"kind":"privacy_preview","body":"{\"base_revision\":\"r\",\"text\":\"\"}"}),
            false,
            false,
        ),
        (
            serde_json::json!({"kind":"privacy_model","operation":"download"}),
            false,
            false,
        ),
        (
            serde_json::json!({"kind":"privacy_model","operation":"cancel"}),
            true,
            false,
        ),
        (
            serde_json::json!({"kind":"privacy_model","operation":"remove"}),
            true,
            false,
        ),
        (
            serde_json::json!({"kind":"masking_records","query":{}}),
            false,
            true,
        ),
        (
            serde_json::json!({"kind":"masking_record","id":"r.1"}),
            false,
            true,
        ),
        (
            serde_json::json!({"kind":"masking_summary","days":30}),
            false,
            false,
        ),
        (
            serde_json::json!({"kind":"masking_payload","id":"r.1"}),
            false,
            false,
        ),
    ];
    for (value, expect_cores, expect_details) in cases {
        let (addr, server) = fake(move |mut stream, request| {
            let lower = request.to_ascii_lowercase();
            assert_eq!(
                lower.matches("\r\nx-modelrouter-privacy-cores: 1").count(),
                usize::from(expect_cores),
                "request was {request}"
            );
            // Existing fixed headers keep their route sets unchanged.
            assert_eq!(
                lower
                    .matches("\r\nx-modelrouter-privacy-details: 1")
                    .count(),
                usize::from(expect_details),
                "request was {request}"
            );
            assert_eq!(
                lower.matches("\r\nx-modelrouter-privacy-wire: 1").count(),
                usize::from(expect_details),
                "request was {request}"
            );
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{{}}"
            )
            .unwrap();
        });
        let fixture = Fixture::new(&addr);
        let route: Route = serde_json::from_value(value).unwrap();
        let (_, mut rx) = fixture.open(route);
        assert_eq!(
            tauri::async_runtime::block_on(collect(&mut rx)).last(),
            Some(&ControlEvent::End)
        );
        server.join().unwrap();
    }
}

#[test]
fn privacy_query_and_request_boundaries_are_checked_before_io() {
    assert!(serde_json::from_value::<Route>(
        serde_json::json!({"kind":"masking_records","query":{"limit":null}})
    )
    .is_err());
    assert!(Route::PrivacyPreview {
        body: "{\"base_revision\":\"r\",\"text\":\"\",\"settings\":null}".into()
    }
    .validate()
    .is_err());
    for query in [
        serde_json::json!({"limit":0}),
        serde_json::json!({"limit":201}),
        serde_json::json!({"days":31}),
        serde_json::json!({"cursor":"a".repeat(257)}),
        serde_json::json!({"provider":"a".repeat(129)}),
        serde_json::json!({"action":"other"}),
        serde_json::json!({"by":"other"}),
        serde_json::json!({"cursor":"x&limit=1"}),
    ] {
        let route: Route =
            serde_json::from_value(serde_json::json!({"kind":"masking_records","query":query}))
                .unwrap();
        assert!(route.validate().is_err());
    }
    let valid: Route = serde_json::from_value(serde_json::json!({"kind":"masking_records","query":{"limit":200,"cursor":"a".repeat(256),"provider":"a".repeat(128),"days":1,"by":"known","action":"block"}})).unwrap();
    assert!(valid.validate().is_ok());
    assert!(Route::PrivacyPut {
        body: "é".repeat(128 * 1024)
    }
    .validate()
    .is_ok());
    assert_eq!(
        Route::PrivacyPut {
            body: "é".repeat(128 * 1024) + "x"
        }
        .validate()
        .err(),
        Some(Code::TooLarge)
    );
    for (text, ok) in [("é".repeat(8192), true), ("é".repeat(8193), false)] {
        let body = serde_json::json!({"base_revision":"r","text":text}).to_string();
        assert_eq!(Route::PrivacyPreview { body }.validate().is_ok(), ok);
    }
    for hit_id in ["../h", "%68", "h/r", "h".repeat(129).as_str()] {
        let body = serde_json::json!({"hit_id":hit_id}).to_string();
        assert!(Route::MaskingReveal {
            id: "r".into(),
            body
        }
        .validate()
        .is_err());
    }
}

#[test]
fn privacy_media_permission_is_forwarded_opaque_and_still_bounded() {
    // allow_opaque_media belongs to Core's strict settings document. Rust keeps
    // the existing opaque PUT body (and its 256 KiB limit) without a new DTO.
    for value in ["true", "false"] {
        let body = format!(
            r#"{{"base_revision":"r","settings":{{"enabled":false,"allow_opaque_media":{value}}}}}"#
        );
        let route: Route =
            serde_json::from_value(serde_json::json!({"kind":"privacy_put","body":body.clone()}))
                .unwrap();
        assert!(route.validate().is_ok());
        let Route::PrivacyPut { body: forwarded } = route else {
            panic!("privacy_put must remain the opaque body route");
        };
        assert_eq!(forwarded, body);
    }
    let prefix = r#"{"base_revision":"r","settings":{"enabled":false,"allow_opaque_media":true}}"#;
    let exact = format!("{prefix}{}", " ".repeat(256 * 1024 - prefix.len()));
    let route: Route =
        serde_json::from_value(serde_json::json!({"kind":"privacy_put","body":exact.clone()}))
            .unwrap();
    assert!(route.validate().is_ok());
    let Route::PrivacyPut { body: forwarded } = route else {
        panic!("privacy_put must remain the opaque body route");
    };
    assert_eq!(forwarded, exact);
    let over: Route = serde_json::from_value(serde_json::json!({
        "kind":"privacy_put",
        "body":format!("{prefix}{}", " ".repeat(256 * 1024 + 1 - prefix.len())),
    }))
    .unwrap();
    assert_eq!(over.validate(), Err(Code::TooLarge));
}

#[test]
fn protocol_config_transport_bounds() {
    // The v6 request is opaque bytes: Rust owns the fixed path, credential
    // injection, and the unchanged 256 KiB PUT / 512 KiB GET limits. It must
    // not grow a configuration DTO or accept a renderer-supplied URL.
    let prefix = r#"{"router_version":6,"base_revision":"rev","models":[],"providers":[{"id":"p","protocol":"openai-chat","preset":null,"base_url":"http://127.0.0.1:19001","auth":{"type":"keep"},"models":[]}],"links":[]}"#;
    let mut body = prefix.to_string();
    body.push_str(&" ".repeat(256 * 1024 - body.len()));
    assert_eq!(body.len(), 256 * 1024);
    let route: Route =
        serde_json::from_value(serde_json::json!({"kind":"config_put","body":body.clone()}))
            .unwrap();
    assert!(route.validate().is_ok());
    let Route::ConfigPut { body: forwarded } = route else {
        panic!("config_put must remain the opaque body route");
    };
    assert_eq!(forwarded, body);
    assert!(serde_json::from_value::<Route>(serde_json::json!({
        "kind":"config_put","body":format!("{prefix} ")
    }))
    .unwrap()
    .validate()
    .is_ok());
    assert_eq!(
        serde_json::from_value::<Route>(serde_json::json!({
            "kind":"config_put","body":format!("{prefix}{}", " ".repeat(256 * 1024 + 1 - prefix.len()))
        }))
        .unwrap()
        .validate(),
        Err(Code::TooLarge)
    );
    for raw in [
        serde_json::json!({"kind":"config_put","body":"{}","url":"http://evil.invalid"}),
        serde_json::json!({"kind":"config_put","body":"{}","token":"secret"}),
        serde_json::json!({"kind":"config_get","url":"http://evil.invalid"}),
        serde_json::json!({"kind":"config_get","body":"{}"}),
    ] {
        assert!(serde_json::from_value::<Route>(raw).is_err());
    }
    assert_eq!(Route::ConfigGet {}.validate(), Ok(()));
    assert!(Route::ConfigGet {}.privacy_policy().is_none());
}

#[test]
fn protocol_config_system_one_literal_stays_opaque() {
    // The native boundary forwards the new canonical literal byte-for-byte;
    // it owns neither a configuration DTO nor protocol interpretation.
    let get_body = r#"{"router_version":6,"revision":"rev","max_concurrent_requests":24,"providers":[{"protocol":"system-one","limits":{"concurrency":2},"models":[{"model":"m","limits":{"rates":[{"unit":"tokens","per":"minute","limit":100}]}}]}]}"#;
    let (addr, server) = fake(move |mut stream, request| {
        assert!(request.starts_with("GET /api/v3/config HTTP/1.1"));
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{get_body}",
            get_body.len()
        )
        .unwrap();
    });
    let fixture = Fixture::new(&addr);
    let (_, mut rx) = fixture.open(Route::ConfigGet {});
    let bytes: Vec<u8> = tauri::async_runtime::block_on(collect(&mut rx))
        .iter()
        .flat_map(|event| match event {
            ControlEvent::Chunk { base64 } => STANDARD.decode(base64).unwrap(),
            _ => vec![],
        })
        .collect();
    assert_eq!(bytes, get_body.as_bytes());
    server.join().unwrap();

    let put_body = r#"{"router_version":6,"base_revision":"rev","max_concurrent_requests":24,"providers":[{"id":"p","protocol":"system-one","limits":{},"models":[{"model":"m","limits":{"concurrency":3}}]}]}"#;
    let (addr, server) = fake(move |mut stream, request| {
        assert!(request.starts_with("PUT /api/v3/config HTTP/1.1"));
        assert_eq!(request.split_once("\r\n\r\n").unwrap().1, put_body);
        stream
            .write_all(b"HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
            .unwrap();
    });
    let fixture = Fixture::new(&addr);
    let (_, mut rx) = fixture.open(Route::ConfigPut {
        body: put_body.into(),
    });
    assert_eq!(
        tauri::async_runtime::block_on(collect(&mut rx)),
        vec![ControlEvent::Head { status: 204 }, ControlEvent::End]
    );
    server.join().unwrap();
}

#[test]
fn protocol_config_receipt_bounds() {
    // GET keeps the full 512 KiB document budget; PUT keeps the 64 KiB
    // receipt budget. Neither grows with router_version or protocol fields.
    for (route, limit) in [
        (Route::ConfigGet {}, 512 * 1024),
        (Route::RuntimeImageRefusals {}, 64 * 1024),
        (
            Route::ConfigPut {
                body: r#"{"router_version":6,"providers":[{"protocol":"openai-chat"}]}"#.into(),
            },
            64 * 1024,
        ),
    ] {
        let (addr, server) = fake(move |mut stream, _| {
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                limit + 1
            )
            .unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_, mut rx) = fixture.open(route);
        assert_eq!(
            tauri::async_runtime::block_on(collect(&mut rx)).last(),
            Some(&ControlEvent::Error {
                code: Code::TooLarge
            })
        );
        server.join().unwrap();
    }
}

#[test]
fn privacy_declared_response_limits_do_not_widen_old_routes() {
    for (route, limit) in [
        (Route::PrivacyGet {}, 264192),
        (Route::PrivacyPut { body: "{}".into() }, 264192),
        (
            Route::PrivacyPreview {
                body: "{\"base_revision\":\"r\",\"text\":\"\"}".into(),
            },
            1024 * 1024,
        ),
        (Route::MaskingPayload { id: "r".into() }, 8 * 1024 * 1024),
        (Route::ConfigGet {}, 512 * 1024),
    ] {
        let (addr, server) = fake(move |mut stream, _| {
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                limit + 1
            )
            .unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_, mut rx) = fixture.open(route);
        assert_eq!(
            tauri::async_runtime::block_on(collect(&mut rx)).last(),
            Some(&ControlEvent::Error {
                code: Code::TooLarge
            })
        );
        server.join().unwrap();
    }
}

#[test]
fn privacy_document_declared_response_caps_by_status() {
    assert_privacy_document_response_caps(true);
}

#[test]
fn privacy_document_streamed_response_caps_by_status() {
    assert_privacy_document_response_caps(false);
}

fn assert_privacy_document_response_caps(declared: bool) {
    for method in ["GET", "PUT"] {
        for (status, limit) in [(201, 264192), (409, 262144), (500, 262144)] {
            for over in [false, true] {
                let size = limit + usize::from(over);
                let (addr, server) = fake(move |mut stream, _| {
                    let mut wire =
                        format!("HTTP/1.1 {status} Test\r\nConnection: close\r\n").into_bytes();
                    if declared {
                        write!(wire, "Content-Length: {size}\r\n\r\n").unwrap();
                        // An oversized declaration must be rejected before any body arrives.
                        if !over {
                            wire.resize(wire.len() + size, b'x');
                        }
                    } else {
                        wire.extend_from_slice(b"Transfer-Encoding: chunked\r\n\r\n");
                        for chunk in [size / 2, size - size / 2] {
                            write!(wire, "{chunk:x}\r\n").unwrap();
                            wire.resize(wire.len() + chunk, b'x');
                            wire.extend_from_slice(b"\r\n");
                        }
                        wire.extend_from_slice(b"0\r\n\r\n");
                    }
                    let written = stream.write_all(&wire);
                    if declared || !over {
                        written.unwrap();
                    }
                });
                let fixture = Fixture::new(&addr);
                let (_, mut rx) = fixture.open(if method == "GET" {
                    Route::PrivacyGet {}
                } else {
                    Route::PrivacyPut { body: "{}".into() }
                });
                let events = tauri::async_runtime::block_on(collect(&mut rx));
                server.join().unwrap();
                let case = format!("{method} status={status} declared={declared} size={size}");
                assert_eq!(
                    events.first(),
                    Some(&ControlEvent::Head { status }),
                    "{case}"
                );
                let delivered = bytes(&events).len();
                if over {
                    assert_eq!(
                        events.last(),
                        Some(&ControlEvent::Error {
                            code: Code::TooLarge
                        }),
                        "{case} delivered={delivered}"
                    );
                    assert!(delivered <= limit, "{case} delivered={delivered}");
                    if declared {
                        assert_eq!(delivered, 0, "{case}");
                    }
                } else {
                    assert_eq!(events.last(), Some(&ControlEvent::End), "{case}");
                    assert_eq!(delivered, size, "{case}");
                }
            }
        }
    }
}

#[tokio::test]
async fn privacy_cancel_before_head_drops_late_sensitive_response() {
    let (ready_tx, ready_rx) = mpsc::channel();
    let (release_tx, release_rx) = mpsc::channel();
    let (addr, server) = fake(move |mut stream, _| {
        ready_tx.send(()).unwrap();
        release_rx.recv_timeout(Duration::from_secs(3)).unwrap();
        let _ = stream.write_all(
            b"HTTP/1.1 200 OK\r\nContent-Length: 13\r\nConnection: close\r\n\r\n{\"value\":\"x\"}",
        );
    });
    let fixture = Fixture::new(&addr);
    let (id, mut rx) = fixture.open(Route::MaskingReveal {
        id: "r".into(),
        body: "{\"hit_id\":\"h\"}".into(),
    });
    ready_rx.recv_timeout(Duration::from_secs(3)).unwrap();
    fixture.client.cancel(&id).unwrap();
    release_tx.send(()).unwrap();
    assert!(tokio::time::timeout(Duration::from_secs(3), rx.recv())
        .await
        .unwrap()
        .is_none());
    server.join().unwrap();
}

#[tokio::test]
async fn privacy_small_deadline_covers_time_to_first_head() {
    let (release_tx, release_rx) = mpsc::channel();
    let (addr, server) = fake(move |_stream, _| {
        let _ = release_rx.recv_timeout(Duration::from_secs(35));
    });
    let fixture = Fixture::new(&addr);
    let (_, mut rx) = fixture.open(Route::PrivacyGet {});
    let start = Instant::now();
    assert_eq!(
        tokio::time::timeout(Duration::from_secs(34), rx.recv())
            .await
            .unwrap(),
        Some(ControlEvent::Error {
            code: Code::Timeout
        })
    );
    assert!(start.elapsed() >= Duration::from_secs(29));
    release_tx.send(()).unwrap();
    server.join().unwrap();
}

struct Fixture {
    home: tempfile::TempDir,
    store: Arc<SettingsStore>,
    client: ControlClient,
}

impl Fixture {
    fn new(addr: &str) -> Self {
        let home = tempfile::tempdir().unwrap();
        let store = Arc::new(SettingsStore::new(
            home.path().into(),
            home.path().join("gui"),
            Arc::new(crate::core::CoreManager::new(home.path().join("logs"))),
        ));
        let settings = Settings {
            auto_start_core: false,
            router_source: crate::settings::RouterSource::Custom,
            router_path: String::new(),
            config_path: Some(home.path().join("config").to_str().unwrap().into()),
            state_dir: Some(home.path().join("state").to_str().unwrap().into()),
        };
        fs::create_dir(home.path().join("state")).unwrap();
        store.set(settings).unwrap();
        let fixture = Self {
            client: ControlClient::new(store.clone()).unwrap(),
            store,
            home,
        };
        fixture.config(addr);
        fixture.token(7);
        fixture
    }
    fn config(&self, addr: &str) {
        fs::write(
            self.home.path().join("config"),
            format!("schema_version=4\n[server]\ncontrol_addr='{addr}'"),
        )
        .unwrap();
    }
    fn token(&self, byte: u8) {
        let path = self.home.path().join("state/control-token");
        fs::write(&path, URL_SAFE_NO_PAD.encode([byte; 32])).unwrap();
        fs::set_permissions(path, fs::Permissions::from_mode(0o600)).unwrap();
    }
    fn open(&self, route: Route) -> (String, UnboundedReceiver<ControlEvent>) {
        let (tx, rx) = unbounded_channel();
        let channel = Channel::new(move |body| {
            let event = body.deserialize().unwrap();
            tx.send(event)
                .map_err(|_| tauri::Error::Io(std::io::Error::other("closed test channel")))
        });
        (self.client.open(route, channel).unwrap(), rx)
    }
}

fn fake(
    handler: impl FnOnce(TcpStream, String) + Send + 'static,
) -> (String, thread::JoinHandle<()>) {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let addr = listener.local_addr().unwrap().to_string();
    let host = addr.clone();
    listener.set_nonblocking(true).unwrap();
    let handle = thread::spawn(move || {
        let deadline = Instant::now() + Duration::from_secs(3);
        let mut stream = loop {
            match listener.accept() {
                Ok((stream, _)) => break stream,
                Err(e)
                    if e.kind() == std::io::ErrorKind::WouldBlock && Instant::now() < deadline =>
                {
                    thread::sleep(Duration::from_millis(5))
                }
                Err(e) => panic!("fake did not receive request: {e}"),
            }
        };
        stream.set_nonblocking(false).unwrap();
        stream
            .set_read_timeout(Some(Duration::from_secs(3)))
            .unwrap();
        handler(
            stream.try_clone().unwrap(),
            read_request(&mut stream, &host),
        );
    });
    (addr, handle)
}

fn read_request(stream: &mut TcpStream, host: &str) -> String {
    let mut raw = Vec::new();
    loop {
        let mut buf = [0; 4096];
        let n = stream.read(&mut buf).unwrap();
        assert!(n > 0);
        raw.extend_from_slice(&buf[..n]);
        assert!(raw.len() < 264 * 1024);
        if let Some(index) = raw.windows(4).position(|x| x == b"\r\n\r\n") {
            let header = String::from_utf8_lossy(&raw[..index]).to_ascii_lowercase();
            assert!(header.contains(&format!("\r\nhost: {host}")));
            assert!(!header.contains("\r\norigin:"));
            assert!(!header.contains("\r\nreferer:"));
            let length = header
                .lines()
                .find_map(|line| line.strip_prefix("content-length: "))
                .map(|n| n.parse::<usize>().unwrap())
                .unwrap_or(0);
            if raw.len() >= index + 4 + length {
                break;
            }
        }
    }
    String::from_utf8(raw).unwrap()
}

async fn collect(rx: &mut UnboundedReceiver<ControlEvent>) -> Vec<ControlEvent> {
    tokio::time::timeout(Duration::from_secs(13), async {
        let mut events = Vec::new();
        while let Some(event) = rx.recv().await {
            let terminal = matches!(event, ControlEvent::End | ControlEvent::Error { .. });
            events.push(event);
            if terminal {
                break;
            }
        }
        events
    })
    .await
    .unwrap()
}
#[test]
fn c8_snapshot_transport_retains_verified_address_identity_and_paths_after_toml_edit() {
    let (tx, rx) = mpsc::channel::<(String, String)>();
    let (addr, server) = fake(move |mut stream, request| {
        assert!(request.starts_with("GET /api/v3/snapshot "));
        let (config, control) = rx.recv_timeout(Duration::from_secs(3)).unwrap();
        let body=serde_json::json!({"core":{"pid":123,"started_at":456},"settings":{"config_path":config,"control_addr":control,"data_addr":"127.0.0.1:19001"}}).to_string();
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
            body.len()
        )
        .unwrap();
    });
    let fixture = Fixture::new(&addr);
    let paths = fixture.store.core_paths().unwrap();
    tx.send((paths.config.to_str().unwrap().into(), addr.clone()))
        .unwrap();
    let (_, mut rx) = fixture.open(Route::Snapshot {});
    let events = tauri::async_runtime::block_on(collect(&mut rx));
    assert_eq!(events.last(), Some(&ControlEvent::End));
    server.join().unwrap();
    fixture.config("127.0.0.1:19002");
    let effective = fixture.store.core_paths().unwrap();
    assert_eq!(effective.control_addr().unwrap(), addr);
    assert_eq!(effective.config, paths.config);
    assert_eq!(effective.state, paths.state);
    let target = effective.verified.unwrap();
    assert_eq!(
        target.identity,
        crate::services::Identity {
            pid: 123,
            started_at: 456
        }
    );
    assert_eq!(target.data_addr, "127.0.0.1:19001");
}

fn bytes(events: &[ControlEvent]) -> Vec<u8> {
    events
        .iter()
        .filter_map(|event| {
            if let ControlEvent::Chunk { base64 } = event {
                Some(STANDARD.decode(base64).unwrap())
            } else {
                None
            }
        })
        .flatten()
        .collect()
}

#[tokio::test]
async fn preflight_uses_current_target_and_token_accepts_any_http_status_without_body_parse() {
    for status in [200, 401, 302] {
        let (addr, server) = fake(move |mut stream, request| {
            assert!(request.starts_with("GET /api/v3/snapshot HTTP/1.1"));
            assert!(request.contains(&format!("Bearer {}", URL_SAFE_NO_PAD.encode([8; 32]))));
            write!(stream, "HTTP/1.1 {status} Test\r\nContent-Length: 999999\r\nLocation: http://invalid.invalid\r\n\r\nnot a snapshot").unwrap();
        });
        let fixture = Fixture::new(&addr);
        fixture.token(8);
        assert_eq!(fixture.client.reachable().await, Ok(true));
        server.join().unwrap();
    }
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let addr = listener.local_addr().unwrap().to_string();
    drop(listener);
    let fixture = Fixture::new(&addr);
    assert_eq!(fixture.client.reachable().await, Ok(false));
    fs::remove_file(fixture.home.path().join("state/control-token")).unwrap();
    assert_eq!(fixture.client.reachable().await, Err(Code::TokenMissing));
}

#[tokio::test]
async fn three_routes_serialize_post_and_pipe_bytes_without_parsing() {
    for (route, method_path, accept, body) in [
        (
            Route::Snapshot {},
            "GET /api/v3/snapshot HTTP/1.1",
            "application/json",
            "",
        ),
        (
            Route::Events {},
            "GET /api/v3/events HTTP/1.1",
            "text/event-stream",
            "",
        ),
        (
            Route::Select {
                endpoint: "main._-1".into(),
                account: "go-b".into(),
                config_revision: None,
            },
            "POST /api/v3/endpoints/main._-1/selection HTTP/1.1",
            "application/json",
            r#"{"provider":"go-b"}"#,
        ),
    ] {
        let (addr, server) = fake(move |mut stream, request| {
            assert!(request.starts_with(method_path));
            let header = request.to_ascii_lowercase();
            assert!(header.contains(&format!(
                "authorization: bearer {}",
                URL_SAFE_NO_PAD.encode([7; 32]).to_ascii_lowercase()
            )));
            assert!(header.contains(&format!("accept: {accept}\r\n")));
            assert_eq!(
                header.contains("content-type: application/json"),
                !body.is_empty()
            );
            assert!(request.ends_with(body));
            stream.write_all(b"HTTP/1.1 422 Unprocessable Content\r\nContent-Length: 5\r\nConnection: close\r\n\r\n\xff{raw").unwrap();
        });
        let f = Fixture::new(&addr);
        let (_, mut rx) = f.open(route);
        let events = collect(&mut rx).await;
        assert_eq!(events.first(), Some(&ControlEvent::Head { status: 422 }));
        assert_eq!(events.last(), Some(&ControlEvent::End));
        assert_eq!(bytes(&events), b"\xff{raw");
        server.join().unwrap();
    }
}

#[tokio::test]
async fn snapshot_routes_send_the_fixed_capacity_estimate_opt_in() {
    for (route, start) in [
        (Route::Snapshot {}, "GET /api/v3/snapshot HTTP/1.1"),
        (Route::Events {}, "GET /api/v3/events HTTP/1.1"),
    ] {
        let (addr, server) = fake(move |mut stream, request| {
            assert!(request.starts_with(start));
            // Both complete REST and SSE snapshot reads opt in with exactly one
            // fixed native header. An older Core ignores it; an older GUI never
            // sends it and keeps receiving the legacy rate shape.
            assert!(request
                .to_ascii_lowercase()
                .contains("\r\nx-modelrouter-capacity-estimate: 1"));
            stream
                .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}")
                .unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_, mut rx) = fixture.open(route);
        let events = collect(&mut rx).await;
        assert_eq!(events.first(), Some(&ControlEvent::Head { status: 200 }));
        assert_eq!(events.last(), Some(&ControlEvent::End));
        server.join().unwrap();
    }
}

#[tokio::test]
async fn ids_reject_path_header_unicode_and_overlong_inputs_before_io() {
    let f = Fixture::new("127.0.0.1:18788");
    for bad in [
        "".to_owned(),
        "A".into(),
        "../x".into(),
        "a/b".into(),
        "x?y".into(),
        "x%2fy".into(),
        "x\r\ny".into(),
        "é".into(),
        ".x".into(),
        "a".repeat(65),
    ] {
        for endpoint_bad in [true, false] {
            let route = Route::Select {
                endpoint: if endpoint_bad {
                    bad.clone()
                } else {
                    "main".into()
                },
                account: if endpoint_bad {
                    "a".into()
                } else {
                    bad.clone()
                },
                config_revision: None,
            };
            let result = f.client.open(
                route,
                Channel::new(|_| panic!("invalid slug emitted an event")),
            );
            assert_eq!(result, Err(Code::SettingsInvalid));
        }
    }
    for raw in [
        r#"{"kind":"model","endpoint":"main","model":"m","body":"secret"}"#,
        r#"{"kind":"config_get","body":"secret"}"#,
        r#"{"kind":"config_put","body":"secret","url":"http://bad"}"#,
        r#"{"kind":"routing_preview","body":"{}","url":"http://bad"}"#,
        r#"{"kind":"arbitrary","url":"http://example.invalid"}"#,
        r#"{"kind":"snapshot","url":"http://example.invalid"}"#,
        r#"{"kind":"select","endpoint":"main","account":"a","body":"secret"}"#,
    ] {
        assert!(serde_json::from_str::<Route>(raw).is_err());
    }
}

#[tokio::test]
async fn c3_fixed_routes_forward_opaque_config_and_strict_model() {
    for (raw, expected, body) in [
        (
            serde_json::json!({"kind":"failover_capabilities"}),
            "GET /api/v3/failover/capabilities HTTP/1.1",
            "".into(),
        ),
        (
            serde_json::json!({"kind":"provider_health","provider":"p"}),
            "GET /api/v3/providers/p/health HTTP/1.1",
            "".into(),
        ),
        (
            serde_json::json!({"kind":"client_activity"}),
            "GET /api/v3/clients/activity HTTP/1.1",
            String::new(),
        ),
        (
            serde_json::json!({"kind":"provider_models_list","provider":"p","limit":50,"cursor":null}),
            "GET /api/v3/providers/p/models/catalog?limit=50 HTTP/1.1",
            String::new(),
        ),
        (
            serde_json::json!({"kind":"provider_models_list","provider":"p","limit":50,"cursor":"next"}),
            "GET /api/v3/providers/p/models/catalog?limit=50&cursor=next HTTP/1.1",
            String::new(),
        ),
        (
            serde_json::json!({"kind":"provider_models_list","provider":"p","limit":100,"cursor":"next","catalog_provider":"openai"}),
            "GET /api/v3/providers/p/models/catalog?limit=100&cursor=next&catalog_provider=openai HTTP/1.1",
            String::new(),
        ),
        (
            serde_json::json!({"kind":"provider_models_list","provider":"p","limit":50,"catalog_provider":"amazon-bedrock"}),
            "GET /api/v3/providers/p/models/catalog?limit=50&catalog_provider=amazon-bedrock HTTP/1.1",
            String::new(),
        ),
        (
            serde_json::json!({"kind":"provider_models_refresh","provider":"p"}),
            "POST /api/v3/providers/p/models/refresh HTTP/1.1",
            String::new(),
        ),
        (
            serde_json::json!({"kind":"catalog_refresh"}),
            "POST /api/v3/catalog/refresh HTTP/1.1",
            String::new(),
        ),
        (
            serde_json::json!({"kind":"history_query","body":"{}"}),
            "POST /api/v3/history/requests/query HTTP/1.1",
            "{}".into(),
        ),
        (
            serde_json::json!({"kind":"history_detail","request_id":"a".repeat(32)}),
            "GET /api/v3/history/requests/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa HTTP/1.1",
            String::new(),
        ),
        (
            serde_json::json!({"kind":"config_get"}),
            "GET /api/v3/config HTTP/1.1",
            String::new(),
        ),
        (
            serde_json::json!({"kind":"model","endpoint":"build","model":"m._-1"}),
            "POST /api/v3/endpoints/build/model HTTP/1.1",
            r#"{"model":"m._-1"}"#.into(),
        ),
        (
            serde_json::json!({"kind":"config_put","body":"  not JSON SECRET\n"}),
            "PUT /api/v3/config HTTP/1.1",
            "  not JSON SECRET\n".into(),
        ),
        (
            serde_json::json!({"kind":"config_put","body":r#"{"base_revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","max_concurrent_requests":64,"providers":[{"id":"p","limits":{"concurrency":8,"rates":[{"unit":"requests","per":"minute","limit":60}]},"models":[{"model":"m","limits":{}}]}]}"#}),
            "PUT /api/v3/config HTTP/1.1",
            r#"{"base_revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","max_concurrent_requests":64,"providers":[{"id":"p","limits":{"concurrency":8,"rates":[{"unit":"requests","per":"minute","limit":60}]},"models":[{"model":"m","limits":{}}]}]}"#.into(),
        ),
        (
            serde_json::json!({"kind":"config_put","body":"é".repeat(128 * 1024)}),
            "PUT /api/v3/config HTTP/1.1",
            "é".repeat(128 * 1024),
        ),
        (
            serde_json::json!({"kind":"routing_preview","body":"{\"at\":\"2026-10-26T10:00:00Z\",\"draft\":{},\"subject\":{\"route\":\"build\"}}"}),
            "POST /api/v3/routing/preview HTTP/1.1",
            r#"{"at":"2026-10-26T10:00:00Z","draft":{},"subject":{"route":"build"}}"#.into(),
        ),
    ] {
        let route: Route = serde_json::from_value(raw).expect("C3 route must be authorized");
        let (addr, server) = fake(move |mut stream, request| {
            assert!(request.starts_with(expected));
            assert_eq!(request.split_once("\r\n\r\n").unwrap().1, body);
            stream
                .write_all(b"HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
                .unwrap();
        });
        let f = Fixture::new(&addr);
        let (_, mut rx) = f.open(route);
        assert_eq!(
            collect(&mut rx).await,
            vec![ControlEvent::Head { status: 204 }, ControlEvent::End]
        );
        server.join().unwrap();
    }
}

#[test]
fn c3_request_bounds_and_model_validation_are_before_io_and_errors_are_safe() {
    let f = Fixture::new("127.0.0.1:18788");
    for (kind, body) in [
        ("config_put", "x".repeat(256 * 1024 + 1)),
        ("config_put", "é".repeat(128 * 1024) + "SECRET"),
        ("routing_preview", "x".repeat(256 * 1024 + 1)),
        ("routing_preview", "é".repeat(128 * 1024) + "SECRET"),
    ] {
        let route: Route =
            serde_json::from_value(serde_json::json!({"kind":kind,"body":body})).unwrap();
        assert_eq!(
            f.client.open(route, Channel::new(|_| panic!("no IO"))),
            Err(Code::TooLarge)
        );
    }
    for bad in ["../m", "", "A", "m\n", "é"] {
        for (endpoint, model) in [(bad, "m"), ("build", bad)] {
            let route: Route = serde_json::from_value(
                serde_json::json!({"kind":"model","endpoint":endpoint,"model":model}),
            )
            .unwrap();
            assert_eq!(
                f.client.open(route, Channel::new(|_| panic!("no IO"))),
                Err(Code::SettingsInvalid)
            );
        }
    }
    for raw in [
        r#"{"kind":"config_put","body":{}}"#,
        r#"{"kind":"config_put"}"#,
        r#"{"kind":"routing_preview","body":{}}"#,
        r#"{"kind":"routing_preview"}"#,
        r#"{"kind":"model","endpoint":"build","model":"m","method":"DELETE"}"#,
    ] {
        assert!(serde_json::from_str::<Route>(raw).is_err());
    }
}

#[test]
fn target_group_preview_removed() {
    for raw in [
        r#"{"kind":"target_group_preview","body":"{}"}"#,
        r#"{"kind":"target_group_preview","body":"{}","url":"http://example.invalid"}"#,
        r#"{"kind":"target_group_preview"}"#,
    ] {
        assert!(
            serde_json::from_str::<Route>(raw).is_err(),
            "removed kind accepted: {raw}"
        );
    }
    for raw in [
        r#"{"kind":"routing_preview","body":"{}","path":"/api/v3/target-groups/preview"}"#,
        r#"{"kind":"provider_recency","body":"{}"}"#,
    ] {
        assert!(
            serde_json::from_str::<Route>(raw).is_err(),
            "unknown field accepted: {raw}"
        );
    }
}

#[tokio::test]
async fn routing_preview_bounds() {
    let request_limit = 256 * 1024;
    let exact = "x".repeat(request_limit);
    let exact_body = exact.clone();
    let (addr, server) = fake(move |mut stream, request| {
        assert!(request.starts_with("POST /api/v3/routing/preview HTTP/1.1\r\n"));
        assert!(request
            .to_ascii_lowercase()
            .contains("\r\ncontent-type: application/json"));
        assert_eq!(request.split_once("\r\n\r\n").unwrap().1, exact_body);
        stream
            .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}")
            .unwrap();
    });
    let f = Fixture::new(&addr);
    let route: Route =
        serde_json::from_value(serde_json::json!({"kind":"routing_preview","body":exact})).unwrap();
    let (_, mut rx) = f.open(route);
    let events = collect(&mut rx).await;
    assert_eq!(events.first(), Some(&ControlEvent::Head { status: 200 }));
    assert_eq!(events.last(), Some(&ControlEvent::End));
    server.join().unwrap();

    let over: Route = serde_json::from_value(
        serde_json::json!({"kind":"routing_preview","body":"x".repeat(request_limit + 1)}),
    )
    .unwrap();
    assert_eq!(
        f.client.open(over, Channel::new(|_| panic!("no IO"))),
        Err(Code::TooLarge)
    );

    let limit = 64 * 1024;
    let accepted = vec![b'y'; limit];
    let (addr, server) = fake(move |mut stream, _| {
        let _ = write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
            accepted.len()
        );
        stream.write_all(&accepted).unwrap();
    });
    let f = Fixture::new(&addr);
    let route: Route =
        serde_json::from_value(serde_json::json!({"kind":"routing_preview","body":"{}"})).unwrap();
    let (_, mut rx) = f.open(route);
    let events = collect(&mut rx).await;
    assert_eq!(events.last(), Some(&ControlEvent::End));
    assert_eq!(bytes(&events).len(), limit);
    server.join().unwrap();

    for declared in [false, true] {
        let (addr, server) = fake(move |mut stream, _| {
            if declared {
                write!(
                    stream,
                    "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                    limit + 1
                )
                .unwrap();
            } else {
                stream.write_all(b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n").unwrap();
                let data = vec![b'x'; limit + 1];
                let _ = write!(stream, "{:x}\r\n", data.len());
                let _ = stream.write_all(&data);
                let _ = stream.write_all(b"\r\n0\r\n\r\n");
            }
        });
        let f = Fixture::new(&addr);
        let route: Route =
            serde_json::from_value(serde_json::json!({"kind":"routing_preview","body":"{}"}))
                .unwrap();
        let (_, mut rx) = f.open(route);
        let events = collect(&mut rx).await;
        assert_eq!(
            events.last(),
            Some(&ControlEvent::Error {
                code: Code::TooLarge
            }),
            "declared={declared}"
        );
        assert!(bytes(&events).len() <= limit);
        server.join().unwrap();
    }
}

#[tokio::test]
async fn unpin_uses_delete_with_empty_body() {
    let served = r#"{"endpoint":"main","previous":"b","current":"a","changed":true,"generation":2,"selected_at":"2026-10-07T08:00:00Z","finishing_sessions":{},"pin":null}"#;
    let (addr, server) = fake(move |mut stream, request| {
        assert!(request.starts_with("DELETE /api/v3/endpoints/main/selection HTTP/1.1\r\n"));
        assert_eq!(request.split_once("\r\n\r\n").unwrap().1, "");
        assert!(!request.to_ascii_lowercase().contains("\r\ncontent-type:"));
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{served}",
            served.len()
        )
        .unwrap();
    });
    let f = Fixture::new(&addr);
    let route: Route =
        serde_json::from_value(serde_json::json!({"kind":"unpin","endpoint":"main"})).unwrap();
    let (_, mut rx) = f.open(route);
    let events = collect(&mut rx).await;
    assert_eq!(events.first(), Some(&ControlEvent::Head { status: 200 }));
    assert_eq!(events.last(), Some(&ControlEvent::End));
    assert_eq!(bytes(&events), served.as_bytes());
    server.join().unwrap();

    let f = Fixture::new("127.0.0.1:18788");
    for endpoint in [
        "".to_owned(),
        "../x".into(),
        "A".into(),
        "a/b".into(),
        "a?x".into(),
        "a".repeat(65),
    ] {
        let route: Route =
            serde_json::from_value(serde_json::json!({"kind":"unpin","endpoint":endpoint}))
                .unwrap();
        assert_eq!(
            f.client.open(route, Channel::new(|_| panic!("no IO"))),
            Err(Code::SettingsInvalid),
            "{endpoint}"
        );
    }

    let limit = 64 * 1024;
    for declared in [false, true] {
        let (addr, server) = fake(move |mut stream, _| {
            if declared {
                write!(
                    stream,
                    "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                    limit + 1
                )
                .unwrap();
            } else {
                stream.write_all(b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n").unwrap();
                let data = vec![b'x'; limit + 1];
                let _ = write!(stream, "{:x}\r\n", data.len());
                let _ = stream.write_all(&data);
                let _ = stream.write_all(b"\r\n0\r\n\r\n");
            }
        });
        let f = Fixture::new(&addr);
        let route: Route =
            serde_json::from_value(serde_json::json!({"kind":"unpin","endpoint":"main"})).unwrap();
        let (_, mut rx) = f.open(route);
        let events = collect(&mut rx).await;
        assert_eq!(
            events.last(),
            Some(&ControlEvent::Error {
                code: Code::TooLarge
            }),
            "declared={declared}"
        );
        assert!(bytes(&events).len() <= limit);
        server.join().unwrap();
    }
}

#[tokio::test]
async fn provider_recency_get_only() {
    let served = r#"{"oldest_record_at":"2026-10-01T00:00:00Z","items":[{"model":"m","provider":"p","last_used_at":"2026-11-05T00:00:00Z"}],"truncated":false}"#;
    let (addr, server) = fake(move |mut stream, request| {
        assert!(request.starts_with("GET /api/v3/usage/provider-recency HTTP/1.1\r\n"));
        assert!(request.ends_with("\r\n\r\n"));
        assert_eq!(request.split_once("\r\n\r\n").unwrap().1, "");
        assert!(!request.to_ascii_lowercase().contains("\r\ncontent-type:"));
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{served}",
            served.len()
        )
        .unwrap();
    });
    let f = Fixture::new(&addr);
    let route: Route =
        serde_json::from_value(serde_json::json!({"kind":"provider_recency"})).unwrap();
    let (_, mut rx) = f.open(route);
    let events = collect(&mut rx).await;
    assert_eq!(events.first(), Some(&ControlEvent::Head { status: 200 }));
    assert_eq!(events.last(), Some(&ControlEvent::End));
    assert_eq!(bytes(&events), served.as_bytes());
    server.join().unwrap();

    for raw in [
        r#"{"kind":"provider_recency","method":"POST"}"#,
        r#"{"kind":"provider_recency","url":"http://example.invalid"}"#,
        r#"{"kind":"provider_recency","query":"x=1"}"#,
    ] {
        assert!(serde_json::from_str::<Route>(raw).is_err(), "{raw}");
    }

    let limit = 256 * 1024;
    for declared in [false, true] {
        let (addr, server) = fake(move |mut stream, _| {
            if declared {
                write!(
                    stream,
                    "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                    limit + 1
                )
                .unwrap();
            } else {
                stream.write_all(b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n").unwrap();
                let data = vec![b'x'; limit + 1];
                let _ = write!(stream, "{:x}\r\n", data.len());
                let _ = stream.write_all(&data);
                let _ = stream.write_all(b"\r\n0\r\n\r\n");
            }
        });
        let f = Fixture::new(&addr);
        let route: Route =
            serde_json::from_value(serde_json::json!({"kind":"provider_recency"})).unwrap();
        let (_, mut rx) = f.open(route);
        let events = collect(&mut rx).await;
        assert_eq!(
            events.last(),
            Some(&ControlEvent::Error {
                code: Code::TooLarge
            }),
            "declared={declared}"
        );
        assert!(bytes(&events).len() <= limit);
        server.join().unwrap();
    }
}

#[tokio::test]
async fn select_forwards_config_revision() {
    let revision = "0123456789abcdef".repeat(4);
    for (raw, expected, keys) in [
        (
            serde_json::json!({"kind":"select","endpoint":"main","account":"go-b"}),
            r#"{"provider":"go-b"}"#.to_owned(),
            1,
        ),
        (
            serde_json::json!({"kind":"select","endpoint":"main","account":"go-b","config_revision":revision}),
            format!(r#"{{"provider":"go-b","config_revision":"{revision}"}}"#),
            2,
        ),
    ] {
        let route: Route = serde_json::from_value(raw).unwrap();
        let expected_body = expected.clone();
        let (addr, server) = fake(move |mut stream, request| {
            assert!(request.starts_with("POST /api/v3/endpoints/main/selection HTTP/1.1\r\n"));
            assert!(request.ends_with(&expected_body));
            stream
                .write_all(b"HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
                .unwrap();
        });
        let f = Fixture::new(&addr);
        let (_, mut rx) = f.open(route);
        assert_eq!(
            collect(&mut rx).await,
            vec![ControlEvent::Head { status: 204 }, ControlEvent::End]
        );
        let wire: serde_json::Map<String, serde_json::Value> =
            serde_json::from_str(&expected).unwrap();
        assert_eq!(wire.len(), keys);
        assert_eq!(wire["provider"], "go-b");
        assert_eq!(
            wire.get("config_revision").is_some(),
            keys == 2,
            "exact selection keys"
        );
        server.join().unwrap();
    }

    // A stale revision conflict is an HTTP response, not a transport error: the
    // caller must receive the 409 head and bounded safe body unchanged.
    let served = r#"{"error":{"code":"config_revision_conflict","message":"configuration revision conflict"}}"#;
    let (addr, server) = fake(move |mut stream, request| {
        assert!(request.starts_with("POST /api/v3/endpoints/main/selection HTTP/1.1\r\n"));
        write!(
            stream,
            "HTTP/1.1 409 Conflict\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{served}",
            served.len()
        )
        .unwrap();
    });
    let f = Fixture::new(&addr);
    let route: Route = serde_json::from_value(
        serde_json::json!({"kind":"select","endpoint":"main","account":"go-b","config_revision":revision}),
    )
    .unwrap();
    let (_, mut rx) = f.open(route);
    let events = collect(&mut rx).await;
    assert_eq!(events.first(), Some(&ControlEvent::Head { status: 409 }));
    assert_eq!(events.last(), Some(&ControlEvent::End));
    assert_eq!(bytes(&events), served.as_bytes());
    server.join().unwrap();
}

#[tokio::test]
async fn select_rejects_bad_config_revision() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    listener.set_nonblocking(true).unwrap();
    let addr = listener.local_addr().unwrap().to_string();
    let f = Fixture::new(&addr);
    for revision in [
        String::new(),
        "a".repeat(63),
        "a".repeat(65),
        "A".repeat(64),
        "g".repeat(64),
        format!("{}\n", "a".repeat(64)),
        format!(" {}", "a".repeat(64)),
    ] {
        let route: Route = serde_json::from_value(
            serde_json::json!({"kind":"select","endpoint":"main","account":"go-b","config_revision":revision}),
        )
        .unwrap();
        assert_eq!(
            f.client.open(route, Channel::new(|_| panic!("no IO"))),
            Err(Code::SettingsInvalid)
        );
    }
    assert!(matches!(listener.accept(), Err(e) if e.kind() == std::io::ErrorKind::WouldBlock));
}

#[tokio::test]
async fn rereads_config_token_and_settings_every_open() {
    let f = Fixture::new("127.0.0.1:18788");
    for byte in [8, 9] {
        let (addr, server) = fake(move |mut stream, request| {
            assert!(request.contains(&format!("Bearer {}", URL_SAFE_NO_PAD.encode([byte; 32]))));
            stream
                .write_all(b"HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
                .unwrap();
        });
        f.config(&addr);
        f.token(byte);
        let (_, mut rx) = f.open(Route::Snapshot {});
        assert_eq!(
            collect(&mut rx).await,
            vec![ControlEvent::Head { status: 204 }, ControlEvent::End]
        );
        server.join().unwrap();
    }
    let mut settings = f.store.get().unwrap();
    settings.config_path = Some(f.home.path().join("absent").to_str().unwrap().into());
    f.store.set(settings).unwrap();
    let (_, mut rx) = f.open(Route::Snapshot {});
    assert_eq!(
        collect(&mut rx).await,
        vec![ControlEvent::Error {
            code: Code::ConfigUnreadable
        }]
    );
}

#[tokio::test]
async fn redirects_are_refused_without_contacting_destination() {
    let target = TcpListener::bind("127.0.0.1:0").unwrap();
    target.set_nonblocking(true).unwrap();
    let destination = target.local_addr().unwrap();
    for status in [301, 302, 307, 308] {
        let (addr, server) = fake(move |mut stream, _| {
            write!(stream, "HTTP/1.1 {status} Redirect\r\nLocation: http://{destination}/SECRET\r\nContent-Length: 0\r\nConnection: close\r\n\r\n").unwrap();
        });
        let f = Fixture::new(&addr);
        let (_, mut rx) = f.open(Route::Snapshot {});
        assert_eq!(
            collect(&mut rx).await,
            vec![ControlEvent::Error {
                code: Code::RedirectRefused
            }]
        );
        assert_eq!(
            target.accept().unwrap_err().kind(),
            std::io::ErrorKind::WouldBlock
        );
        server.join().unwrap();
    }
}

#[tokio::test]
async fn response_limits_apply_to_declared_and_streamed_bodies() {
    for select in [false, true] {
        for declared in [false, true] {
            let limit = if select { 64 * 1024 } else { 512 * 1024 };
            let (addr, server) = fake(move |mut stream, _| {
                if declared {
                    write!(
                        stream,
                        "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                        limit + 1
                    )
                    .unwrap();
                } else {
                    stream.write_all(b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n").unwrap();
                    let data = vec![b'x'; limit + 1];
                    let _ = write!(stream, "{:x}\r\n", data.len());
                    let _ = stream.write_all(&data);
                    let _ = stream.write_all(b"\r\n0\r\n\r\n");
                }
            });
            let f = Fixture::new(&addr);
            let (_, mut rx) = f.open(if select {
                Route::Select {
                    endpoint: "main".into(),
                    account: "a".into(),
                    config_revision: None,
                }
            } else {
                Route::Snapshot {}
            });
            let events = collect(&mut rx).await;
            assert_eq!(
                events.last(),
                Some(&ControlEvent::Error {
                    code: Code::TooLarge
                }),
                "select={select}, declared={declared}, delivered={}",
                bytes(&events).len()
            );
            assert!(bytes(&events).len() <= limit);
            assert!(!events.contains(&ControlEvent::End));
            server.join().unwrap();
        }
    }
}

#[tokio::test]
async fn total_timeout_covers_waiting_for_head_and_body() {
    for wait_head in [true, false] {
        let (addr, server) = fake(move |mut stream, _| {
            if !wait_head {
                stream
                    .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\n")
                    .unwrap();
            }
            thread::sleep(Duration::from_millis(10_300));
        });
        let f = Fixture::new(&addr);
        let started = Instant::now();
        let (_, mut rx) = f.open(if wait_head {
            Route::Snapshot {}
        } else {
            Route::Select {
                endpoint: "main".into(),
                account: "a".into(),
                config_revision: None,
            }
        });
        let events = collect(&mut rx).await;
        assert_eq!(
            events.last(),
            Some(&ControlEvent::Error {
                code: Code::Timeout
            })
        );
        assert!(started.elapsed() >= Duration::from_secs(9));
        assert!(started.elapsed() < Duration::from_secs(12));
        server.join().unwrap();
    }
}

#[tokio::test]
async fn events_have_no_total_timeout_and_cancel_closes_body_without_terminal_events() {
    let (closed_tx, closed_rx) = mpsc::channel();
    let (addr, server) = fake(move |mut stream, _| {
        stream
            .write_all(b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n1\r\nx\r\n")
            .unwrap();
        thread::sleep(Duration::from_millis(10_300));
        stream.write_all(b"1\r\ny\r\n").unwrap();
        let mut byte = [0];
        closed_tx.send(stream.read(&mut byte).unwrap_or(0)).unwrap();
    });
    let f = Fixture::new(&addr);
    let (id, mut rx) = f.open(Route::Events {});
    assert_eq!(rx.recv().await, Some(ControlEvent::Head { status: 200 }));
    let mut body = Vec::new();
    while body.len() < 2 {
        let event = tokio::time::timeout(Duration::from_secs(12), rx.recv())
            .await
            .unwrap()
            .unwrap();
        assert!(matches!(event, ControlEvent::Chunk { .. }));
        body.extend(bytes(&[event]));
    }
    assert_eq!(body, b"xy");
    f.client.cancel(&id).unwrap();
    assert!(tokio::time::timeout(Duration::from_secs(1), rx.recv())
        .await
        .unwrap()
        .is_none());
    assert_eq!(closed_rx.recv_timeout(Duration::from_secs(1)).unwrap(), 0);
    f.client.cancel(&id).unwrap();
    f.client.cancel("unknown").unwrap();
    server.join().unwrap();
}

#[tokio::test]
async fn cancel_before_head_drops_request_and_does_not_cancel_another_request() {
    let (seen_tx, seen_rx) = tokio::sync::oneshot::channel();
    let (addr, server) = fake(move |mut stream, _| {
        seen_tx.send(()).unwrap();
        let mut byte = [0];
        assert_eq!(stream.read(&mut byte).unwrap(), 0);
    });
    let f = Fixture::new(&addr);
    let (id, mut rx) = f.open(Route::Snapshot {});
    seen_rx.await.unwrap();
    f.client.cancel(&id).unwrap();
    assert!(tokio::time::timeout(Duration::from_secs(1), rx.recv())
        .await
        .unwrap()
        .is_none());
    server.join().unwrap();
    fs::remove_file(f.home.path().join("state/control-token")).unwrap();
    let (other_id, mut other_rx) = f.open(Route::Snapshot {});
    assert_ne!(id, other_id);
    f.client.cancel(&id).unwrap();
    assert_eq!(
        collect(&mut other_rx).await,
        vec![ControlEvent::Error {
            code: Code::TokenMissing
        }]
    );
}

#[tokio::test]
async fn document_replacement_cancels_old_streams_but_not_new_document_requests() {
    use tauri::webview::PageLoadEvent::{Finished, Started};

    // Channel delivery keeps succeeding even when the old JS callback has disappeared.
    for wait_head in [true, false] {
        let (seen_tx, seen_rx) = oneshot::channel();
        let (closed_tx, closed_rx) = oneshot::channel();
        let (addr, server) = fake(move |mut stream, _| {
            if !wait_head {
                stream
                    .write_all(b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n1\r\nx\r\n")
                    .unwrap();
            }
            seen_tx.send(()).unwrap();
            let mut byte = [0];
            closed_tx.send(stream.read(&mut byte)).unwrap();
        });
        let f = Fixture::new(&addr);
        let (delivered_tx, mut delivered_rx) = unbounded_channel::<ControlEvent>();
        let old_id = f
            .client
            .open(
                Route::Events {},
                Channel::new(move |body| {
                    let _ = delivered_tx.send(body.deserialize().unwrap());
                    Ok(())
                }),
            )
            .unwrap();
        seen_rx.await.unwrap();
        if !wait_head {
            assert_eq!(
                delivered_rx.recv().await,
                Some(ControlEvent::Head { status: 200 })
            );
            assert!(matches!(
                delivered_rx.recv().await,
                Some(ControlEvent::Chunk { .. })
            ));
        }
        drop(delivered_rx);

        // Both same-URL reload and navigation replace the document at Started, not Finished.
        f.client.page_load(Started).unwrap();
        assert!(f.client.0.requests.lock().unwrap().active.is_empty());

        let (release_tx, release_rx) = mpsc::channel();
        let (addr, new_server) = fake(move |mut stream, _| {
            stream
                .write_all(b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n1\r\ny\r\n")
                .unwrap();
            release_rx.recv_timeout(Duration::from_secs(3)).unwrap();
            stream.write_all(b"0\r\n\r\n").unwrap();
        });
        f.config(&addr);
        let (new_id, mut new_rx) = f.open(Route::Events {});
        assert_ne!(new_id, old_id);
        assert_eq!(
            new_rx.recv().await,
            Some(ControlEvent::Head { status: 200 })
        );
        assert!(matches!(
            new_rx.recv().await,
            Some(ControlEvent::Chunk { .. })
        ));

        // Old worker teardown may race new registration; neither it nor Finished may clear it.
        assert_eq!(
            tokio::time::timeout(Duration::from_secs(1), closed_rx)
                .await
                .unwrap()
                .unwrap()
                .unwrap(),
            0
        );
        f.client.page_load(Finished).unwrap();
        f.client.cancel(&old_id).unwrap();
        assert_eq!(f.client.0.requests.lock().unwrap().active.len(), 1);
        release_tx.send(()).unwrap();
        assert_eq!(collect(&mut new_rx).await, vec![ControlEvent::End]);
        server.join().unwrap();
        new_server.join().unwrap();
    }
}

#[tokio::test]
async fn destroy_cleanup_closes_socket_and_empties_registry() {
    let (seen_tx, seen_rx) = oneshot::channel();
    let (closed_tx, closed_rx) = oneshot::channel();
    let (addr, server) = fake(move |mut stream, _| {
        seen_tx.send(()).unwrap();
        let mut byte = [0];
        closed_tx.send(stream.read(&mut byte)).unwrap();
    });
    let f = Fixture::new(&addr);
    let (_, mut rx) = f.open(Route::Events {});
    seen_rx.await.unwrap();
    f.client.cancel_all().unwrap();
    assert!(f.client.0.requests.lock().unwrap().active.is_empty());
    assert_eq!(
        tokio::time::timeout(Duration::from_secs(1), closed_rx)
            .await
            .unwrap()
            .unwrap()
            .unwrap(),
        0
    );
    assert!(tokio::time::timeout(Duration::from_secs(1), rx.recv())
        .await
        .unwrap()
        .is_none());
    f.client.cancel_all().unwrap();
    server.join().unwrap();
}

#[tokio::test]
async fn preflight_connection_and_truncated_body_fail_with_only_safe_codes() {
    let unused = TcpListener::bind("127.0.0.1:0").unwrap();
    let addr = unused.local_addr().unwrap().to_string();
    drop(unused);
    let f = Fixture::new(&addr);
    let (_, mut rx) = f.open(Route::Snapshot {});
    assert_eq!(
        collect(&mut rx).await,
        vec![ControlEvent::Error {
            code: Code::ConnectFailed
        }]
    );
    let (addr, server) = fake(|mut stream, _| {
        stream.write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 100\r\nConnection: close\r\n\r\nSECRET_SENTINEL").unwrap();
    });
    f.config(&addr);
    let (_, mut rx) = f.open(Route::Snapshot {});
    let events = collect(&mut rx).await;
    assert_eq!(events.last(), Some(&ControlEvent::Error { code: Code::Io }));
    server.join().unwrap();
    fs::write(f.home.path().join("config"), "SECRET_SENTINEL").unwrap();
    let (_, mut rx) = f.open(Route::Snapshot {});
    assert_eq!(
        collect(&mut rx).await,
        vec![ControlEvent::Error {
            code: Code::ConfigInvalid
        }]
    );
}

#[test]
fn process_status_route_is_a_fixed_read_only_surface() {
    let route = Route::ProcessStatus {};
    assert!(route.validate().is_ok());
    assert_eq!(route.privacy_policy(), None);
    for extra in ["url", "body", "token"] {
        let mut raw = serde_json::json!({"kind": "process_status"});
        raw[extra] = serde_json::json!("SECRET");
        assert!(serde_json::from_value::<Route>(raw).is_err());
    }
}

#[tokio::test]
async fn process_status_route_uses_the_exact_get_path_and_four_kib_bound() {
    let body = r#"{"core":{"running":true,"rss_bytes":268435456},"privacy":{"running":false,"rss_bytes":null}}"#;
    let (addr, server) = fake(move |mut stream, request| {
        assert!(request.starts_with("GET /api/v3/status/processes HTTP/1.1"));
        assert!(request.ends_with("\r\n\r\n"));
        assert!(request
            .to_ascii_lowercase()
            .contains("\r\nauthorization: bearer "));
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
            body.len()
        )
        .unwrap();
    });
    let f = Fixture::new(&addr);
    let (_, mut rx) = f.open(Route::ProcessStatus {});
    let events = collect(&mut rx).await;
    assert_eq!(events.first(), Some(&ControlEvent::Head { status: 200 }));
    assert_eq!(events.last(), Some(&ControlEvent::End));
    let bytes: Vec<u8> = events
        .iter()
        .flat_map(|event| match event {
            ControlEvent::Chunk { base64 } => STANDARD.decode(base64).unwrap(),
            _ => vec![],
        })
        .collect();
    assert_eq!(bytes, body.as_bytes());
    server.join().unwrap();

    let (addr, server) = fake(|mut stream, _| {
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: 4097\r\nConnection: close\r\n\r\n"
        )
        .unwrap();
    });
    let f = Fixture::new(&addr);
    let (_, mut rx) = f.open(Route::ProcessStatus {});
    assert_eq!(
        collect(&mut rx).await.last(),
        Some(&ControlEvent::Error {
            code: Code::TooLarge
        })
    );
    server.join().unwrap();
}

#[tokio::test]
async fn quota_routes_derive_only_exact_paths_methods_and_bounded_responses() {
    for refresh in [false, true] {
        let route: Route = serde_json::from_value(
            serde_json::json!({"kind":"quota","provider":"go-b","refresh":refresh}),
        )
        .unwrap();
        let (addr, server) = fake(move |mut stream, request| {
            let expected = if refresh {
                "POST /api/v3/providers/go-b/quota/refresh HTTP/1.1"
            } else {
                "GET /api/v3/providers/go-b/quota HTTP/1.1"
            };
            assert!(request.starts_with(expected));
            assert!(request.ends_with("\r\n\r\n"));
            assert!(request
                .to_ascii_lowercase()
                .contains("authorization: bearer "));
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: 65537\r\nConnection: close\r\n\r\n"
            )
            .unwrap();
        });
        let f = Fixture::new(&addr);
        let (_, mut rx) = f.open(route);
        assert_eq!(
            collect(&mut rx).await.last(),
            Some(&ControlEvent::Error {
                code: Code::TooLarge
            })
        );
        server.join().unwrap();
    }
    for provider in ["../x", "a/b", "a%2fb", "a?x", "a\r\nb", "A", ""] {
        let route: Route = serde_json::from_value(
            serde_json::json!({"kind":"quota","provider":provider,"refresh":false}),
        )
        .unwrap();
        assert_eq!(route.validate(), Err(Code::SettingsInvalid));
    }
    for extra in ["url", "body", "token"] {
        let mut raw = serde_json::json!({"kind":"quota","provider":"a","refresh":true});
        raw[extra] = serde_json::json!("SECRET");
        assert!(serde_json::from_value::<Route>(raw).is_err());
    }
}

#[tokio::test]
async fn quota_value_route_reads_only_exact_get_choices_or_window_query() {
    for (raw, expected) in [
        (
            serde_json::json!({"kind":"quota_value"}),
            "GET /api/v3/quota/value HTTP/1.1",
        ),
        (
            serde_json::json!({"kind":"quota_value","provider":"go-b","window":"rolling"}),
            "GET /api/v3/quota/value?provider=go-b&window=rolling HTTP/1.1",
        ),
        (
            serde_json::json!({
                "kind":"quota_value","provider":"go-b","window":"rolling",
                "from":"2026-11-01T00:00:00Z","to":"2026-11-25T12:30:00.5Z"
            }),
            "GET /api/v3/quota/value?provider=go-b&window=rolling&from=2026-11-01T00:00:00Z&to=2026-11-25T12:30:00.5Z HTTP/1.1",
        ),
        (
            serde_json::json!({
                "kind":"quota_value","provider":"go-b","window":"rolling",
                "from":"2026-11-01T08:00:00+08:00"
            }),
            "GET /api/v3/quota/value?provider=go-b&window=rolling&from=2026-11-01T08:00:00%2B08:00 HTTP/1.1",
        ),
    ] {
        let route: Route = serde_json::from_value(raw).unwrap();
        let (addr, server) = fake(move |mut stream, request| {
            assert!(request.starts_with(expected));
            assert!(request.ends_with("\r\n\r\n"));
            let header = request.to_ascii_lowercase();
            assert!(header.contains("authorization: bearer "));
            assert!(header.contains("accept: application/json\r\n"));
            assert!(!header.contains("content-type:"));
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{{}}"
            )
            .unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_, mut rx) = fixture.open(route);
        assert_eq!(
            collect(&mut rx).await.first(),
            Some(&ControlEvent::Head { status: 200 })
        );
        server.join().unwrap();
    }
}

#[tokio::test]
async fn quota_value_route_bounds_the_response() {
    let (addr, server) = fake(move |mut stream, _| {
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: 524289\r\nConnection: close\r\n\r\n"
        )
        .unwrap();
    });
    let fixture = Fixture::new(&addr);
    let route: Route = serde_json::from_value(serde_json::json!({"kind":"quota_value"})).unwrap();
    let (_, mut rx) = fixture.open(route);
    assert_eq!(
        collect(&mut rx).await.last(),
        Some(&ControlEvent::Error {
            code: Code::TooLarge
        })
    );
    server.join().unwrap();
}

#[test]
fn quota_value_route_rejects_invalid_selectors_and_timestamps_before_io() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    listener.set_nonblocking(true).unwrap();
    let fixture = Fixture::new(&listener.local_addr().unwrap().to_string());
    let invalid = [
        serde_json::json!({"kind":"quota_value","provider":"p"}),
        serde_json::json!({"kind":"quota_value","window":"rolling"}),
        serde_json::json!({"kind":"quota_value","from":"2026-11-01T00:00:00Z"}),
        serde_json::json!({"kind":"quota_value","to":"2026-11-25T00:00:00Z"}),
        serde_json::json!({"kind":"quota_value","provider":"../p","window":"rolling"}),
        serde_json::json!({"kind":"quota_value","provider":"a?x","window":"rolling"}),
        serde_json::json!({"kind":"quota_value","provider":"A","window":"rolling"}),
        serde_json::json!({"kind":"quota_value","provider":"p","window":"rolling/other"}),
        serde_json::json!({"kind":"quota_value","provider":"p","window":""}),
    ];
    for raw in invalid {
        let route: Route = serde_json::from_value(raw.clone()).unwrap();
        assert_eq!(
            fixture.client.open(
                route,
                Channel::new(|_| panic!("invalid route emitted an event"))
            ),
            Err(Code::SettingsInvalid),
            "{raw}"
        );
    }
    for from in [
        "",
        "2026-11-25",
        "2026-11-25T00:00:00",
        "2026-11-25t00:00:00Z",
        "2026-02-30T00:00:00Z",
        "2026-11-25T24:00:00Z",
        "2026-11-25T00:60:00Z",
        "2026-11-25T00:00:60Z",
        "2026-11-25T00:00:00+24:00",
        "2026-11-25T00:00:00.Z",
        "2026-11-25T00:00:00Zx",
        "2026-11-25T00:00:00Z&provider=evil",
        "2026-11-25T00:00:00Z%26provider=evil",
        "2026-11-25 00:00:00Z",
        "é",
    ] {
        let route: Route = serde_json::from_value(serde_json::json!({
            "kind":"quota_value","provider":"p","window":"rolling","from":from
        }))
        .unwrap();
        assert_eq!(
            fixture.client.open(
                route,
                Channel::new(|_| panic!("invalid timestamp emitted an event"))
            ),
            Err(Code::SettingsInvalid),
            "{from}"
        );
    }
    for raw in [
        r#"{"kind":"quota_value","provider":null}"#,
        r#"{"kind":"quota_value","url":"http://evil.invalid/api/v3/quota/value"}"#,
        r#"{"kind":"quota_value","method":"POST"}"#,
        r#"{"kind":"quota_value","path":"/api/v3/quota/value/details"}"#,
        r#"{"kind":"quota_value","body":"{}"}"#,
        r#"{"kind":"quota_value","refresh":true}"#,
    ] {
        assert!(
            serde_json::from_str::<Route>(raw).is_err(),
            "accepted {raw}"
        );
    }
    assert!(matches!(listener.accept(), Err(e) if e.kind() == std::io::ErrorKind::WouldBlock));
}

#[tokio::test]
async fn usage_value_route_reads_only_the_exact_get_path() {
    let body = r#"{"accounts":[{"provider_id":"go-b","cumulative":{"usd":12.5,"status":"complete"},"last_30_days":{"usd":0.0042,"status":"partial"}}]}"#;
    let served = body.to_owned();
    let (addr, server) = fake(move |mut stream, request| {
        assert!(request.starts_with("GET /api/v3/usage/value HTTP/1.1"));
        assert!(request.ends_with("\r\n\r\n"));
        let header = request.to_ascii_lowercase();
        assert!(header.contains("authorization: bearer "));
        assert!(header.contains("accept: application/json\r\n"));
        assert!(!header.contains("content-type:"));
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{served}",
            served.len()
        )
        .unwrap();
    });
    let fixture = Fixture::new(&addr);
    let route: Route = serde_json::from_value(serde_json::json!({"kind":"usage_value"})).unwrap();
    let (_, mut rx) = fixture.open(route);
    let events = collect(&mut rx).await;
    assert_eq!(events.first(), Some(&ControlEvent::Head { status: 200 }));
    assert_eq!(events.last(), Some(&ControlEvent::End));
    assert_eq!(String::from_utf8(bytes(&events)).unwrap(), body);
    server.join().unwrap();

    let (addr, server) = fake(move |mut stream, _| {
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: 262145\r\nConnection: close\r\n\r\n"
        )
        .unwrap();
    });
    let fixture = Fixture::new(&addr);
    let route: Route = serde_json::from_value(serde_json::json!({"kind":"usage_value"})).unwrap();
    let (_, mut rx) = fixture.open(route);
    assert_eq!(
        collect(&mut rx).await.last(),
        Some(&ControlEvent::Error {
            code: Code::TooLarge
        })
    );
    server.join().unwrap();
}

#[test]
fn usage_value_route_rejects_extra_fields() {
    for raw in [
        r#"{"kind":"usage_value","provider":"p"}"#,
        r#"{"kind":"usage_value","url":"http://evil.invalid/api/v3/usage/value"}"#,
        r#"{"kind":"usage_value","method":"POST"}"#,
        r#"{"kind":"usage_value","query":"provider=p"}"#,
        r#"{"kind":"usage_value","body":"{}"}"#,
    ] {
        assert!(
            serde_json::from_str::<Route>(raw).is_err(),
            "accepted {raw}"
        );
    }
}

#[tokio::test]
async fn usage_concurrency_route_reads_only_exact_get_choices_or_day_query() {
    let discovery = serde_json::json!({
        "choices": [{"provider": "acme", "vendor": "opencode-go"}],
        "detail": null
    })
    .to_string();
    let detail = serde_json::json!({
        "choices": [],
        "detail": {
            "provider": "acme",
            "as_of_ms": 1_800_000,
            "limit_concurrency": null,
            "window": {"from_ms": 0, "to_ms": 1_800_000},
            "day": {"from_ms": 1_000_000, "to_ms": 1_800_000},
            "avg72": {
                "levels": [{"concurrency": 1, "sample_ms": 900_000, "total_tps": 900.0, "line_tps": null, "enough": true}],
                "summary": {"busy_ms": 1_560_000, "avg_concurrency": 1.4, "total_tps": 1000.5, "line_tps": null}
            },
            "today": {
                "levels": [],
                "summary": {"busy_ms": 0, "avg_concurrency": null, "total_tps": null, "line_tps": null},
                "series": []
            },
            "verdict": {"kind": "single", "best": null, "best_total_tps": null},
            "excluded": {"interrupted": 2, "open": 1}
        }
    })
    .to_string();
    for (raw, expected, body) in [
        (
            serde_json::json!({"kind":"usage_concurrency"}),
            "GET /api/v3/usage/concurrency HTTP/1.1",
            discovery,
        ),
        (
            serde_json::json!({
                "kind":"usage_concurrency","provider":"go-b",
                "day_start":"2026-11-25T13:00:00.000Z"
            }),
            "GET /api/v3/usage/concurrency?provider=go-b&day_start=2026-11-25T13:00:00.000Z HTTP/1.1",
            detail,
        ),
    ] {
        let route: Route = serde_json::from_value(raw).unwrap();
        let served = body.clone();
        let (addr, server) = fake(move |mut stream, request| {
            assert!(request.starts_with(expected));
            assert!(request.ends_with("\r\n\r\n"));
            let header = request.to_ascii_lowercase();
            assert!(header.contains("authorization: bearer "));
            assert!(header.contains("accept: application/json\r\n"));
            assert!(!header.contains("content-type:"));
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{served}",
                served.len()
            )
            .unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_, mut rx) = fixture.open(route);
        let events = collect(&mut rx).await;
        assert_eq!(events.first(), Some(&ControlEvent::Head { status: 200 }));
        assert_eq!(events.last(), Some(&ControlEvent::End));
        assert!(bytes(&events) == body.as_bytes());
        server.join().unwrap();
    }
}

#[tokio::test]
async fn usage_concurrency_route_rejects_an_invalid_success_body_before_chunks() {
    let valid = serde_json::json!({
        "choices": [],
        "detail": {
            "provider": "acme",
            "as_of_ms": 1_800_000,
            "limit_concurrency": 3,
            "window": {"from_ms": 0, "to_ms": 1_800_000},
            "day": {"from_ms": 1_000_000, "to_ms": 1_800_000},
            "avg72": {
                "levels": [{"concurrency": 1, "sample_ms": 900_000, "total_tps": 900.0, "line_tps": 850.0, "enough": true}],
                "summary": {"busy_ms": 1_560_000, "avg_concurrency": 1.4, "total_tps": 1000.5, "line_tps": null}
            },
            "today": {
                "levels": [{"concurrency": 1, "sample_ms": 60_000, "total_tps": 900.0, "line_tps": 900.0, "enough": false}],
                "summary": {"busy_ms": 60_000, "avg_concurrency": 1.0, "total_tps": 900.0, "line_tps": 900.0},
                "series": [
                    {"start_ms": 1_000_000, "busy_ms": 60_000, "avg_concurrency": 1.0, "total_tps": 900.0, "line_tps": 900.0},
                    {"start_ms": 1_800_000, "busy_ms": 0, "avg_concurrency": null, "total_tps": null, "line_tps": null}
                ]
            },
            "verdict": {"kind": "saturated_flat", "best": 2, "best_total_tps": 1200.0},
            "excluded": {"interrupted": 2, "open": 1}
        }
    });
    let mut bodies = Vec::new();
    bodies.push(r#"{}"#.to_owned());
    bodies.push(String::new());
    let mut unknown_root = valid.clone();
    unknown_root["extra"] = serde_json::json!(1);
    bodies.push(unknown_root.to_string());
    let mut unknown_nested = valid.clone();
    unknown_nested["detail"]["avg72"]["levels"][0]["extra"] = serde_json::json!(1);
    bodies.push(unknown_nested.to_string());
    let mut missing_nullable = valid.clone();
    missing_nullable["detail"]
        .as_object_mut()
        .unwrap()
        .remove("limit_concurrency");
    bodies.push(missing_nullable.to_string());
    let mut negative_rate = valid.clone();
    negative_rate["detail"]["avg72"]["levels"][0]["total_tps"] = serde_json::json!(-1.0);
    bodies.push(negative_rate.to_string());
    let mut unsafe_integer = valid.clone();
    unsafe_integer["detail"]["excluded"]["open"] = serde_json::json!(9_007_199_254_740_992i64);
    bodies.push(unsafe_integer.to_string());
    let mut oversized_level = valid.clone();
    oversized_level["detail"]["avg72"]["levels"][0]["concurrency"] = serde_json::json!(17);
    bodies.push(oversized_level.to_string());
    bodies.push(valid.to_string().replacen('{', "{\"choices\":[],", 1));
    bodies.push("[[],null]".to_owned());
    bodies.push(r#"{"choices":[["acme","" ]],"detail":null}"#.to_owned());
    for body in bodies {
        let served = body.clone();
        let (addr, server) = fake(move |mut stream, _| {
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{served}",
                served.len()
            )
            .unwrap();
        });
        let fixture = Fixture::new(&addr);
        let route: Route =
            serde_json::from_value(serde_json::json!({"kind":"usage_concurrency"})).unwrap();
        let (_, mut rx) = fixture.open(route);
        let events = collect(&mut rx).await;
        assert_eq!(
            events,
            [
                ControlEvent::Head { status: 200 },
                ControlEvent::Error {
                    code: Code::Protocol
                },
            ],
            "invalid success must not emit any body chunks: {body}"
        );
        server.join().unwrap();
    }
}

#[tokio::test]
async fn usage_concurrency_route_passes_non_success_bytes_unchanged() {
    let body = r#"{"error":{"code":"concurrency_unavailable"}}"#;
    for (status, reason) in [(400, "Bad Request"), (503, "Service Unavailable")] {
        let served = body.to_owned();
        let (addr, server) = fake(move |mut stream, _| {
            write!(
                stream,
                "HTTP/1.1 {status} {reason}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{served}",
                served.len()
            )
            .unwrap();
        });
        let fixture = Fixture::new(&addr);
        let route: Route =
            serde_json::from_value(serde_json::json!({"kind":"usage_concurrency"})).unwrap();
        let (_, mut rx) = fixture.open(route);
        let events = collect(&mut rx).await;
        assert_eq!(events.first(), Some(&ControlEvent::Head { status }));
        assert_eq!(events.last(), Some(&ControlEvent::End));
        assert!(bytes(&events) == body.as_bytes(), "status {status}");
        server.join().unwrap();
    }
}

#[tokio::test]
async fn usage_concurrency_route_keeps_size_safety_without_a_content_length() {
    // A response that declares nothing (chunked) still counts every chunk
    // against the existing 64 KiB bound, even though the success body is now
    // buffered for decoding.
    let chunk = vec![b'x'; 40 * 1024];
    let (addr, server) = fake(move |mut stream, _| {
        stream
            .write_all(
                b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n",
            )
            .unwrap();
        for _ in 0..2 {
            let _ = write!(stream, "{:x}\r\n", chunk.len());
            let _ = stream.write_all(&chunk);
            let _ = stream.write_all(b"\r\n");
        }
        let _ = stream.write_all(b"0\r\n\r\n");
    });
    let fixture = Fixture::new(&addr);
    let route: Route =
        serde_json::from_value(serde_json::json!({"kind":"usage_concurrency"})).unwrap();
    let (_, mut rx) = fixture.open(route);
    let events = collect(&mut rx).await;
    assert_eq!(
        events.last(),
        Some(&ControlEvent::Error {
            code: Code::TooLarge
        })
    );
    assert!(bytes(&events).is_empty());
    server.join().unwrap();
}

#[tokio::test]
async fn usage_concurrency_route_decodes_a_chunked_valid_success_body() {
    let body = " {\"detail\": null, \"choices\": []}\n";
    let first = body[..8].to_owned();
    let second = body[8..].to_owned();
    let (addr, server) = fake(move |mut stream, _| {
        stream
            .write_all(
                b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n",
            )
            .unwrap();
        for part in [&first, &second] {
            let _ = write!(stream, "{:x}\r\n", part.len());
            let _ = stream.write_all(part.as_bytes());
            let _ = stream.write_all(b"\r\n");
        }
        let _ = stream.write_all(b"0\r\n\r\n");
    });
    let fixture = Fixture::new(&addr);
    let route: Route =
        serde_json::from_value(serde_json::json!({"kind":"usage_concurrency"})).unwrap();
    let (_, mut rx) = fixture.open(route);
    let events = collect(&mut rx).await;
    assert_eq!(events.first(), Some(&ControlEvent::Head { status: 200 }));
    assert_eq!(events.last(), Some(&ControlEvent::End));
    assert!(bytes(&events) == body.as_bytes());
    server.join().unwrap();
}

#[tokio::test]
async fn usage_concurrency_route_bounds_the_response() {
    let (addr, server) = fake(move |mut stream, _| {
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: 65537\r\nConnection: close\r\n\r\n"
        )
        .unwrap();
    });
    let fixture = Fixture::new(&addr);
    let route: Route =
        serde_json::from_value(serde_json::json!({"kind":"usage_concurrency"})).unwrap();
    let (_, mut rx) = fixture.open(route);
    assert_eq!(
        collect(&mut rx).await.last(),
        Some(&ControlEvent::Error {
            code: Code::TooLarge
        })
    );
    server.join().unwrap();
}

#[test]
fn usage_concurrency_route_rejects_invalid_selectors_and_timestamps_before_io() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    listener.set_nonblocking(true).unwrap();
    let fixture = Fixture::new(&listener.local_addr().unwrap().to_string());
    let invalid = [
        serde_json::json!({"kind":"usage_concurrency","provider":"p"}),
        serde_json::json!({"kind":"usage_concurrency","day_start":"2026-11-25T13:00:00.000Z"}),
        serde_json::json!({"kind":"usage_concurrency","provider":"../p","day_start":"2026-11-25T13:00:00.000Z"}),
        serde_json::json!({"kind":"usage_concurrency","provider":"A","day_start":"2026-11-25T13:00:00.000Z"}),
        serde_json::json!({"kind":"usage_concurrency","provider":"p","day_start":"2026-11-25T13:00:00Z"}),
        serde_json::json!({"kind":"usage_concurrency","provider":"p","day_start":"2026-11-25t13:00:00.000Z"}),
        serde_json::json!({"kind":"usage_concurrency","provider":"p","day_start":"2026-11-25T13:00:00.000z"}),
        serde_json::json!({"kind":"usage_concurrency","provider":"p","day_start":"2026-11-25T13:00:00.000+00:00"}),
        serde_json::json!({"kind":"usage_concurrency","provider":"p","day_start":"2026-02-30T13:00:00.000Z"}),
        serde_json::json!({"kind":"usage_concurrency","provider":"p","day_start":"2026-11-25T24:00:00.000Z"}),
        serde_json::json!({"kind":"usage_concurrency","provider":"p","day_start":"2026-11-25T13:60:00.000Z"}),
        serde_json::json!({"kind":"usage_concurrency","provider":"p","day_start":"2026-11-25T13:00:60.000Z"}),
    ];
    for raw in invalid {
        let route: Route = serde_json::from_value(raw.clone()).unwrap();
        assert_eq!(
            fixture.client.open(
                route,
                Channel::new(|_| panic!("invalid route emitted an event"))
            ),
            Err(Code::SettingsInvalid),
            "{raw}"
        );
    }
    for timestamp in [
        "",
        "2026-11-25",
        "2026-11-25T13:00:00.00Z",
        "2026-11-25 13:00:00.000Z",
        "2026-11-25T13:00:00.000Z&provider=evil",
        "2026-11-25T13:00:00.000Z%26provider=evil",
        "é",
    ] {
        let route: Route = serde_json::from_value(serde_json::json!({
            "kind":"usage_concurrency","provider":"p","day_start":timestamp
        }))
        .unwrap();
        assert_eq!(
            fixture.client.open(
                route,
                Channel::new(|_| panic!("invalid timestamp emitted an event"))
            ),
            Err(Code::SettingsInvalid),
            "{timestamp}"
        );
    }
    for raw in [
        r#"{"kind":"usage_concurrency","provider":null}"#,
        r#"{"kind":"usage_concurrency","url":"http://evil.invalid/api/v3/usage/concurrency"}"#,
        r#"{"kind":"usage_concurrency","method":"POST"}"#,
        r#"{"kind":"usage_concurrency","path":"/api/v3/usage/concurrency/details"}"#,
        r#"{"kind":"usage_concurrency","body":"{}"}"#,
        r#"{"kind":"usage_concurrency","extra":true}"#,
    ] {
        assert!(
            serde_json::from_str::<Route>(raw).is_err(),
            "accepted {raw}"
        );
    }
    assert!(matches!(listener.accept(), Err(e) if e.kind() == std::io::ErrorKind::WouldBlock));
}

#[tokio::test]
async fn quota_auth_routes_derive_exact_methods_paths_bodies_and_bounds() {
    let revision = "a".repeat(64);
    let attempt = "b".repeat(32);
    let binding = "c".repeat(32);
    let cases = [
        (
            serde_json::json!({"kind":"quota_auth_get","provider":"od"}),
            "GET /api/v3/providers/od/quota-auth HTTP/1.1".to_owned(),
            None,
        ),
        (
            serde_json::json!({"kind":"quota_auth_start","provider":"od","config_revision":revision}),
            "POST /api/v3/providers/od/quota-auth/start HTTP/1.1".to_owned(),
            Some(format!(r#"{{"config_revision":"{revision}"}}"#)),
        ),
        (
            serde_json::json!({"kind":"quota_auth_poll","provider":"od","attempt_id":attempt}),
            "POST /api/v3/providers/od/quota-auth/poll HTTP/1.1".to_owned(),
            Some(format!(r#"{{"attempt_id":"{attempt}"}}"#)),
        ),
        (
            serde_json::json!({"kind":"quota_auth_confirm","provider":"od","attempt_id":attempt,"config_revision":revision}),
            "POST /api/v3/providers/od/quota-auth/confirm HTTP/1.1".to_owned(),
            Some(format!(
                r#"{{"attempt_id":"{attempt}","config_revision":"{revision}"}}"#
            )),
        ),
        (
            serde_json::json!({"kind":"quota_auth_cancel","provider":"od","attempt_id":attempt}),
            "POST /api/v3/providers/od/quota-auth/cancel HTTP/1.1".to_owned(),
            Some(format!(r#"{{"attempt_id":"{attempt}"}}"#)),
        ),
        (
            serde_json::json!({"kind":"quota_auth_remove","provider":"od","binding_revision":binding}),
            "DELETE /api/v3/providers/od/quota-auth HTTP/1.1".to_owned(),
            Some(format!(r#"{{"binding_revision":"{binding}"}}"#)),
        ),
    ];
    for (raw, method_path, expected_body) in cases {
        let route: Route = serde_json::from_value(raw).unwrap();
        let (addr, server) = fake(move |mut stream, request| {
            assert!(request.starts_with(&method_path));
            let header = request.to_ascii_lowercase();
            assert!(header.contains(&format!(
                "authorization: bearer {}",
                URL_SAFE_NO_PAD.encode([7; 32]).to_ascii_lowercase()
            )));
            assert!(header.contains("accept: application/json\r\n"));
            assert_eq!(
                header.contains("content-type: application/json"),
                expected_body.is_some()
            );
            assert_eq!(
                request.split_once("\r\n\r\n").unwrap().1,
                expected_body.clone().unwrap_or_default()
            );
            stream
                .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}")
                .unwrap();
        });
        let f = Fixture::new(&addr);
        let (_, mut rx) = f.open(route);
        let events = collect(&mut rx).await;
        assert_eq!(events.first(), Some(&ControlEvent::Head { status: 200 }));
        assert_eq!(events.last(), Some(&ControlEvent::End));
        server.join().unwrap();
    }
}

#[test]
fn quota_auth_routes_reject_invalid_selectors_and_extra_fields_before_io() {
    let f = Fixture::new("127.0.0.1:18788");
    for provider in [
        "".to_owned(),
        "A".into(),
        "../x".into(),
        "a/b".into(),
        "a%2fb".into(),
        "a?x".into(),
        "a\r\nb".into(),
        "a".repeat(65),
    ] {
        for raw in [
            serde_json::json!({"kind":"quota_auth_get","provider":provider}),
            serde_json::json!({"kind":"quota_auth_poll","provider":provider,"attempt_id":"b".repeat(32)}),
        ] {
            let route: Route = serde_json::from_value(raw).unwrap();
            assert_eq!(
                f.client.open(route, Channel::new(|_| panic!("no IO"))),
                Err(Code::SettingsInvalid)
            );
        }
    }
    for bad in [
        String::new(),
        "a".repeat(63),
        "A".repeat(64),
        format!("{}\n", "a".repeat(64)),
    ] {
        for raw in [
            serde_json::json!({"kind":"quota_auth_start","provider":"od","config_revision":bad}),
            serde_json::json!({"kind":"quota_auth_confirm","provider":"od","attempt_id":"b".repeat(32),"config_revision":bad}),
        ] {
            let route: Route = serde_json::from_value(raw).unwrap();
            assert_eq!(
                f.client.open(route, Channel::new(|_| panic!("no IO"))),
                Err(Code::SettingsInvalid)
            );
        }
    }
    for bad in [
        String::new(),
        "b".repeat(31),
        "b".repeat(33),
        "B".repeat(32),
    ] {
        for raw in [
            serde_json::json!({"kind":"quota_auth_poll","provider":"od","attempt_id":bad}),
            serde_json::json!({"kind":"quota_auth_cancel","provider":"od","attempt_id":bad}),
            serde_json::json!({"kind":"quota_auth_remove","provider":"od","binding_revision":bad}),
        ] {
            let route: Route = serde_json::from_value(raw).unwrap();
            assert_eq!(
                f.client.open(route, Channel::new(|_| panic!("no IO"))),
                Err(Code::SettingsInvalid)
            );
        }
    }
    for raw in [
        r#"{"kind":"quota_auth_get","provider":"od","body":"SECRET"}"#.to_owned(),
        r#"{"kind":"quota_auth_get","provider":"od","url":"https://open-design.ai/cloud/cli/activate?deviceId=a&userCode=b"}"#.to_owned(),
        r#"{"kind":"quota_auth_start","provider":"od","config_revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","url":"https://evil.invalid"}"#.to_owned(),
        r#"{"kind":"quota_auth_start","provider":"od"}"#.to_owned(),
        r#"{"kind":"quota_auth_confirm","provider":"od","attempt_id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}"#.to_owned(),
        r#"{"kind":"quota_auth_poll","provider":"od","attempt_id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","token":"SECRET"}"#.to_owned(),
        r#"{"kind":"quota-auth-get","provider":"od"}"#.to_owned(),
    ] {
        assert!(
            serde_json::from_str::<Route>(&raw).is_err(),
            "accepted {raw}"
        );
    }
}

#[tokio::test]
async fn quota_auth_routes_bound_responses_and_reuse_the_ten_second_timeout() {
    let (addr, server) = fake(move |mut stream, _| {
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: 65537\r\nConnection: close\r\n\r\n"
        )
        .unwrap();
    });
    let f = Fixture::new(&addr);
    let (_, mut rx) = f.open(Route::QuotaAuthGet {
        provider: "od".into(),
    });
    assert_eq!(
        collect(&mut rx).await.last(),
        Some(&ControlEvent::Error {
            code: Code::TooLarge
        })
    );
    server.join().unwrap();

    let (addr, server) = fake(move |mut stream, _| {
        stream
            .write_all(b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n")
            .unwrap();
        thread::sleep(Duration::from_millis(10_300));
    });
    let f = Fixture::new(&addr);
    let started = Instant::now();
    let (_, mut rx) = f.open(Route::QuotaAuthPoll {
        provider: "od".into(),
        attempt_id: "b".repeat(32),
    });
    assert_eq!(
        collect(&mut rx).await.last(),
        Some(&ControlEvent::Error {
            code: Code::Timeout
        })
    );
    assert!(started.elapsed() >= Duration::from_secs(9));
    assert!(started.elapsed() < Duration::from_secs(12));
    server.join().unwrap();
}

#[test]
fn history_native_allowlist_and_input_bounds() {
    let query: Route = serde_json::from_str(r#"{"kind":"history_query","body":"{}"}"#).unwrap();
    assert!(query.validate().is_ok());
    let detail: Route = serde_json::from_str(
        r#"{"kind":"history_detail","request_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}"#,
    )
    .unwrap();
    assert!(detail.validate().is_ok());
    assert!(serde_json::from_str::<Route>(
        r#"{"kind":"history_query","body":"{}","url":"https://evil.invalid","token":"SECRET"}"#
    )
    .is_err());
    assert!(Route::HistoryQuery {
        body: "x".repeat(8193)
    }
    .validate()
    .is_err());
    assert!(Route::HistoryDetail {
        request_id: "../token".into()
    }
    .validate()
    .is_err());
}

#[test]
fn runtime_image_refusals_native_allowlist() {
    let route: Route = serde_json::from_str(r#"{"kind":"runtime_image_refusals"}"#).unwrap();
    assert!(route.validate().is_ok());
    for raw in [
        r#"{"kind":"runtime_image_refusals","url":"https://evil.invalid"}"#,
        r#"{"kind":"runtime_image_refusals","token":"SECRET"}"#,
        r#"{"kind":"runtime_image_refusals","method":"POST"}"#,
    ] {
        assert!(serde_json::from_str::<Route>(raw).is_err(), "{raw}");
    }
}

#[test]
fn catalog_native_allowlist() {
    let list: Route = serde_json::from_str(
        r#"{"kind":"provider_models_list","provider":"p","limit":50,"cursor":null}"#,
    )
    .unwrap();
    assert!(list.validate().is_ok());
    for raw in [
        r#"{"kind":"provider_models_list","provider":"p","limit":50,"catalog_provider":"openai"}"#,
        r#"{"kind":"provider_models_list","provider":"p","limit":50,"catalog_provider":"302ai"}"#,
        r#"{"kind":"provider_models_list","provider":"p","limit":50,"catalog_provider":"wafer.ai"}"#,
        r#"{"kind":"provider_models_list","provider":"p","limit":100,"cursor":"next","catalog_provider":"amazon-bedrock"}"#,
        r#"{"kind":"provider_models_list","provider":"p","limit":50,"cursor":null,"catalog_provider":null}"#,
    ] {
        let route: Route = serde_json::from_str(raw).unwrap();
        assert!(route.validate().is_ok(), "{raw}");
    }
    for raw in [
        r#"{"kind":"provider_models_list","provider":"p","catalog_provider":"openai"}"#,
        r#"{"kind":"provider_models_list","provider":"p","limit":50,"catalog_provider":"openai","catalog_provider":"anthropic"}"#,
        r#"{"kind":"provider_models_list","provider":"p","limit":50,"catalog_provider":"openai","url":"https://evil.invalid"}"#,
        r#"{"kind":"provider_models_list","provider":"p","limit":50,"catalog_provider":"openai","query":"catalog_provider=anthropic"}"#,
        r#"{"kind":"provider_models_list","provider":"p","limit":50,"catalog_provider":"openai","method":"POST"}"#,
        r#"{"kind":"provider_models_list","provider":"p","limit":50,"catalog_provider":"openai","path":"/api/v3/catalog/refresh"}"#,
        r#"{"kind":"provider_models_refresh","provider":"p","catalog_provider":"openai"}"#,
        r#"{"kind":"catalog_refresh","catalog_provider":"openai"}"#,
        r#"{"kind":"catalog_refresh","url":"https://evil.invalid"}"#,
    ] {
        assert!(serde_json::from_str::<Route>(raw).is_err(), "{raw}");
    }
    for value in [
        String::new(),
        "openai;other".into(),
        "../openai".into(),
        "openai/other".into(),
        "openai&limit=1".into(),
        "openai&limit=1&cursor=next".into(),
        "openai&catalog_provider=anthropic".into(),
        "openai=1".into(),
        "openai?x=1".into(),
        "openai#fragment".into(),
        "open ai".into(),
        "openai ".into(),
        "OpenAI".into(),
        "openai\n".into(),
        "%6fpenai".into(),
        "openai:443".into(),
        "https://models.dev".into(),
        "a".repeat(65),
    ] {
        assert!(
            Route::ProviderModelsList {
                provider: "p".into(),
                limit: 50,
                cursor: None,
                catalog_provider: Some(value.clone()),
            }
            .validate()
            .is_err(),
            "{value:?}"
        );
    }
    assert!(Route::ProviderModelsList {
        provider: "p".into(),
        limit: 50,
        cursor: None,
        catalog_provider: Some("a".repeat(64)),
    }
    .validate()
    .is_ok());
    assert!(Route::ProviderModelsList {
        provider: "../token".into(),
        limit: 50,
        cursor: None,
        catalog_provider: Some("openai".into()),
    }
    .validate()
    .is_err());
    assert!(Route::ProviderModelsList {
        provider: "p".into(),
        limit: 101,
        cursor: None,
        catalog_provider: Some("openai".into()),
    }
    .validate()
    .is_err());
    assert!(Route::ProviderModelsList {
        provider: "p".into(),
        limit: 50,
        cursor: Some("x".repeat(2049)),
        catalog_provider: Some("openai".into()),
    }
    .validate()
    .is_err());
    assert!(Route::ProviderModelsList {
        provider: "p".into(),
        limit: 50,
        cursor: Some("x".repeat(2024)),
        catalog_provider: None,
    }
    .validate()
    .is_ok());
    assert!(Route::ProviderModelsList {
        provider: "p".into(),
        limit: 50,
        cursor: Some("x".repeat(2000)),
        catalog_provider: Some("openai".into()),
    }
    .validate()
    .is_ok());
    assert!(Route::ProviderModelsList {
        provider: "p".into(),
        limit: 50,
        cursor: Some("x".repeat(2001)),
        catalog_provider: Some("openai".into()),
    }
    .validate()
    .is_err());
    assert!(Route::ProviderModelsList {
        provider: "p".into(),
        limit: 50,
        cursor: Some("x".repeat(2024)),
        catalog_provider: Some("openai".into()),
    }
    .validate()
    .is_err());
}

#[test]
fn models_preview_native_allowlist_and_body_bound() {
    let body = r#"{"protocol":"openai-chat","preset":null,"base_url":"https://p.invalid/v1","credential":{"type":"api","key":"SECRET"}}"#;
    let route: Route =
        serde_json::from_value(serde_json::json!({"kind":"models_preview","body":body})).unwrap();
    assert!(route.validate().is_ok());
    for raw in [
        r#"{"kind":"models_preview","body":{},"url":"https://evil.invalid"}"#,
        r#"{"kind":"models_preview","body":{},"path":"/api/v3/catalog/refresh"}"#,
        r#"{"kind":"models_preview","body":{},"method":"GET"}"#,
        r#"{"kind":"models_preview"}"#,
        r#"{"kind":"models_preview","body":"{}","token":"SECRET"}"#,
    ] {
        assert!(serde_json::from_str::<Route>(raw).is_err(), "{raw}");
    }
    let exact = "x".repeat(16 * 1024);
    let route: Route =
        serde_json::from_value(serde_json::json!({"kind":"models_preview","body":exact})).unwrap();
    assert!(route.validate().is_ok());
    let over = "x".repeat(16 * 1024 + 1);
    let route: Route =
        serde_json::from_value(serde_json::json!({"kind":"models_preview","body":over})).unwrap();
    assert_eq!(route.validate(), Err(Code::TooLarge));
}

#[tokio::test]
async fn models_preview_transport_path_method_body_and_response_bound() {
    let body = r#"{"protocol":"openai-chat","preset":null,"base_url":"https://p.invalid/v1","credential":{"type":"api","key":"SECRET"}}"#;
    let expected = body.to_string();
    let (addr, server) = fake(move |mut stream, request| {
        assert!(
            request.starts_with("POST /api/v3/models/preview HTTP/1.1\r\n"),
            "request was {request}"
        );
        assert!(request
            .to_ascii_lowercase()
            .contains("\r\nauthorization: bearer "));
        assert!(request
            .to_ascii_lowercase()
            .contains("\r\ncontent-type: application/json"));
        assert_eq!(request.split_once("\r\n\r\n").unwrap().1, expected);
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{{}}"
        )
        .unwrap();
    });
    let fixture = Fixture::new(&addr);
    let route: Route =
        serde_json::from_value(serde_json::json!({"kind":"models_preview","body":body})).unwrap();
    let (_, mut rx) = fixture.open(route);
    let events = collect(&mut rx).await;
    assert_eq!(events.first(), Some(&ControlEvent::Head { status: 200 }));
    assert_eq!(events.last(), Some(&ControlEvent::End));
    assert_eq!(bytes(&events), b"{}");
    server.join().unwrap();

    let (addr, server) = fake(move |mut stream, _| {
        stream
            .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 4194305\r\nConnection: close\r\n\r\n")
            .unwrap();
    });
    let fixture = Fixture::new(&addr);
    let route: Route =
        serde_json::from_value(serde_json::json!({"kind":"models_preview","body":body})).unwrap();
    let (_, mut rx) = fixture.open(route);
    let events = collect(&mut rx).await;
    assert_eq!(events.first(), Some(&ControlEvent::Head { status: 200 }));
    assert_eq!(
        events.last(),
        Some(&ControlEvent::Error {
            code: Code::TooLarge
        })
    );
    server.join().unwrap();
}

#[tokio::test]
async fn routing_extensions_native_response_bounds() {
    let body = r#"{"version":1,"allocation_modes":[],"first_token_timeout":false,"patience":false,"image_describer":false,"whole_upstream":false,"context_breakdown":false,"cost":false,"quota_expiring":false,"session_titles":false}"#;
    let served = body.to_string();
    let (addr, server) = fake(move |mut stream, request| {
        assert!(request.starts_with("GET /api/v3/routing/extensions HTTP/1.1\r\n"));
        assert!(request
            .to_ascii_lowercase()
            .contains("\r\nauthorization: bearer "));
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{served}",
            served.len()
        )
        .unwrap();
    });
    let fixture = Fixture::new(&addr);
    let (_, mut rx) = fixture.open(Route::RoutingExtensions {});
    let events = collect(&mut rx).await;
    assert_eq!(events.first(), Some(&ControlEvent::Head { status: 200 }));
    assert_eq!(events.last(), Some(&ControlEvent::End));
    let received: Vec<u8> = events
        .iter()
        .flat_map(|event| match event {
            ControlEvent::Chunk { base64 } => STANDARD.decode(base64).unwrap(),
            _ => vec![],
        })
        .collect();
    assert_eq!(received, body.as_bytes());
    server.join().unwrap();
}

#[tokio::test]
async fn failover_native_response_bounds() {
    let mut statuses = vec![400, 401, 402, 403, 404, 408, 422, 429];
    statuses.extend(500..=599);
    let body = serde_json::json!({
        "version": 2,
        "max_attempts": 2,
        "retryable_statuses": statuses,
    })
    .to_string();
    assert!(body.len() < 4 * 1024);
    let served = body.clone();
    let (addr, server) = fake(move |mut stream, request| {
        assert!(request.starts_with("GET /api/v3/failover/capabilities HTTP/1.1\r\n"));
        assert!(request
            .to_ascii_lowercase()
            .contains("\r\nauthorization: bearer "));
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{served}",
            served.len()
        )
        .unwrap();
    });
    let fixture = Fixture::new(&addr);
    let (_, mut rx) = fixture.open(Route::FailoverCapabilities {});
    let events = collect(&mut rx).await;
    assert_eq!(events.first(), Some(&ControlEvent::Head { status: 200 }));
    assert_eq!(events.last(), Some(&ControlEvent::End));
    let received: Vec<u8> = events
        .iter()
        .flat_map(|event| match event {
            ControlEvent::Chunk { base64 } => STANDARD.decode(base64).unwrap(),
            _ => vec![],
        })
        .collect();
    assert_eq!(received, body.as_bytes());
    server.join().unwrap();

    for health in [false, true] {
        for declared in [false, true] {
            let limit = if health { 32 * 1024 } else { 4 * 1024 };
            let (addr, server) = fake(move |mut stream, _| {
                if declared {
                    let _ = write!(
                        stream,
                        "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                        limit + 1
                    );
                } else {
                    let _=stream.write_all(b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n");
                    let data = vec![b'x'; limit + 1];
                    let _ = write!(stream, "{:x}\r\n", data.len());
                    let _ = stream.write_all(&data);
                    let _ = stream.write_all(b"\r\n0\r\n\r\n");
                }
            });
            let f = Fixture::new(&addr);
            let route = if health {
                Route::ProviderHealth {
                    provider: "p".into(),
                }
            } else {
                Route::FailoverCapabilities {}
            };
            let (_, mut rx) = f.open(route);
            let events = collect(&mut rx).await;
            assert_eq!(
                events.last(),
                Some(&ControlEvent::Error {
                    code: Code::TooLarge
                })
            );
            assert!(bytes(&events).len() <= limit);
            server.join().unwrap();
        }
    }
    assert!(Route::ProviderHealth {
        provider: "../token".into()
    }
    .validate()
    .is_err());
    for value in [
        serde_json::json!({"kind":"failover_capabilities","url":"https://evil.invalid"}),
        serde_json::json!({"kind":"failover_capabilities","query":"x=1"}),
        serde_json::json!({"kind":"failover_capabilities","method":"POST"}),
    ] {
        assert!(serde_json::from_value::<Route>(value).is_err());
    }
}

#[tokio::test]
async fn strict_control_routes_use_only_fixed_native_bodies() {
    let scope = "a".repeat(32);
    let body =
        r#"{"selection_revision":0,"endpoint":"build","provider":"p","model":"build"}"#.to_owned();
    for (route, expected, expected_body) in [
        (
            Route::StrictScopes {},
            "GET /api/v3/opencode/scopes HTTP/1.1".to_owned(),
            String::new(),
        ),
        (
            Route::StrictSelect {
                scope: scope.clone(),
                selection_revision: 0,
                endpoint: "build".into(),
                provider: "p".into(),
                model: "build".into(),
            },
            format!("POST /api/v3/opencode/scopes/{scope}/selection HTTP/1.1"),
            body,
        ),
        (
            Route::StrictRevoke {
                scope: scope.clone(),
            },
            format!("DELETE /api/v3/opencode/scopes/{scope} HTTP/1.1"),
            String::new(),
        ),
    ] {
        assert!(route.validate().is_ok());
        let (addr, server) = fake(move |mut stream, request| {
            assert!(request.starts_with(&expected));
            assert_eq!(request.split_once("\r\n\r\n").unwrap().1, expected_body);
            stream
                .write_all(b"HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n{}")
                .unwrap();
        });
        let f = Fixture::new(&addr);
        let (_, mut rx) = f.open(route);
        assert_eq!(
            collect(&mut rx).await,
            vec![
                ControlEvent::Head { status: 200 },
                ControlEvent::Chunk {
                    base64: "e30=".into()
                },
                ControlEvent::End
            ]
        );
        server.join().unwrap();
    }
    for value in [
        serde_json::json!({"kind":"strict_select","scope":"short","selection_revision":0,"endpoint":"build","provider":"p","model":"build"}),
        serde_json::json!({"kind":"strict_select","scope":"a".repeat(32),"selection_revision":0,"endpoint":"build","provider":"p","model":"other"}),
        serde_json::json!({"kind":"strict_select","scope":"a".repeat(32),"selection_revision":0,"endpoint":"../x","provider":"p","model":"../x"}),
        serde_json::json!({"kind":"strict_revoke","scope":"../x"}),
    ] {
        assert!(serde_json::from_value::<Route>(value.clone())
            .unwrap()
            .validate()
            .is_err());
    }
}

// Real feature-4 bytes from the Go control contract. Rust keeps this response
// opaque; the test only proves the fixed transport forwards it unchanged.
const EXACT4_CAPABILITIES: &str = r#"{"version":4,"max_attempts":4,"default_attempts":2,"retryable_statuses":[400,401,402,403,404,408,422,429,500,501,502,503,504,505,506,507,508,509,510,511,512,513,514,515,516,517,518,519,520,521,522,523,524,525,526,527,528,529,530,531,532,533,534,535,536,537,538,539,540,541,542,543,544,545,546,547,548,549,550,551,552,553,554,555,556,557,558,559,560,561,562,563,564,565,566,567,568,569,570,571,572,573,574,575,576,577,578,579,580,581,582,583,584,585,586,587,588,589,590,591,592,593,594,595,596,597,598,599],"limits":{"units":["requests","tokens"],"windows":["second","minute"],"max_rates":4,"max_concurrency":1024,"max_global_concurrency":128}}"#;

// Exact feature 5 is the feature-4 body plus the closed allocation declaration.
const EXACT5_CAPABILITIES: &str = r#"{"version":5,"max_attempts":4,"default_attempts":2,"retryable_statuses":[400,401,402,403,404,408,422,429,500,501,502,503,504,505,506,507,508,509,510,511,512,513,514,515,516,517,518,519,520,521,522,523,524,525,526,527,528,529,530,531,532,533,534,535,536,537,538,539,540,541,542,543,544,545,546,547,548,549,550,551,552,553,554,555,556,557,558,559,560,561,562,563,564,565,566,567,568,569,570,571,572,573,574,575,576,577,578,579,580,581,582,583,584,585,586,587,588,589,590,591,592,593,594,595,596,597,598,599],"limits":{"units":["requests","tokens"],"windows":["second","minute"],"max_rates":4,"max_concurrency":1024,"max_global_concurrency":128},"allocation":{"modes":["sequential","balanced"],"scope":"actual_path","retry_429":"shared_attempts"}}"#;

fn allocation_config_body() -> String {
    serde_json::json!({
        "router_version": 6,
        "base_revision": "rev-old",
        "models": [{"id": "m", "context_limit": 8192, "output_limit": 4096}],
        "providers": [
            {
                "id": "p1",
                "protocol": "openai-chat",
                "preset": null,
                "base_url": "http://127.0.0.1:19001",
                "auth": {"type": "keep"},
                "limits": {"concurrency": 2, "rates": [{"unit": "requests", "per": "minute", "limit": 60}]},
                "models": [{"model": "m", "limits": {"rates": [{"unit": "tokens", "per": "second", "limit": 5}]}}],
            },
            {
                "id": "p2",
                "protocol": "openai-responses",
                "preset": null,
                "base_url": "http://127.0.0.1:19002",
                "auth": {"type": "keep"},
                "models": [{"model": "m", "limits": {}}],
            },
            {
                "id": "p3",
                "protocol": "anthropic-messages",
                "preset": null,
                "base_url": "http://127.0.0.1:19003",
                "auth": {"type": "keep"},
                "models": [{"model": "m", "limits": {}}],
            }
        ],
        "links": [{
            "id": "build",
            "models": ["m"],
            "model": "m",
            "route": [{"group": "bal"}],
            "attempts": 2,
        }],
        "max_concurrent_requests": 16,
        "schedules": [{
            "id": "peak",
            "name": "Peak",
            "timezone": "UTC",
            "when": {"time": {"start": "09:00", "end": "12:00"}},
        }],
        "groups": [
            {
                "id": "seq",
                "name": "Sequential",
                "kind": "allocation",
                "mode": "sequential",
                "members": [{"provider": "p1"}, {"provider": "p2"}],
            },
            {
                "id": "bal",
                "name": "Balanced",
                "kind": "allocation",
                "mode": "balanced",
                "members": [{"group": "seq"}, {"provider": "p3"}],
            }
        ],
    })
    .to_string()
}

fn allocation_preview_body() -> String {
    serde_json::json!({
        "at": "2026-11-12T10:00:00Z",
        "draft": {
            "groups": [{
                "id": "seq",
                "name": "Sequential",
                "kind": "allocation",
                "mode": "sequential",
                "members": [{"provider": "p1"}],
            }],
        },
        "subject": {"route": "build"},
    })
    .to_string()
}

fn allocation_preview_response() -> String {
    serde_json::json!({
        "route": {
            "order": [],
            "cut": 2,
            "incompatible": [],
            "reasons": [],
            "next_change": null,
            "next_order": [],
            "pin_expires_at": null,
            "cooling_now": [],
            "allocation": {
                "state": "complete",
                "as_of": "2026-11-12T10:00:00Z",
                "tree": {
                    "items": [{
                        "key": "route[0]",
                        "kind": "allocation",
                        "group_id": "seq",
                        "mode": "sequential",
                        "card": {"group": "seq"},
                        "source": [{"kind": "route", "index": 0}],
                        "conditions": [],
                        "children": [],
                    }],
                    "evaluated_at": "2026-11-12T10:00:00Z",
                    "has_allocation": true,
                    "errors": [],
                },
                "loads": [{
                    "node_key": "route[0]",
                    "known": false,
                    "provider": {"concurrency": null, "effective": null},
                    "model": {"concurrency": null, "effective": null},
                }],
                "decisions": [],
                "pin": null,
            },
        },
    })
    .to_string()
}

fn allocation_observation_response() -> String {
    let path = serde_json::json!({
        "source": [{"kind": "route", "index": 0}],
        "nodes": [{
            "node_key": "route[0]",
            "group_id": "seq",
            "member": {"kind": "provider", "id": "p1"},
            "rule_epoch": "1",
            "binding_revision": "1",
        }],
    });
    serde_json::json!({
        "request": {
            "request_id": "c".repeat(32),
            "session_hash": "b".repeat(64),
            "endpoint": "deepseek",
            "provider": "p1",
            "model": "m",
            "upstream_model": "m",
            "turn": "continuation",
            "decision": "turn_continuation",
            "selection_generation": "1",
            "started_at": "2026-11-12T10:00:00Z",
            "dispatch_at": null,
            "finished_at": null,
            "first_byte_at": null,
            "duration_ms": null,
            "ttft_ms": null,
            "upstream_status": null,
            "status": "inflight",
            "commit_state": "no",
            "error_code": null,
            "usage": {
                "prompt_tokens": null,
                "cached_tokens": null,
                "output_tokens": null,
                "state": "missing",
            },
            "allocation": {
                "state": "bound",
                "scope": "allocation",
                "reason": "initial",
                "path": path,
                "attempts": [{"number": 1, "scope": "allocation", "path": path}],
                "waits": [{"attempt": 1, "kind": "capacity", "elapsed_ms": "0"}],
                "revision": "1",
                "generation": "1",
            },
        },
        "skips": [],
        "attempts": [],
        "decision": {},
    })
    .to_string()
}

fn allocation_snapshot_response() -> String {
    serde_json::json!({
        "server_epoch": "allocation-epoch",
        "selections": [{
            "endpoint": "build",
            "current": "p1",
            "generation": "1",
            "selected_at": "2026-11-12T10:00:00Z",
            "default": null,
            "reset_from": null,
            "finishing_sessions": {},
            "allocation": {
                "state": "unavailable",
                "as_of": "2026-11-12T10:00:00Z",
                "tree": null,
                "loads": [],
                "decisions": [],
                "pin": null,
            },
        }],
        "sessions": [],
        "recent_requests": [],
    })
    .to_string()
}

fn pad_to(mut body: String, size: usize) -> String {
    assert!(body.len() <= size);
    body.push_str(&" ".repeat(size - body.len()));
    body
}

#[tokio::test]
async fn allocation_control_contract_bounds() {
    // Capabilities stay on the single GET route. Rust must not decode or
    // downgrade the feature-5 allocation object into a feature-4 shape.
    for served in [EXACT4_CAPABILITIES, EXACT5_CAPABILITIES] {
        let expected = served.as_bytes().to_vec();
        let response = served.to_string();
        let (addr, server) = fake(move |mut stream, request| {
            assert!(request.starts_with("GET /api/v3/failover/capabilities HTTP/1.1\r\n"));
            assert!(request
                .to_ascii_lowercase()
                .contains("\r\nauthorization: bearer "));
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{response}",
                response.len()
            )
            .unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_, mut rx) = fixture.open(Route::FailoverCapabilities {});
        let events = collect(&mut rx).await;
        assert_eq!(events.first(), Some(&ControlEvent::Head { status: 200 }));
        assert_eq!(events.last(), Some(&ControlEvent::End));
        assert_eq!(bytes(&events), expected);
        server.join().unwrap();
    }
    assert!(!EXACT4_CAPABILITIES.contains("\"allocation\""));
    assert!(EXACT5_CAPABILITIES.contains(
        r#""allocation":{"modes":["sequential","balanced"],"scope":"actual_path","retry_429":"shared_attempts"}"#
    ));
    let (addr, server) = fake(move |mut stream, _| {
        let _ = write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
            4 * 1024 + 1
        );
    });
    let fixture = Fixture::new(&addr);
    let (_, mut rx) = fixture.open(Route::FailoverCapabilities {});
    assert_eq!(
        collect(&mut rx).await.last(),
        Some(&ControlEvent::Error {
            code: Code::TooLarge
        })
    );
    server.join().unwrap();

    // A whole router-6 allocation config remains opaque and byte-identical.
    let config = allocation_config_body();
    let forwarded = config.clone();
    let (addr, server) = fake(move |mut stream, request| {
        assert!(request.starts_with("PUT /api/v3/config HTTP/1.1\r\n"));
        assert_eq!(request.split_once("\r\n\r\n").unwrap().1, forwarded);
        let response = r#"{"revision":"rev-next","router_version":6}"#;
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{response}",
            response.len()
        )
        .unwrap();
    });
    let fixture = Fixture::new(&addr);
    let (_, mut rx) = fixture.open(Route::ConfigPut { body: config });
    let events = collect(&mut rx).await;
    assert_eq!(
        bytes(&events),
        b"{\"revision\":\"rev-next\",\"router_version\":6}"
    );
    assert_eq!(events.last(), Some(&ControlEvent::End));
    server.join().unwrap();

    // The preview request carries the allocation draft; its allocation response
    // is forwarded without inventing a legacy route/group shape.
    let preview = allocation_preview_body();
    let forwarded = preview.clone();
    let response = allocation_preview_response();
    let served = response.clone();
    let (addr, server) = fake(move |mut stream, request| {
        assert!(request.starts_with("POST /api/v3/routing/preview HTTP/1.1\r\n"));
        assert_eq!(request.split_once("\r\n\r\n").unwrap().1, forwarded);
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{served}",
            served.len()
        )
        .unwrap();
    });
    let fixture = Fixture::new(&addr);
    let (_, mut rx) = fixture.open(Route::RoutingPreview { body: preview });
    let events = collect(&mut rx).await;
    assert_eq!(bytes(&events), response.as_bytes());
    assert_eq!(events.last(), Some(&ControlEvent::End));
    server.join().unwrap();

    // A history detail observation keeps its per-attempt scope and path.
    let response = allocation_observation_response();
    let served = response.clone();
    let (addr, server) = fake(move |mut stream, request| {
        assert!(request.starts_with(
            "GET /api/v3/history/requests/cccccccccccccccccccccccccccccccc HTTP/1.1\r\n"
        ));
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{served}",
            served.len()
        )
        .unwrap();
    });
    let fixture = Fixture::new(&addr);
    let (_, mut rx) = fixture.open(Route::HistoryDetail {
        request_id: "c".repeat(32),
    });
    let events = collect(&mut rx).await;
    assert_eq!(bytes(&events), response.as_bytes());
    assert_eq!(events.last(), Some(&ControlEvent::End));
    server.join().unwrap();

    // Unknown IPC fields, pseudo URLs, paths and methods never become a route.
    for raw in [
        serde_json::json!({"kind":"config_put","body":"{}","url":"http://127.0.0.1:1/config"}),
        serde_json::json!({"kind":"routing_preview","body":"{}","path":"/api/v3/config"}),
        serde_json::json!({"kind":"history_detail","request_id":"c".repeat(32),"method":"DELETE"}),
        serde_json::json!({"kind":"failover_capabilities","method":"POST"}),
        serde_json::json!({"kind":"snapshot","query":"x=1"}),
        serde_json::json!({"kind":"allocation_preview"}),
    ] {
        assert!(serde_json::from_value::<Route>(raw).is_err());
    }
    for route in [
        Route::ProviderHealth {
            provider: "http://127.0.0.1:1".into(),
        },
        Route::Model {
            endpoint: "http://evil.invalid".into(),
            model: "m".into(),
        },
        Route::HistoryDetail {
            request_id: "../../control-token".into(),
        },
    ] {
        assert_eq!(route.validate(), Err(Code::SettingsInvalid));
    }
}

#[tokio::test]
async fn allocation_native_body_limits() {
    // Request limits compare UTF-8 bytes before any IO, matching Go's
    // 256 KiB configuration and preview request bounds.
    let exact_config = pad_to(allocation_config_body(), 256 * 1024);
    let exact_preview = pad_to(allocation_preview_body(), 256 * 1024);
    for (body, route) in [
        (
            exact_config.clone(),
            Route::ConfigPut {
                body: exact_config.clone(),
            },
        ),
        (
            exact_preview.clone(),
            Route::RoutingPreview {
                body: exact_preview.clone(),
            },
        ),
    ] {
        assert!(route.validate().is_ok());
        let forwarded = body;
        let (addr, server) = fake(move |mut stream, request| {
            assert_eq!(request.split_once("\r\n\r\n").unwrap().1, forwarded);
            stream
                .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}")
                .unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_, mut rx) = fixture.open(route);
        assert_eq!(collect(&mut rx).await.last(), Some(&ControlEvent::End));
        server.join().unwrap();
    }

    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    listener.set_nonblocking(true).unwrap();
    let fixture = Fixture::new(&listener.local_addr().unwrap().to_string());
    for route in [
        Route::ConfigPut {
            body: pad_to(allocation_config_body(), 256 * 1024 + 1),
        },
        Route::RoutingPreview {
            body: pad_to(allocation_preview_body(), 256 * 1024 + 1),
        },
        Route::ConfigPut {
            body: "é".repeat(128 * 1024) + "x",
        },
    ] {
        assert_eq!(
            fixture
                .client
                .open(route, Channel::new(|_| panic!("no IO"))),
            Err(Code::TooLarge)
        );
    }
    assert!(matches!(listener.accept(), Err(e) if e.kind() == std::io::ErrorKind::WouldBlock));

    // Preview responses stay at 64 KiB; a full history detail may carry the
    // 32 MiB durable-attempt budget; the complete snapshot and config GET stay
    // at 512 KiB. Exact bodies survive unchanged.
    type BoundedRoute = (&'static str, usize, fn() -> Route);
    let cases: [BoundedRoute; 5] = [
        ("preview", 64 * 1024, || Route::RoutingPreview {
            body: "{}".into(),
        }),
        ("history_detail", 32 * 1024 * 1024, || {
            Route::HistoryDetail {
                request_id: "c".repeat(32),
            }
        }),
        ("snapshot", 512 * 1024, || Route::Snapshot {}),
        ("config_get", 512 * 1024, || Route::ConfigGet {}),
        ("routing_extensions", 4 * 1024, || {
            Route::RoutingExtensions {}
        }),
    ];
    for (name, limit, make) in cases {
        let exact = if name == "preview" {
            pad_to(allocation_preview_response(), limit)
        } else if name == "history_detail" {
            pad_to(allocation_observation_response(), limit)
        } else if name == "snapshot" {
            pad_to(allocation_snapshot_response(), limit)
        } else {
            pad_to(allocation_config_body(), limit)
        };
        let expected = exact.clone().into_bytes();
        let served = exact;
        let (addr, server) = fake(move |mut stream, _| {
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                expected.len()
            )
            .unwrap();
            stream.write_all(&expected).unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_, mut rx) = fixture.open(make());
        let events = collect(&mut rx).await;
        assert_eq!(events.last(), Some(&ControlEvent::End), "{name} exact");
        assert_eq!(bytes(&events), served.as_bytes(), "{name} bytes");
        server.join().unwrap();

        for declared in [false, true] {
            let over = pad_to(
                if name == "preview" {
                    allocation_preview_response()
                } else if name == "history_detail" {
                    allocation_observation_response()
                } else if name == "snapshot" {
                    allocation_snapshot_response()
                } else {
                    allocation_config_body()
                },
                limit + 1,
            );
            let (addr, server) = fake(move |mut stream, _| {
                if declared {
                    let _ = write!(
                        stream,
                        "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                        over.len()
                    );
                    let _ = stream.write_all(over.as_bytes());
                } else {
                    let _=stream.write_all(b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n");
                    let _ = write!(stream, "{:x}\r\n", over.len());
                    let _ = stream.write_all(over.as_bytes());
                    let _ = stream.write_all(b"\r\n0\r\n\r\n");
                }
            });
            let fixture = Fixture::new(&addr);
            let (_, mut rx) = fixture.open(make());
            let events = collect(&mut rx).await;
            assert_eq!(
                events.last(),
                Some(&ControlEvent::Error {
                    code: Code::TooLarge
                }),
                "{name} +1 declared={declared}"
            );
            assert!(bytes(&events).len() <= limit);
            assert!(!events.contains(&ControlEvent::End));
            server.join().unwrap();
        }
    }
}

#[tokio::test]
async fn allocation_native_secrets_stay_private() {
    const SAVED_PROVIDER_KEY: &str = "PRIVATE_PROVIDER_KEY_SENTINEL";
    const RAW_SESSION: &str = "RAW_SESSION_SENTINEL";
    const NEW_KEY: &str = "TRANSIENT_NEW_KEY_SENTINEL";
    let token = URL_SAFE_NO_PAD.encode([7; 32]);
    let mut config: serde_json::Value = serde_json::from_str(&allocation_config_body()).unwrap();
    config["providers"][0]["auth"] = serde_json::json!({"type": "api", "key": NEW_KEY});
    let body = config.to_string();
    let forwarded = body.clone();
    let expected_token = token.clone();
    let response = r#"{"error":{"code":"configuration_revision_conflict","message":"configuration revision conflict"}}"#;
    let (addr, server) = fake(move |mut stream, request| {
        let header = request.to_ascii_lowercase();
        assert!(request.starts_with("PUT /api/v3/config HTTP/1.1\r\n"));
        assert_eq!(header.matches("\r\nauthorization:").count(), 1);
        assert!(header.contains(&format!(
            "\r\nauthorization: bearer {}",
            expected_token.to_ascii_lowercase()
        )));
        assert!(!header.contains("x-provider-key"));
        assert!(!header.contains("x-session-id"));
        assert!(!request.contains(SAVED_PROVIDER_KEY));
        assert!(!request.contains(RAW_SESSION));
        assert_eq!(request.split_once("\r\n\r\n").unwrap().1, forwarded);
        write!(
            stream,
            "HTTP/1.1 409 Conflict\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{response}",
            response.len()
        )
        .unwrap();
    });
    let fixture = Fixture::new(&addr);
    // Sentinels are present in private state/config text. The native transport
    // still reads only the control address and control-token for this route.
    fs::write(
        fixture.home.path().join("config"),
        format!("schema_version=4\n[server]\ncontrol_addr='{addr}'\n# {SAVED_PROVIDER_KEY}\n"),
    )
    .unwrap();
    fs::write(
        fixture.home.path().join("state/private-session"),
        RAW_SESSION,
    )
    .unwrap();
    let (_, mut rx) = fixture.open(Route::ConfigPut { body });
    let events = collect(&mut rx).await;
    assert_eq!(events.first(), Some(&ControlEvent::Head { status: 409 }));
    assert_eq!(events.last(), Some(&ControlEvent::End));
    let delivered = bytes(&events);
    assert_eq!(delivered, response.as_bytes());
    let visible = format!("{:?}{}", events, String::from_utf8_lossy(&delivered));
    for forbidden in [token.as_str(), SAVED_PROVIDER_KEY, RAW_SESSION, NEW_KEY] {
        assert!(!visible.contains(forbidden), "leaked {forbidden}");
    }
    server.join().unwrap();

    // Native validation errors are closed codes, never a token or body echo.
    for (route, code) in [
        (
            Route::ConfigPut {
                body: format!("{NEW_KEY}{}", "x".repeat(256 * 1024)),
            },
            Code::TooLarge,
        ),
        (
            Route::HistoryDetail {
                request_id: NEW_KEY.into(),
            },
            Code::SettingsInvalid,
        ),
    ] {
        let error = fixture
            .client
            .open(route, Channel::new(|_| panic!("no IO")))
            .unwrap_err();
        assert_eq!(error, code);
        let text = format!("{error:?}");
        assert!(!text.contains(NEW_KEY));
        assert!(!text.contains(&token));
    }
    fs::remove_file(fixture.home.path().join("state/control-token")).unwrap();
    let (_, mut rx) = fixture.open(Route::ConfigGet {});
    let events = collect(&mut rx).await;
    assert_eq!(
        events.last(),
        Some(&ControlEvent::Error {
            code: Code::TokenMissing
        })
    );
    assert!(!format!("{events:?}").contains(&token));
}

fn allocation_waiting_item(index: usize) -> serde_json::Value {
    serde_json::json!({
        "request_id": format!("{:032x}", index + 1),
        "session_hash": format!("{:064x}", index + 1),
        "endpoint": "build",
        "model": "m",
        "received_at": "2026-11-12T10:00:00.000000001Z",
        "allocation": {
            "state": "waiting_capacity",
            "scope": "allocation",
            "reason": "initial",
            "path": null,
            "attempts": [],
            "waits": [{"attempt": 1, "kind": "capacity", "elapsed_ms": "12"}],
            "revision": (index + 1).to_string(),
            "generation": "1",
        },
    })
}

fn allocation_waiting_snapshot(waiting: serde_json::Value) -> String {
    serde_json::json!({
        "server_epoch": "allocation-waiting-epoch",
        "selections": [],
        "sessions": [],
        "recent_requests": [],
        "allocation_waiting": waiting,
    })
    .to_string()
}

fn allocation_waiting_truncated_snapshot() -> String {
    allocation_waiting_snapshot(serde_json::json!({
        "items": (0..50).map(allocation_waiting_item).collect::<Vec<_>>(),
        "truncated": true,
    }))
}

#[tokio::test]
async fn allocation_waiting_raw_transport_bounds() {
    // Core owns the closed collection shape. Rust must forward the original
    // snapshot bytes, including the optional collection, without decoding,
    // filtering, reordering or synthesizing an empty list.
    let empty = allocation_waiting_snapshot(serde_json::json!({
        "items": [],
        "truncated": false,
    }));
    let one = allocation_waiting_snapshot(serde_json::json!({
        "items": [allocation_waiting_item(0)],
        "truncated": false,
    }));
    let truncated = allocation_waiting_truncated_snapshot();
    let absent = allocation_snapshot_response();
    assert!(empty.contains(r#""allocation_waiting":{"items":[],"truncated":false}"#));
    assert!(!absent.contains("allocation_waiting"));
    for contract in [
        r#""state":"waiting_capacity""#,
        r#""path":null"#,
        r#""attempts":[]"#,
        r#""elapsed_ms":"12""#,
        r#""revision":"1""#,
        r#""generation":"1""#,
        r#""received_at":"2026-11-12T10:00:00.000000001Z""#,
        r#""session_hash":"0000000000000000000000000000000000000000000000000000000000000001""#,
    ] {
        assert!(one.contains(contract), "missing {contract}");
    }
    // The waiting projection carries no provider, activity, TTL or usage
    // fabrication; Rust must not invent those from the real session records.
    for absent_field in ["provider", "upstream_model", "ttl", "activity", "usage"] {
        assert!(
            !one.contains(&format!("\"{absent_field}\"")),
            "fabricated {absent_field}"
        );
    }
    assert_eq!(truncated.matches("\"request_id\":").count(), 50);
    assert!(truncated.contains(r#""truncated":true"#));
    for (name, body) in [
        ("empty", empty),
        ("one", one),
        ("truncated", truncated),
        ("absent", absent),
    ] {
        let served = body.clone();
        let expected = body.into_bytes();
        let (addr, server) = fake(move |mut stream, request| {
            assert!(request.starts_with("GET /api/v3/snapshot HTTP/1.1\r\n"));
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{served}",
                served.len()
            )
            .unwrap();
        });
        let fixture = Fixture::new(&addr);
        let (_, mut rx) = fixture.open(Route::Snapshot {});
        let events = collect(&mut rx).await;
        assert_eq!(events.first(), Some(&ControlEvent::Head { status: 200 }));
        assert_eq!(events.last(), Some(&ControlEvent::End));
        assert_eq!(bytes(&events), expected, "{name}");
        server.join().unwrap();
    }

    // New metadata stays inside the unchanged 512 KiB snapshot budget. An
    // exact-size snapshot passes byte-for-byte; one byte over fails both a
    // declared length and a chunked body without reaching the WebView whole.
    let collection = allocation_waiting_truncated_snapshot();
    let exact = pad_to(collection.clone(), 512 * 1024);
    let expected = exact.clone().into_bytes();
    let served = exact;
    let (addr, server) = fake(move |mut stream, _| {
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
            expected.len()
        )
        .unwrap();
        stream.write_all(&expected).unwrap();
    });
    let fixture = Fixture::new(&addr);
    let (_, mut rx) = fixture.open(Route::Snapshot {});
    let events = collect(&mut rx).await;
    assert_eq!(events.last(), Some(&ControlEvent::End));
    assert_eq!(bytes(&events), served.as_bytes());
    server.join().unwrap();

    for declared in [false, true] {
        let over = pad_to(collection.clone(), 512 * 1024 + 1);
        let (addr, server) = fake(move |mut stream, _| {
            if declared {
                let _ = write!(
                    stream,
                    "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                    over.len()
                );
                let _ = stream.write_all(over.as_bytes());
            } else {
                let _ = stream.write_all(
                    b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n",
                );
                let _ = write!(stream, "{:x}\r\n", over.len());
                let _ = stream.write_all(over.as_bytes());
                let _ = stream.write_all(b"\r\n0\r\n\r\n");
            }
        });
        let fixture = Fixture::new(&addr);
        let (_, mut rx) = fixture.open(Route::Snapshot {});
        let events = collect(&mut rx).await;
        assert_eq!(
            events.last(),
            Some(&ControlEvent::Error {
                code: Code::TooLarge
            }),
            "declared={declared}"
        );
        assert!(bytes(&events).len() <= 512 * 1024);
        assert!(!events.contains(&ControlEvent::End));
        server.join().unwrap();
    }
}

#[tokio::test]
async fn allocation_waiting_metadata_stays_private() {
    const SAVED_PROVIDER_KEY: &str = "PRIVATE_PROVIDER_KEY_SENTINEL";
    const RAW_SESSION: &str = "RAW_SESSION_SENTINEL";
    const NEW_KEY: &str = "TRANSIENT_NEW_KEY_SENTINEL";
    let token = URL_SAFE_NO_PAD.encode([7; 32]);
    let body = allocation_waiting_snapshot(serde_json::json!({
        "items": [allocation_waiting_item(0)],
        "truncated": false,
    }));
    let expected = body.clone().into_bytes();
    let expected_token = token.clone();
    let (addr, server) = fake(move |mut stream, request| {
        let header = request.to_ascii_lowercase();
        assert!(request.starts_with("GET /api/v3/snapshot HTTP/1.1\r\n"));
        assert_eq!(header.matches("\r\nauthorization:").count(), 1);
        assert!(header.contains(&format!(
            "\r\nauthorization: bearer {}",
            expected_token.to_ascii_lowercase()
        )));
        assert!(!header.contains("x-provider-key"));
        assert!(!header.contains("x-session-id"));
        for forbidden in [SAVED_PROVIDER_KEY, RAW_SESSION, NEW_KEY] {
            assert!(!request.contains(forbidden), "leaked {forbidden}");
        }
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
            body.len()
        )
        .unwrap();
    });
    let fixture = Fixture::new(&addr);
    fs::write(
        fixture.home.path().join("config"),
        format!(
            "schema_version=4\n[server]\ncontrol_addr='{addr}'\n# {SAVED_PROVIDER_KEY}\n# {NEW_KEY}\n"
        ),
    )
    .unwrap();
    fs::write(
        fixture.home.path().join("state/private-session"),
        RAW_SESSION,
    )
    .unwrap();
    let (_, mut rx) = fixture.open(Route::Snapshot {});
    let events = collect(&mut rx).await;
    assert_eq!(events.first(), Some(&ControlEvent::Head { status: 200 }));
    assert_eq!(events.last(), Some(&ControlEvent::End));
    let delivered = bytes(&events);
    assert_eq!(delivered, expected);
    assert!(
        String::from_utf8_lossy(&delivered).contains(
            r#""session_hash":"0000000000000000000000000000000000000000000000000000000000000001""#
        ),
        "synthetic session hash was filtered"
    );
    let visible = format!("{:?}{}", events, String::from_utf8_lossy(&delivered));
    for forbidden in [token.as_str(), SAVED_PROVIDER_KEY, RAW_SESSION, NEW_KEY] {
        assert!(!visible.contains(forbidden), "leaked {forbidden}");
    }
    server.join().unwrap();

    // Native failures stay closed codes and carry no token or private-value
    // sentinel, including a metadata response over the unchanged limit.
    let (addr, server) = fake(move |mut stream, _| {
        let _ = write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
            512 * 1024 + 1
        );
    });
    let fixture = Fixture::new(&addr);
    fs::write(
        fixture.home.path().join("config"),
        format!(
            "schema_version=4\n[server]\ncontrol_addr='{addr}'\n# {SAVED_PROVIDER_KEY}\n# {NEW_KEY}\n"
        ),
    )
    .unwrap();
    fs::write(
        fixture.home.path().join("state/private-session"),
        RAW_SESSION,
    )
    .unwrap();
    let (_, mut rx) = fixture.open(Route::Snapshot {});
    let events = collect(&mut rx).await;
    assert_eq!(
        events.last(),
        Some(&ControlEvent::Error {
            code: Code::TooLarge
        })
    );
    let visible = format!("{events:?}");
    for forbidden in [token.as_str(), SAVED_PROVIDER_KEY, RAW_SESSION, NEW_KEY] {
        assert!(!visible.contains(forbidden), "leaked {forbidden}");
    }
    server.join().unwrap();

    fs::remove_file(fixture.home.path().join("state/control-token")).unwrap();
    let (_, mut rx) = fixture.open(Route::Snapshot {});
    let events = collect(&mut rx).await;
    assert_eq!(
        events.last(),
        Some(&ControlEvent::Error {
            code: Code::TokenMissing
        })
    );
    assert!(!format!("{events:?}").contains(&token));
}

#[tokio::test]
async fn quota_expiring_route_reads_exact_get_within_hours() {
    let route = Route::QuotaExpiring { within_hours: 168 };
    let (addr, server) = fake(move |mut stream, request| {
        assert!(request.starts_with("GET /api/v3/quota/expiring?within_hours=168 HTTP/1.1"));
        let header = request.to_ascii_lowercase();
        assert!(header.contains("authorization: bearer "));
        assert!(header.contains("accept: application/json\r\n"));
        assert!(!header.contains("content-type:"));
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: 18\r\nConnection: close\r\n\r\n{{\"windows\":[]}}"
        )
        .unwrap();
    });
    let fixture = Fixture::new(&addr);
    let (_, mut rx) = fixture.open(route);
    assert_eq!(
        collect(&mut rx).await.first(),
        Some(&ControlEvent::Head { status: 200 })
    );
    server.join().unwrap();
}

#[tokio::test]
async fn quota_expiring_route_bounds_the_response() {
    let (addr, server) = fake(move |mut stream, _| {
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: 65537\r\nConnection: close\r\n\r\n"
        )
        .unwrap();
    });
    let fixture = Fixture::new(&addr);
    let (_, mut rx) = fixture.open(Route::QuotaExpiring { within_hours: 1 });
    assert_eq!(
        collect(&mut rx).await.last(),
        Some(&ControlEvent::Error {
            code: Code::TooLarge
        })
    );
    server.join().unwrap();
}

#[test]
fn quota_expiring_route_rejects_invalid_hours_before_io() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    listener.set_nonblocking(true).unwrap();
    let fixture = Fixture::new(&listener.local_addr().unwrap().to_string());
    for hours in [0u16, 337] {
        assert_eq!(
            fixture.client.open(
                Route::QuotaExpiring {
                    within_hours: hours
                },
                Channel::new(|_| panic!("invalid hours emitted an event"))
            ),
            Err(Code::SettingsInvalid),
            "{hours}"
        );
    }
    for raw in [
        r#"{"kind":"quota_expiring"}"#,
        r#"{"kind":"quota_expiring","within_hours":null}"#,
        r#"{"kind":"quota_expiring","within_hours":"168"}"#,
        r#"{"kind":"quota_expiring","within_hours":-1}"#,
        r#"{"kind":"quota_expiring","within_hours":168,"other":true}"#,
    ] {
        assert!(
            serde_json::from_str::<Route>(raw).is_err(),
            "accepted {raw}"
        );
    }
    assert!(matches!(listener.accept(), Err(e) if e.kind() == std::io::ErrorKind::WouldBlock));
}

#[test]
fn models_describe_native_allowlist_and_body_bound() {
    let body = r#"{"base_url":"https://proxy.invalid/v1","ids":["openai/gpt-5"]}"#;
    let route: Route =
        serde_json::from_value(serde_json::json!({"kind":"models_describe","body":body})).unwrap();
    assert!(route.validate().is_ok());
    for raw in [
        r#"{"kind":"models_describe","body":{},"url":"https://evil.invalid"}"#,
        r#"{"kind":"models_describe","body":{},"path":"/api/v3/models/preview"}"#,
        r#"{"kind":"models_describe","body":{},"method":"GET"}"#,
        r#"{"kind":"models_describe"}"#,
        r#"{"kind":"models_describe","body":"{}","token":"SECRET"}"#,
    ] {
        assert!(serde_json::from_str::<Route>(raw).is_err(), "{raw}");
    }
    // 200 x 4096 ids under maximal legal JSON escaping fit this ceiling.
    let exact = "x".repeat(8 * 1024 * 1024);
    let route: Route =
        serde_json::from_value(serde_json::json!({"kind":"models_describe","body":exact})).unwrap();
    assert!(route.validate().is_ok());
    let over = "x".repeat(8 * 1024 * 1024 + 1);
    let route: Route =
        serde_json::from_value(serde_json::json!({"kind":"models_describe","body":over})).unwrap();
    assert_eq!(route.validate(), Err(Code::TooLarge));
}

#[tokio::test]
async fn models_describe_transport_path_method_body_and_response_bound() {
    let body = r#"{"base_url":"https://proxy.invalid/v1","ids":["openai/gpt-5"]}"#;
    let expected = body.to_string();
    let (addr, server) = fake(move |mut stream, request| {
        assert!(
            request.starts_with("POST /api/v3/models/describe HTTP/1.1\r\n"),
            "request was {request}"
        );
        let header = request.to_ascii_lowercase();
        assert!(header.contains("\r\nauthorization: bearer "));
        assert!(header.contains("\r\ncontent-type: application/json"));
        assert_eq!(request.split_once("\r\n\r\n").unwrap().1, expected);
        let served = r#"{"items":[{"id":"openai/gpt-5","context_limit":128000,"output_limit":32000,"match":"same_model"}]}"#;
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{served}",
            served.len()
        )
        .unwrap();
    });
    let fixture = Fixture::new(&addr);
    let route: Route =
        serde_json::from_value(serde_json::json!({"kind":"models_describe","body":body})).unwrap();
    let (_, mut rx) = fixture.open(route);
    let events = collect(&mut rx).await;
    assert_eq!(events.first(), Some(&ControlEvent::Head { status: 200 }));
    assert_eq!(events.last(), Some(&ControlEvent::End));
    assert!(String::from_utf8(bytes(&events))
        .unwrap()
        .contains(r#""match":"same_model""#));
    server.join().unwrap();

    let (addr, server) = fake(move |mut stream, _| {
        stream
            .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 4194305\r\nConnection: close\r\n\r\n")
            .unwrap();
    });
    let fixture = Fixture::new(&addr);
    let route: Route =
        serde_json::from_value(serde_json::json!({"kind":"models_describe","body":body})).unwrap();
    let (_, mut rx) = fixture.open(route);
    let events = collect(&mut rx).await;
    assert_eq!(events.first(), Some(&ControlEvent::Head { status: 200 }));
    assert_eq!(
        events.last(),
        Some(&ControlEvent::Error {
            code: Code::TooLarge
        })
    );
    server.join().unwrap();
}
