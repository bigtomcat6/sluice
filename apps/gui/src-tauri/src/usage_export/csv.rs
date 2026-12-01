use crate::{
    control::usage::{Nullable, UsageMeta, UsageMetric, UsageRequestRow, Weighted},
    error::Code,
};
use std::io::Write;

pub(crate) const HEADER: [&str; 28] = [
    "record_type",
    "schema_version",
    "query_json",
    "server_epoch",
    "read_started",
    "read_finished",
    "live",
    "request_id",
    "started_at",
    "status",
    "endpoint",
    "matching_units_json",
    "dispatch_confirmed",
    "dispatch_false",
    "dispatch_unknown",
    "matching_input",
    "matching_output",
    "matching_cached",
    "input_known",
    "output_known",
    "cache_known",
    "token_candidates",
    "logical_elapsed_ms",
    "availability_json",
    "row_count",
    "complete_export",
    "detail_from_ms",
    "detail_to_ms",
];
pub(crate) const CSV_SCHEMA_VERSION: &str = "2";
pub(crate) const MAX_BYTES: u64 = 64 * 1024 * 1024;
pub(crate) const MAX_ROWS: u64 = 100_000;

/// A row-oriented CSV writer whose byte count is the exact UTF-8 output,
/// including the BOM, header, metadata and summary rows. The limit is checked
/// before each write so a failed export never looks partially complete.
pub(crate) struct CsvWriter<W: Write> {
    writer: W,
    bytes: u64,
    rows: u64,
    header_written: bool,
    meta: Option<UsageMeta>,
    limit_bytes: u64,
}

impl<W: Write> CsvWriter<W> {
    pub(crate) fn new(writer: W) -> Self {
        Self {
            writer,
            bytes: 0,
            rows: 0,
            header_written: false,
            meta: None,
            limit_bytes: MAX_BYTES,
        }
    }

    pub(crate) fn metadata(&mut self, meta: &UsageMeta) -> Result<(), Code> {
        self.ensure_header()?;
        let query = serde_json::to_string(&meta.resolved_query).map_err(|_| Code::ConfigInvalid)?;
        let detail_from = meta.coverage.detail_from_ms.0.to_string();
        let detail_to = meta.coverage.detail_to_ms.0.to_string();
        let fields = self.fields([
            "metadata",
            CSV_SCHEMA_VERSION,
            &query,
            &meta.server_epoch,
            &meta.read_started,
            &meta.read_finished,
            if meta.coverage.live { "true" } else { "false" },
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            "false",
            &detail_from,
            &detail_to,
        ])?;
        self.write_record(&fields)?;
        self.meta = Some(meta.clone());
        Ok(())
    }

    pub(crate) fn request(&mut self, row: &UsageRequestRow) -> Result<(), Code> {
        self.ensure_header()?;
        if self.meta.is_none() {
            return Err(Code::ConfigInvalid);
        }
        if self.rows >= MAX_ROWS {
            return Err(Code::ExportLimit);
        }
        let units = serde_json::to_string(&row.matching_units).map_err(|_| Code::ConfigInvalid)?;
        let availability = availability_json(row);
        let status = enum_text(&row.request.status)?;
        let dispatch_confirmed = number(&row.metrics.dispatch_confirmed)?;
        let dispatch_false = number(&row.metrics.dispatch_false)?;
        let dispatch_unknown = number(&row.metrics.dispatch_unknown)?;
        let matching_input = number(&row.metrics.input)?;
        let matching_output = number(&row.metrics.output)?;
        let matching_cached = number(&row.metrics.cached)?;
        let input_known = samples(&row.metrics.input.known_samples)?;
        let output_known = samples(&row.metrics.output.known_samples)?;
        let cache_known = samples(&row.metrics.cached.known_samples)?;
        let token_candidates = samples(&row.metrics.known_tokens.candidate_samples)?;
        let elapsed = row
            .logical_elapsed_ms
            .0
            .map(|value| value.0.to_string())
            .unwrap_or_default();
        let fields = self.fields([
            "request",
            CSV_SCHEMA_VERSION,
            "",
            "",
            "",
            "",
            "",
            &row.request.request_id,
            &row.request.started_at,
            &status,
            &row.request.endpoint,
            &units,
            &dispatch_confirmed,
            &dispatch_false,
            &dispatch_unknown,
            &matching_input,
            &matching_output,
            &matching_cached,
            &input_known,
            &output_known,
            &cache_known,
            &token_candidates,
            &elapsed,
            &availability,
            "",
            "false",
            "",
            "",
        ])?;
        self.write_record(&fields)?;
        self.rows = self.rows.checked_add(1).ok_or(Code::ExportLimit)?;
        Ok(())
    }

