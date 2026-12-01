use super::*;
use std::sync::Mutex;

#[derive(Default)]
struct Recorder(Mutex<Vec<String>>);

impl SystemOpen for Recorder {
    fn open(&self, url: &str) -> Result<(), Code> {
        self.0.lock().unwrap().push(url.to_owned());
        Ok(())
    }
}

impl Recorder {
    fn opened(&self) -> Vec<String> {
        self.0.lock().unwrap().clone()
    }
}

const OFFICIAL: &str =
    "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234";

#[test]
fn quota_auth_open_allowlist_accepts_only_the_official_device_link() {
    for raw in [
        OFFICIAL,
        "https://open-design.ai/cloud/cli/activate?userCode=ABCD-1234&deviceId=dev-1",
        "https://OPEN-DESIGN.ai:443/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
        // Empty pairs are ignored by Go's url.ParseQuery; the canonical link
        // therefore drops them instead of rejecting the whole URL.
        "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234&",
        "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&&userCode=ABCD-1234",
    ] {
        let recorder = Recorder::default();
        assert_eq!(open_validated(&recorder, raw), Ok(()), "{raw}");
        assert_eq!(
            recorder.opened(),
            vec![OFFICIAL.to_owned()],
            "opener must receive the canonical URL, not the untrusted input"
        );
    }
}

#[test]
fn quota_auth_open_allowlist_rejects_foreign_or_ambiguous_links_without_opening() {
    for raw in [
        "http://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
        "https://open-design.ai.evil/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
        "https://evil.open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
        "https://open-design.ai@evil.invalid/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
        "https://user@open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
        "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234&extra=1",
        "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&deviceId=dev-1&userCode=ABCD-1234",
        "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234#fragment",
        "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234#",
        "https://open-design.ai:444/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
        "https://open-design.ai/cloud/cli/%61ctivate?deviceId=dev-1&userCode=ABCD-1234",
        "https://open-design.ai/cloud/cli/activate/?deviceId=dev-1&userCode=ABCD-1234",
        "https://open-design.ai/cloud/cli/activate?deviceId=dev-1",
        "https://open-design.ai/cloud/cli/activate",
        "https://open-design.ai/cloud/cli/activate?deviceId=&userCode=ABCD-1234",
        "https://open-design.ai/cloud/cli/activate?userId=dev-1&userCode=ABCD-1234",
        "https://open-design.ai/cloud/cli/activate?deviceId=dev%0A1&userCode=ABCD-1234",
        "https://open-design.ai:8443/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
        "ftp://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
        "//open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
        "https:open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
        "https:///open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
        "https://open-design.ai./cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
        " https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
        "https://open-design.ai/cloud/cli/activate?DeviceId=dev-1&userCode=ABCD-1234",
        "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234&userCode=ABCD-1234",
        "",
    ] {
        let recorder = Recorder::default();
        assert_eq!(
            open_validated(&recorder, raw),
            Err(Code::OpenRejected),
            "{raw}"
        );
        assert!(
            recorder.opened().is_empty(),
            "rejected URL reached the OS opener: {raw}"
        );
    }
}

#[test]
fn quota_auth_open_allowlist_bounds_the_fields_before_opening() {
    let recorder = Recorder::default();
    let long_device = "d".repeat(513);
    let raw = format!(
        "https://open-design.ai/cloud/cli/activate?deviceId={long_device}&userCode=ABCD-1234"
    );
    assert_eq!(open_validated(&recorder, &raw), Err(Code::OpenRejected));
    let long_code = format!(
        "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode={}",
        "u".repeat(257)
    );
    assert_eq!(
        open_validated(&recorder, &long_code),
        Err(Code::OpenRejected)
    );
    // The bound applies to the DECODED value, so an escaped spelling that stays
    // under 512 bytes of input can still be over the limit after decoding.
    let escaped = format!(
        "https://open-design.ai/cloud/cli/activate?deviceId={}&userCode=ABCD-1234",
        "%41".repeat(513)
    );
    assert_eq!(open_validated(&recorder, &escaped), Err(Code::OpenRejected));
    let at_limit = format!(
        "https://open-design.ai/cloud/cli/activate?deviceId={}&userCode=ABCD-1234",
        "%41".repeat(512)
    );
    assert_eq!(open_validated(&recorder, &at_limit), Ok(()));
    let oversized = format!("{OFFICIAL}{}", "x".repeat(2048));
    assert_eq!(
        open_validated(&recorder, &oversized),
        Err(Code::OpenRejected)
    );
    // Exactly one acceptance: the 512-byte decoded field.
    assert_eq!(recorder.opened().len(), 1);
}

#[test]
fn quota_auth_open_allowlist_rejects_original_spelling_before_parsing() {
    // Every case is accepted by a WHATWG parser after normalization/repair, and
    // every one must be rejected before parsing so no repaired authority, path,
    // percent escape or unbounded field reaches the canonical builder.
    let mut rejected = vec![
        "https:open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234".to_owned(),
        "https:///open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234".to_owned(),
        "https://open-design.ai/cloud/cli/x/../activate?deviceId=dev-1&userCode=ABCD-1234"
            .to_owned(),
        "https://open-design.ai/cloud/cli/./activate?deviceId=dev-1&userCode=ABCD-1234".to_owned(),
        "https://open-design.ai/cloud/cli//activate?deviceId=dev-1&userCode=ABCD-1234".to_owned(),
        "https://open-design.ai/cloud/cli/activate%2F?deviceId=dev-1&userCode=ABCD-1234".to_owned(),
        "https://open-design.ai/cloud/cli/%61ctivate?deviceId=dev-1&userCode=ABCD-1234".to_owned(),
        "https://open-design.ai/cloud/cli/activate?deviceId=dev%ZZ1&userCode=ABCD-1234".to_owned(),
        "https://open-design.ai/cloud/cli/activate?deviceId=dev%2&userCode=ABCD-1234".to_owned(),
        "https://open-design.ai/cloud/cli/activate?deviceId=dev%&userCode=ABCD-1234".to_owned(),
        "https://open-design.ai/cloud/cli/activate?deviceId=dev%0A1&userCode=ABCD-1234".to_owned(),
        "https://open-design.ai/cloud/cli/activate?deviceId=dev%7F1&userCode=ABCD-1234".to_owned(),
        "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=AB%0DCD".to_owned(),
        "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234;x=1"
            .to_owned(),
        "https://open-design.ai/cloud/cli/activate?deviceId=&userCode=&".to_owned(),
        // Decoded query bounds are checked after decoding, not on the escaped
        // spelling, so an escape expansion cannot slip under the limit.
        format!(
            "https://open-design.ai/cloud/cli/activate?deviceId={}&userCode=ABCD-1234",
            "d".repeat(513)
        ),
        format!(
            "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode={}",
            "u".repeat(257)
        ),
        // A repaired authority: userinfo, a foreign suffix, a trailing dot and a
        // non-443 port are all rejected on the original text.
        "https://user:pass@open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234"
            .to_owned(),
        "https://open-design.ai:8443/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234"
            .to_owned(),
        "https://open-design.ai./cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234".to_owned(),
    ];
    rejected.push(format!(
        "https://open-design.ai/cloud/cli/activate?deviceId={}&userCode=ABCD-1234",
        "d".repeat(1200)
    ));
    for raw in rejected {
        let recorder = Recorder::default();
        assert_eq!(
            open_validated(&recorder, &raw),
            Err(Code::OpenRejected),
            "{raw}"
        );
        assert!(
            recorder.opened().is_empty(),
            "rejected URL reached the OS opener: {raw}"
        );
    }
}

#[test]
fn quota_auth_open_allowlist_encodes_values_in_the_canonical_link() {
    let recorder = Recorder::default();
    let raw = "https://open-design.ai/cloud/cli/activate?deviceId=dev%201%2F%2B&userCode=AB+CD";
    assert_eq!(open_validated(&recorder, raw), Ok(()));
    let opened = recorder.opened();
    assert_eq!(opened.len(), 1);
    assert_eq!(
        opened[0],
        "https://open-design.ai/cloud/cli/activate?deviceId=dev+1%2F%2B&userCode=AB+CD"
    );
    assert!(!opened[0].contains('#') && !opened[0].contains('@'));
}

#[test]
fn quota_auth_open_allowlist_accepts_the_exact_reviewed_fields_only() {
    // The explicit :443 spelling stays valid and is canonicalized away.
    for (raw, want) in [
        (
            "https://open-design.ai:443/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
            "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
        ),
        (
            "https://open-design.ai/cloud/cli/activate?userCode=ABCD-1234&deviceId=dev-1",
            "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
        ),
        (
            // Empty pairs are ignored by Go's url.ParseQuery.
            "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&&userCode=ABCD-1234",
            "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
        ),
    ] {
        let recorder = Recorder::default();
        assert_eq!(open_validated(&recorder, raw), Ok(()), "{raw}");
        assert_eq!(recorder.opened(), vec![want.to_owned()], "{raw}");
    }
}

#[test]
fn quota_auth_open_reports_a_safe_unavailable_status_off_macos() {
    #[cfg(not(target_os = "macos"))]
    assert_eq!(
        open_validated(&NativeOpen, OFFICIAL),
        Err(Code::OpenUnavailable)
    );
    #[cfg(target_os = "macos")]
    {
        // The real opener is never launched here; only its argv shape is checked.
        let command = open_command(OFFICIAL);
        assert_eq!(command.get_program(), "/usr/bin/open");
        assert_eq!(
            command.get_args().collect::<Vec<_>>(),
            vec![std::ffi::OsStr::new(OFFICIAL)],
            "the URL must be one argument and no shell may be involved"
        );
    }
}