    pub(crate) fn finish(&mut self, ended: &str, rows: u64) -> Result<(), Code> {
        self.ensure_header()?;
        if rows != self.rows {
            return Err(Code::ConfigInvalid);
        }
        let meta = self.meta.clone().ok_or(Code::ConfigInvalid)?;
        let query = serde_json::to_string(&meta.resolved_query).map_err(|_| Code::ConfigInvalid)?;
        let count = rows.to_string();
        let detail_from = meta.coverage.detail_from_ms.0.to_string();
        let detail_to = meta.coverage.detail_to_ms.0.to_string();
        let fields = self.fields([
            "summary",
            CSV_SCHEMA_VERSION,
            &query,
            &meta.server_epoch,
            &meta.read_started,
            ended,
            if meta.coverage.live { "true" } else { "false" },
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            "",
            &count,
            "true",
            &detail_from,
            &detail_to,
        ])?;
        self.write_record(&fields)
    }

    pub(crate) fn bytes(&self) -> u64 {
        self.bytes
    }

    pub(crate) fn into_inner(self) -> W {
        self.writer
    }

    #[cfg(test)]
    pub(crate) fn set_limit_for_test(&mut self, limit: u64) {
        self.limit_bytes = limit;
    }

    fn ensure_header(&mut self) -> Result<(), Code> {
        if self.header_written {
            return Ok(());
        }
        let mut raw = Vec::with_capacity(512);
        raw.extend_from_slice(&[0xef, 0xbb, 0xbf]);
        raw.extend_from_slice(HEADER.join(",").as_bytes());
        raw.extend_from_slice(b"\r\n");
        self.write_raw(&raw)?;
        self.header_written = true;
        Ok(())
    }

    fn write_record(&mut self, fields: &[String]) -> Result<(), Code> {
        if fields.len() != HEADER.len() {
            return Err(Code::ConfigInvalid);
        }
        let mut line = fields.join(",");
        line.push_str("\r\n");
        self.write_raw(line.as_bytes())
    }

    fn write_raw(&mut self, raw: &[u8]) -> Result<(), Code> {
        let total = self
            .bytes
            .checked_add(raw.len() as u64)
            .ok_or(Code::ExportLimit)?;
        if total > self.limit_bytes {
            return Err(Code::ExportLimit);
        }
        self.writer.write_all(raw).map_err(|_| Code::Io)?;
        self.bytes = total;
        Ok(())
    }

    fn fields(&self, values: [&str; 28]) -> Result<Vec<String>, Code> {
        values
            .into_iter()
            .map(encode_field)
            .collect::<Result<Vec<_>, _>>()
    }
}

fn encode_field(value: &str) -> Result<String, Code> {
    if value.chars().any(|ch| {
        ch == '\0' || (ch < '\u{20}' && !matches!(ch, '\t' | '\r' | '\n')) || ch == '\u{7f}'
    }) {
        return Err(Code::ConfigInvalid);
    }
    let first = value.chars().next();
    let formula = matches!(first, Some('\t' | '\r' | '\n'))
        || value
            .chars()
            .find(|ch| !ch.is_whitespace())
            .is_some_and(|ch| matches!(ch, '=' | '+' | '-' | '@'));
    let mut text = if formula {
        format!("'{value}")
    } else {
        value.to_owned()
    };
    if text
        .chars()
        .any(|ch| matches!(ch, ',' | '"' | '\t' | '\r' | '\n'))
    {
        text = format!("\"{}\"", text.replace('"', "\"\""));
    }
    Ok(text)
}

fn number(metric: &UsageMetric) -> Result<String, Code> {
    match metric.value.0 {
        Some(Weighted(value)) if value.is_finite() && value >= 0.0 && value.fract() == 0.0 => {
            Ok(value.to_string())
        }
        Some(_) => Err(Code::ConfigInvalid),
        None => Ok(String::new()),
    }
}

fn samples(value: &Nullable<Weighted>) -> Result<String, Code> {
    match value.0 {
        Some(Weighted(value)) if value.is_finite() && value >= 0.0 && value.fract() == 0.0 => {
            Ok(value.to_string())
        }
        Some(_) => Err(Code::ConfigInvalid),
        None => Ok(String::new()),
    }
}

fn enum_text<T: serde::Serialize>(value: &T) -> Result<String, Code> {
    let text = serde_json::to_string(value).map_err(|_| Code::ConfigInvalid)?;
    Ok(text.trim_matches('"').to_owned())
}

fn availability_json(row: &UsageRequestRow) -> String {
    serde_json::json!({
        "dispatch_confirmed": row.metrics.dispatch_confirmed.availability,
        "dispatch_false": row.metrics.dispatch_false.availability,
        "dispatch_unknown": row.metrics.dispatch_unknown.availability,
        "matching_input": row.metrics.input.availability,
        "matching_output": row.metrics.output.availability,
        "matching_cached": row.metrics.cached.availability,
        "logical_elapsed": row.logical_elapsed_availability,
    })
    .to_string()
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::control::usage::*;
    use crate::error::Code;

    fn coverage() -> UsageCoverage {
        UsageCoverage {
            detail_retention_hours: 72,
            terminal_cap: Nullable(None),
            history_retention_days: 400,
            live: true,
            completeness: CoverageCompleteness::Unknown,
            evidence: "no_coverage_ledger".into(),
            detail_from_ms: SafeInt(1_793_509_200_000),
            detail_to_ms: SafeInt(1_793_512_800_000),
        }
    }

    fn query() -> UsageQuery {
        serde_json::from_value(serde_json::json!({
            "time": {
                "kind": "custom",
                "timezone": "America/New_York",
                "from": "2026-11-01T01:00:00-04:00",
                "to": "2026-11-01T01:00:00-05:00"
            },
            "endpoint": {"mode": "all"},
            "provider": {"mode": "all"},
            "model": {"mode": "all"},
            "bucket": "hour",
            "sort": "tokens"
        }))
        .unwrap()
    }

    fn meta() -> UsageMeta {
        UsageMeta {
            server_epoch: "epoch-a".into(),
            query_identity: "a".repeat(64),
            resolved_from: "2026-11-01T05:00:00Z".into(),
            resolved_to: "2026-11-01T06:00:00Z".into(),
            timezone: "America/New_York".into(),
            read_started: "2026-11-01T06:00:00Z".into(),
            read_finished: "2026-11-01T06:00:00.001Z".into(),
            resolved_query: query(),
            coverage: coverage(),
        }
    }

    fn metric() -> UsageMetric {
        UsageMetric {
            value: Nullable(Some(Weighted(0.0))),
            known_samples: Nullable(Some(Weighted(0.0))),
            candidate_samples: Nullable(Some(Weighted(0.0))),
            unknown_samples: Nullable(Some(Weighted(0.0))),
            availability: UsageAvailability::Available,
        }
    }

    fn metrics() -> UsageMetrics {
        UsageMetrics {
            logical_requests: metric(),
            completed: metric(),
            failed: metric(),
            cancelled: metric(),
            interrupted: metric(),
            inflight: metric(),
            retry_succeeded: metric(),
            retry_unknown: metric(),
            dispatch_confirmed: metric(),
            dispatch_false: metric(),
            dispatch_unknown: metric(),
            dispatch_coverage: metric(),
            attempt_failed: metric(),
            attempt_cancelled: metric(),
            attempt_interrupted: metric(),
            input: metric(),
            output: metric(),
            cached: metric(),
            known_tokens: metric(),
            input_output_coverage: metric(),
            cache_rate: metric(),
            logical_elapsed: metric(),
            attempt_ttft: metric(),
            throughput: metric(),
            answer_throughput: Optional(None),
        }
    }

    fn request() -> RoutingRequest {
        RoutingRequest {
            first_text_at_ms: None,
            answer_generation_ms: None,
            client_session: Optional(None),
            active_provider: Optional(None),
            effective_provider: Optional(None),
            effective_upstream: Optional(None),
            attempt_count: Optional(Some(SafeInt(1))),
            failover_state: Optional(None),
            model: "m".into(),
            endpoint: "endpoint".into(),
            provider: "provider".into(),
            turn: TurnKind::NewTurn,
            decision: DecisionKind::NewSession,
            selection_generation: "1".into(),
            upstream_status: Nullable(Some(SafeInt(200))),
            request_id: "a".repeat(32),
            session_hash: "b".repeat(64),
            upstream_model: "upstream-model".into(),
            started_at: "2026-11-01T05:00:00Z".into(),
            dispatch_at: Nullable(Some("2026-11-01T05:00:00.001Z".into())),
            finished_at: Nullable(Some("2026-11-01T05:00:01Z".into())),
            first_byte_at: Nullable(Some("2026-11-01T05:00:00.100Z".into())),
            duration_ms: Nullable(Some(SafeInt(1_000))),
            ttft_ms: Nullable(Some(SafeInt(100))),
            status: RequestStatus::Completed,
            error_code: Nullable(None),
            commit_state: CommitState::No,
            usage: RequestUsage {
                reasoning_tokens: None,
                prompt_tokens: Nullable(Some(SafeInt(10))),
                cached_tokens: Nullable(None),
                output_tokens: Nullable(Some(SafeInt(2))),
                state: Nullable(Some("complete".into())),
            },
        }
    }

    fn row() -> UsageRequestRow {
        UsageRequestRow {
            request: request(),
            matching_units: vec![UsageUnitView {
                number: Nullable(Some(SafeInt(1))),
                provider: Nullable(Some("provider".into())),
                model: Nullable(Some("m".into())),
                upstream_model: Nullable(Some("upstream-model".into())),
                dispatch_started: Nullable(Some(true)),
                evidence_source: EvidenceSource::Observed,
            }],
            metrics: metrics(),
            logical_elapsed_ms: Nullable(Some(SafeInt(1_000))),
            logical_elapsed_availability: UsageAvailability::Available,
        }
    }

    fn parse(text: &str) -> Vec<Vec<String>> {
        let mut records = Vec::new();
        let mut fields = Vec::new();
        let mut field = String::new();
        let mut quoted = false;
        let mut chars = text.chars().peekable();
        while let Some(ch) = chars.next() {
            if quoted {
                if ch == '"' {
                    if chars.peek() == Some(&'"') {
                        chars.next();
                        field.push('"');
                    } else {
                        quoted = false;
                    }
                } else {
                    field.push(ch);
                }
                continue;
            }
            match ch {
                '"' => quoted = true,
                ',' => {
                    fields.push(std::mem::take(&mut field));
                }
                '\r' if chars.peek() == Some(&'\n') => {
                    chars.next();
                    fields.push(std::mem::take(&mut field));
                    records.push(std::mem::take(&mut fields));
                }
                _ => field.push(ch),
            }
        }
        if !field.is_empty() || !fields.is_empty() {
            fields.push(field);
            records.push(fields);
        }
        records
    }

    #[test]
    fn usage_csv_formula_and_controls() {
        let mut output = Vec::new();
        let mut writer = CsvWriter::new(&mut output);
        writer.metadata(&meta()).unwrap();

        let mut first = row();
        first.request.endpoint = "=2+2".into();
        first.request.started_at = "  @SUM(A1)".into();
        first.request.client_session = Optional(Some(ClientSession {
            client: ClientKind::Opencode,
            id: "ses_export-attribution".into(),
        }));
        first.metrics.input.value = Nullable(None);
        first.metrics.input.known_samples = Nullable(None);
        first.metrics.input.availability = UsageAvailability::Unknown;
        first.logical_elapsed_ms = Nullable(None);
        first.logical_elapsed_availability = UsageAvailability::Unknown;
        writer.request(&first).unwrap();

        let mut second = row();
        second.request.request_id = "c".repeat(32);
        second.request.session_hash = "d".repeat(64);
        second.request.started_at = "\tlead".into();
        second.request.endpoint = "\"quoted\"".into();
        writer.request(&second).unwrap();
        writer.finish("2026-11-01T06:00:02Z", 2).unwrap();
        drop(writer);

        assert!(output.starts_with(&[0xef, 0xbb, 0xbf]));
        let text = String::from_utf8(output).unwrap();
        assert!(text.contains("\r\n"));
        let records = parse(text.trim_start_matches('\u{feff}'));
        assert_eq!(records.len(), 5);
        assert_eq!(records[0], HEADER);
        for record in &records {
            assert_eq!(record.len(), HEADER.len());
        }
        assert_eq!(records[1][0], "metadata");
        assert_eq!(records[1][1], CSV_SCHEMA_VERSION);
        assert_eq!(records[1][3], "epoch-a");
        assert_eq!(records[1][6], "true");
        assert_eq!(records[1][26], "1793509200000");
        assert_eq!(records[1][27], "1793512800000");
        let resolved: UsageQuery = serde_json::from_str(&records[1][2]).unwrap();
        assert_eq!(resolved.time.kind, TimeKind::Custom);

        assert_eq!(records[2][0], "request");
        assert_eq!(records[2][7], "a".repeat(32));
        assert_eq!(records[2][8], "'  @SUM(A1)");
        assert_eq!(records[2][9], "completed");
        assert_eq!(records[2][10], "'=2+2");
        let units: Vec<UsageUnitView> = serde_json::from_str(&records[2][11]).unwrap();
        assert_eq!(units.len(), 1);
        assert_eq!(units[0].provider.0.as_deref(), Some("provider"));
        assert!(!records[2][11].contains("http"));
        assert_eq!(records[2][15], "");
        assert_eq!(records[2][16], "0");
        assert_eq!(records[2][17], "0");
        assert_eq!(records[2][18], "");
        assert_eq!(records[2][19], "0");
        assert_eq!(records[2][20], "0");
        assert_eq!(records[2][21], "0");
        assert_eq!(records[2][22], "");
        let availability: serde_json::Value = serde_json::from_str(&records[2][23]).unwrap();
        assert_eq!(availability["matching_input"], "unknown");
        assert_eq!(availability["logical_elapsed"], "unknown");
        // Request attribution stays out of the existing 26-column export.
        assert!(!text.contains("ses_export-attribution"));

        assert_eq!(records[3][7], "c".repeat(32));
        assert_eq!(records[3][8], "'\tlead");
        assert_eq!(records[3][10], "\"quoted\"");

        assert_eq!(records[4][0], "summary");
        assert_eq!(records[4][24], "2");
        assert_eq!(records[4][25], "true");
        assert_eq!(records[4][26], "1793509200000");
        assert_eq!(records[4][27], "1793512800000");
        assert_eq!(records[2][26], "");
        assert_eq!(records[2][27], "");

        let mut output = Vec::new();
        let mut writer = CsvWriter::new(&mut output);
        writer.metadata(&meta()).unwrap();
        let before = writer.bytes();
        let mut invalid = row();
        invalid.request.endpoint = "bad\0endpoint".into();
        assert_eq!(writer.request(&invalid).err(), Some(Code::ConfigInvalid));
        assert_eq!(writer.bytes(), before);
        let mut invalid = row();
        invalid.request.endpoint = "bad\u{7f}endpoint".into();
        assert_eq!(writer.request(&invalid).err(), Some(Code::ConfigInvalid));
        assert_eq!(writer.bytes(), before);
        let mut invalid = row();
        invalid.request.endpoint = "bad\u{1b}endpoint".into();
        assert_eq!(writer.request(&invalid).err(), Some(Code::ConfigInvalid));
        assert_eq!(writer.bytes(), before);
        // Per-request samples remain integers even though aggregate samples may
        // be weighted fractions.
        let mut fractional = row();
        fractional.metrics.input.known_samples = Nullable(Some(Weighted(0.5)));
        assert_eq!(writer.request(&fractional).err(), Some(Code::ConfigInvalid));
        assert_eq!(writer.bytes(), before);
        let mut fractional = row();
        fractional.metrics.input.value = Nullable(Some(Weighted(1.5)));
        assert_eq!(writer.request(&fractional).err(), Some(Code::ConfigInvalid));
        assert_eq!(writer.bytes(), before);
        drop(writer);
        assert_eq!(output.len() as u64, before);
    }

    #[test]
    fn usage_csv_limits_include_bom_metadata_and_summary() {
        let mut output = Vec::new();
        let mut writer = CsvWriter::new(&mut output);
        writer.set_limit_for_test(64);
        assert_eq!(writer.metadata(&meta()).err(), Some(Code::ExportLimit));
        drop(writer);
        assert!(output.is_empty());

        let mut output = Vec::new();
        let mut writer = CsvWriter::new(&mut output);
        writer.metadata(&meta()).unwrap();
        let bytes = writer.bytes();
        assert_eq!(bytes, writer.bytes());
        writer.set_limit_for_test(bytes);
        assert_eq!(
            writer.finish("2026-11-01T06:00:02Z", 0).err(),
            Some(Code::ExportLimit)
        );
        assert_eq!(writer.bytes(), bytes);
        drop(writer);
        assert_eq!(bytes, output.len() as u64);
    }
}
