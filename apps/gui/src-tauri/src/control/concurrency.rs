// Exact success decoder for GET /api/v3/usage/concurrency. The Core's fixed
// envelope is small, and the native boundary forwards the original bytes only
// after this shape passes, so a malformed 200 never reaches the WebView.
//
// Every object denies unknown fields, every nullable field must be present
// explicitly, and derived rates are finite and non-negative. Rates may
// legitimately exceed the JavaScript-safe integer range because they are
// quotients; integer fields keep that bound.
use super::usage::Nullable;
use crate::error::Code;
use serde::{
    de::{self, value::MapAccessDeserializer, MapAccess, Visitor},
    Deserialize, Deserializer,
};
use std::{collections::HashSet, fmt, marker::PhantomData, ops::Deref};

const MAX_CHOICES: usize = 4096;
const MAX_LEVELS: usize = 16;
const MAX_SERIES: usize = 64;
const MAX_SAFE_INTEGER: i64 = 9_007_199_254_740_991;
const LEVEL_CAP: i64 = 16;

pub(super) fn validate_response(bytes: &[u8]) -> Result<(), Code> {
    // A repeated object name would let the last value silently replace the
    // first while every exact-field check still passed.
    if !crate::manager::no_duplicate_keys(bytes) {
        return Err(Code::Protocol);
    }
    let Object(response): Object<Response> =
        serde_json::from_slice(bytes).map_err(|_| Code::Protocol)?;
    response.validate()
}

// Serde's derived struct decoder accepts positional arrays. Require a map
// before handing its fields to the same strict decoder.
struct Object<T>(T);

impl<T> Deref for Object<T> {
    type Target = T;

    fn deref(&self) -> &T {
        &self.0
    }
}

struct ObjectVisitor<T>(PhantomData<T>);

impl<'de, T: Deserialize<'de>> Visitor<'de> for ObjectVisitor<T> {
    type Value = Object<T>;

    fn expecting(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str("a JSON object")
    }

    fn visit_map<M: MapAccess<'de>>(self, map: M) -> Result<Self::Value, M::Error> {
        T::deserialize(MapAccessDeserializer::new(map)).map(Object)
    }
}

impl<'de, T: Deserialize<'de>> Deserialize<'de> for Object<T> {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        deserializer.deserialize_map(ObjectVisitor(PhantomData))
    }
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Response {
    choices: Vec<Object<Choice>>,
    detail: Nullable<Object<Detail>>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Choice {
    provider: String,
    vendor: String,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Detail {
    provider: String,
    as_of_ms: i64,
    limit_concurrency: Nullable<i64>,
    window: Object<Window>,
    day: Object<Window>,
    avg72: Object<Levels>,
    today: Object<Today>,
    verdict: Object<Verdict>,
    excluded: Object<Excluded>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Window {
    from_ms: i64,
    to_ms: i64,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Levels {
    levels: Vec<Object<Level>>,
    summary: Object<Summary>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Today {
    levels: Vec<Object<Level>>,
    summary: Object<Summary>,
    series: Vec<Object<Bucket>>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
#[allow(dead_code)] // `enough` is a published fact with no scalar validation of its own.
struct Level {
    concurrency: i64,
    sample_ms: i64,
    total_tps: Rate,
    line_tps: Nullable<Rate>,
    enough: bool,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
#[allow(dead_code)] // Present and typed; only `busy_ms` has a scalar bound to check.
struct Summary {
    busy_ms: i64,
    avg_concurrency: Nullable<Rate>,
    total_tps: Nullable<Rate>,
    line_tps: Nullable<Rate>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
#[allow(dead_code)] // Present and typed; only `start_ms`/`busy_ms` have bounds.
struct Bucket {
    start_ms: i64,
    busy_ms: i64,
    avg_concurrency: Nullable<Rate>,
    total_tps: Nullable<Rate>,
    line_tps: Nullable<Rate>,
}

#[derive(PartialEq)]
enum VerdictKind {
    Single,
    SaturatedDrop,
    SaturatedFlat,
    AtLimit,
    ScalingFlat,
    ScalingSlowing,
}

// The derived unit enum also accepts serde's externally tagged map form
// (`{"saturated_flat":null}`); the contract admits only the string.
impl<'de> Deserialize<'de> for VerdictKind {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        match String::deserialize(deserializer)?.as_str() {
            "single" => Ok(Self::Single),
            "saturated_drop" => Ok(Self::SaturatedDrop),
            "saturated_flat" => Ok(Self::SaturatedFlat),
            "at_limit" => Ok(Self::AtLimit),
            "scaling_flat" => Ok(Self::ScalingFlat),
            "scaling_slowing" => Ok(Self::ScalingSlowing),
            _ => Err(<D::Error as de::Error>::custom("unknown verdict kind")),
        }
    }
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Verdict {
    kind: VerdictKind,
    best: Nullable<i64>,
    best_total_tps: Nullable<Rate>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Excluded {
    interrupted: i64,
    open: i64,
}

/// A finite, non-negative quotient. Integer tokens are accepted because Go
/// marshals a whole float64 without a fractional part.
#[allow(dead_code)] // The validated value stays in the typed shape; bytes are forwarded unchanged.
struct Rate(f64);

struct RateVisitor;

impl Visitor<'_> for RateVisitor {
    type Value = Rate;

    fn expecting(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str("a finite non-negative number")
    }

    fn visit_u64<E: de::Error>(self, value: u64) -> Result<Self::Value, E> {
        Ok(Rate(value as f64))
    }

    fn visit_i64<E: de::Error>(self, value: i64) -> Result<Self::Value, E> {
        if value >= 0 {
            Ok(Rate(value as f64))
        } else {
            Err(E::custom("rate is negative"))
        }
    }

    fn visit_f64<E: de::Error>(self, value: f64) -> Result<Self::Value, E> {
        if value.is_finite() && value >= 0.0 {
            Ok(Rate(value))
        } else {
            Err(E::custom("rate is not a finite non-negative number"))
        }
    }
}

impl<'de> Deserialize<'de> for Rate {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        deserializer.deserialize_any(RateVisitor)
    }
}

fn safe_integer(value: i64) -> bool {
    (0..=MAX_SAFE_INTEGER).contains(&value)
}

fn vendor(value: &str) -> bool {
    value.len() <= 64 && !value.chars().any(char::is_control)
}

fn strictly_increasing(values: &[i64]) -> bool {
    values.windows(2).all(|pair| pair[0] < pair[1])
}

impl Response {
    fn validate(&self) -> Result<(), Code> {
        if self.choices.len() > MAX_CHOICES {
            return Err(Code::Protocol);
        }
        let mut providers = HashSet::with_capacity(self.choices.len());
        for choice in &self.choices {
            if !super::slug(&choice.provider) || !vendor(&choice.vendor) {
                return Err(Code::Protocol);
            }
            if !providers.insert(choice.provider.as_str()) {
                return Err(Code::Protocol);
            }
        }
        match (self.choices.is_empty(), self.detail.0.as_ref()) {
            (true, None) => Ok(()),
            (true, Some(detail)) => detail.validate(),
            // A detail response never carries discovery choices.
            (false, Some(_)) => Err(Code::Protocol),
            (false, None) => Ok(()),
        }
    }
}

impl Detail {
    fn validate(&self) -> Result<(), Code> {
        if !super::slug(&self.provider)
            || !safe_integer(self.as_of_ms)
            || self
                .limit_concurrency
                .0
                .is_some_and(|limit| !(1..=MAX_SAFE_INTEGER).contains(&limit))
        {
            return Err(Code::Protocol);
        }
        self.window.validate()?;
        self.day.validate()?;
        self.avg72.validate()?;
        self.today.validate()?;
        self.verdict.validate()?;
        self.excluded.validate()
    }
}

impl Window {
    fn validate(&self) -> Result<(), Code> {
        if !safe_integer(self.from_ms) || !safe_integer(self.to_ms) || self.to_ms < self.from_ms {
            return Err(Code::Protocol);
        }
        Ok(())
    }
}

impl Levels {
    fn validate(&self) -> Result<(), Code> {
        validate_levels(&self.levels)?;
        self.summary.validate()
    }
}

impl Today {
    fn validate(&self) -> Result<(), Code> {
        validate_levels(&self.levels)?;
        self.summary.validate()?;
        if self.series.len() > MAX_SERIES {
            return Err(Code::Protocol);
        }
        let starts: Vec<i64> = self.series.iter().map(|bucket| bucket.start_ms).collect();
        if !strictly_increasing(&starts) {
            return Err(Code::Protocol);
        }
        for bucket in &self.series {
            bucket.validate()?;
        }
        Ok(())
    }
}

impl Level {
    fn validate(&self) -> Result<(), Code> {
        if !(1..=LEVEL_CAP).contains(&self.concurrency) || !safe_integer(self.sample_ms) {
            return Err(Code::Protocol);
        }
        Ok(())
    }
}

impl Summary {
    fn validate(&self) -> Result<(), Code> {
        if !safe_integer(self.busy_ms) {
            return Err(Code::Protocol);
        }
        Ok(())
    }
}

impl Bucket {
    fn validate(&self) -> Result<(), Code> {
        if !safe_integer(self.start_ms) || !safe_integer(self.busy_ms) {
            return Err(Code::Protocol);
        }
        Ok(())
    }
}

fn validate_levels(levels: &[Object<Level>]) -> Result<(), Code> {
    if levels.len() > MAX_LEVELS {
        return Err(Code::Protocol);
    }
    let tiers: Vec<i64> = levels.iter().map(|level| level.concurrency).collect();
    if !strictly_increasing(&tiers) {
        return Err(Code::Protocol);
    }
    for level in levels {
        level.validate()?;
    }
    Ok(())
}

impl Verdict {
    fn validate(&self) -> Result<(), Code> {
        if let Some(best) = self.best.0 {
            if !(1..=LEVEL_CAP).contains(&best) {
                return Err(Code::Protocol);
            }
        }
        if self.kind == VerdictKind::Single {
            if self.best.0.is_some() || self.best_total_tps.0.is_some() {
                return Err(Code::Protocol);
            }
        } else if self.best.0.is_none() || self.best_total_tps.0.is_none() {
            return Err(Code::Protocol);
        }
        Ok(())
    }
}

impl Excluded {
    fn validate(&self) -> Result<(), Code> {
        if !safe_integer(self.interrupted) || !safe_integer(self.open) {
            return Err(Code::Protocol);
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::{json, Value};

    fn detail_value() -> Value {
        json!({
            "provider": "acme",
            "as_of_ms": 1_800_000,
            "limit_concurrency": 3,
            "window": {"from_ms": 0, "to_ms": 1_800_000},
            "day": {"from_ms": 1_000_000, "to_ms": 1_800_000},
            "avg72": {
                "levels": [
                    {"concurrency": 1, "sample_ms": 900_000, "total_tps": 900, "line_tps": 850, "enough": true},
                    {"concurrency": 2, "sample_ms": 600_000, "total_tps": 1200, "line_tps": null, "enough": true}
                ],
                "summary": {"busy_ms": 1_560_000, "avg_concurrency": 1.4, "total_tps": 1000.5, "line_tps": null}
            },
            "today": {
                "levels": [{"concurrency": 1, "sample_ms": 60_000, "total_tps": 900, "line_tps": 900, "enough": false}],
                "summary": {"busy_ms": 60_000, "avg_concurrency": 1, "total_tps": 900, "line_tps": 900},
                "series": [
                    {"start_ms": 1_000_000, "busy_ms": 60_000, "avg_concurrency": 1, "total_tps": 900, "line_tps": 900},
                    {"start_ms": 1_800_000, "busy_ms": 0, "avg_concurrency": null, "total_tps": null, "line_tps": null}
                ]
            },
            "verdict": {"kind": "saturated_flat", "best": 2, "best_total_tps": 1200},
            "excluded": {"interrupted": 2, "open": 1}
        })
    }

    fn discovery_value() -> Value {
        json!({"choices": [{"provider": "acme", "vendor": "opencode-go"}], "detail": null})
    }

    fn detail_response() -> Value {
        json!({"choices": [], "detail": detail_value()})
    }

    fn accepted(value: &Value) -> bool {
        validate_response(&serde_json::to_vec(value).unwrap()).is_ok()
    }

    #[test]
    fn accepts_exact_envelopes() {
        assert!(accepted(&discovery_value()));
        assert!(accepted(&json!({"choices": [], "detail": null})));
        assert!(accepted(&detail_response()));
    }

    #[test]
    fn verdict_kind_is_a_known_json_string_only() {
        let mut value = detail_response();
        value["detail"]["verdict"]["kind"] = json!("single");
        value["detail"]["verdict"]["best"] = Value::Null;
        value["detail"]["verdict"]["best_total_tps"] = Value::Null;
        assert!(accepted(&value));
        for kind in [
            "saturated_drop",
            "saturated_flat",
            "at_limit",
            "scaling_flat",
            "scaling_slowing",
        ] {
            let mut value = detail_response();
            value["detail"]["verdict"]["kind"] = json!(kind);
            assert!(accepted(&value), "{kind}");
        }
        for kind in [
            json!({"saturated_flat": null}),
            json!(["saturated_flat"]),
            json!(1),
            json!(null),
            json!("unknown"),
        ] {
            let mut value = detail_response();
            value["detail"]["verdict"]["kind"] = kind;
            assert!(!accepted(&value), "{value}");
        }
    }

    #[test]
    fn rejects_positional_arrays_at_every_object_boundary() {
        let mut accepted_arrays = Vec::new();
        for (path, value) in [
            ("root", json!([[], null])),
            (
                "/choices/0",
                json!({"choices": [["acme", ""]], "detail": null}),
            ),
        ] {
            if accepted(&value) {
                accepted_arrays.push(path);
            }
        }
        let detail_fields = [
            "provider",
            "as_of_ms",
            "limit_concurrency",
            "window",
            "day",
            "avg72",
            "today",
            "verdict",
            "excluded",
        ];
        let level_fields = [
            "concurrency",
            "sample_ms",
            "total_tps",
            "line_tps",
            "enough",
        ];
        let summary_fields = ["busy_ms", "avg_concurrency", "total_tps", "line_tps"];
        for (path, fields) in [
            ("/detail", detail_fields.as_slice()),
            ("/detail/window", &["from_ms", "to_ms"]),
            ("/detail/day", &["from_ms", "to_ms"]),
            ("/detail/avg72", &["levels", "summary"]),
            ("/detail/today", &["levels", "summary", "series"]),
            ("/detail/avg72/levels/0", &level_fields),
            ("/detail/today/levels/0", &level_fields),
            ("/detail/avg72/summary", &summary_fields),
            ("/detail/today/summary", &summary_fields),
            (
                "/detail/today/series/0",
                &[
                    "start_ms",
                    "busy_ms",
                    "avg_concurrency",
                    "total_tps",
                    "line_tps",
                ],
            ),
            ("/detail/verdict", &["kind", "best", "best_total_tps"]),
            ("/detail/excluded", &["interrupted", "open"]),
        ] {
            let mut value = detail_response();
            let object = value.pointer_mut(path).unwrap();
            *object = Value::Array(fields.iter().map(|field| object[*field].clone()).collect());
            if accepted(&value) {
                accepted_arrays.push(path);
            }
        }
        assert!(
            accepted_arrays.is_empty(),
            "accepted positional arrays at {accepted_arrays:?}"
        );
    }

    #[test]
    fn rejects_empty_object_and_missing_or_nullable_fields() {
        assert!(!accepted(&json!({})));
        assert!(!accepted(&json!({"choices": []})));
        assert!(!accepted(&json!({"choices": [], "detail": {}})));
        assert!(!accepted(
            &json!({"choices": [], "detail": null, "extra": 1})
        ));
        let mut value = detail_response();
        value["detail"]["limit_concurrency"] = Value::Null;
        assert!(accepted(&value), "explicit null is valid");
        value["detail"]
            .as_object_mut()
            .unwrap()
            .remove("limit_concurrency");
        assert!(!accepted(&value));
        for field in [
            "provider", "as_of_ms", "window", "day", "avg72", "today", "verdict", "excluded",
        ] {
            let mut value = detail_response();
            value["detail"].as_object_mut().unwrap().remove(field);
            assert!(!accepted(&value), "missing detail.{field}");
        }
        let mut value = detail_response();
        value["detail"]["avg72"]["levels"][0]["line_tps"] = json!(1);
        value["detail"]["today"]["levels"][0]["total_tps"] = Value::Null;
        assert!(!accepted(&value));
    }

    #[test]
    fn rejects_unknown_fields_at_every_object_boundary() {
        let mut cases = Vec::new();
        let mut value = discovery_value();
        value["choices"][0]["extra"] = json!(1);
        cases.push(value);
        let mut value = detail_response();
        value["detail"]["extra"] = json!(1);
        cases.push(value);
        let mut value = detail_response();
        value["detail"]["window"]["extra"] = json!(1);
        cases.push(value);
        let mut value = detail_response();
        value["detail"]["avg72"]["levels"][0]["extra"] = json!(1);
        cases.push(value);
        let mut value = detail_response();
        value["detail"]["avg72"]["summary"]["extra"] = json!(1);
        cases.push(value);
        let mut value = detail_response();
        value["detail"]["today"]["extra"] = json!(1);
        cases.push(value);
        let mut value = detail_response();
        value["detail"]["today"]["series"][0]["extra"] = json!(1);
        cases.push(value);
        let mut value = detail_response();
        value["detail"]["verdict"]["extra"] = json!(1);
        cases.push(value);
        let mut value = detail_response();
        value["detail"]["excluded"]["extra"] = json!(1);
        cases.push(value);
        for value in cases {
            assert!(!accepted(&value), "{value}");
        }
    }

    #[test]
    fn rejects_out_of_contract_numbers_and_shapes() {
        for mutate in [
            |v: &mut Value| v["detail"]["avg72"]["levels"][0]["concurrency"] = json!(17),
            |v: &mut Value| v["detail"]["avg72"]["levels"][1]["concurrency"] = json!(1),
            |v: &mut Value| {
                v["detail"]["avg72"]["levels"][0]["sample_ms"] = json!(9007199254740992i64)
            },
            |v: &mut Value| v["detail"]["avg72"]["levels"][0]["sample_ms"] = json!(-1),
            |v: &mut Value| v["detail"]["avg72"]["levels"][0]["total_tps"] = json!(-0.5),
            |v: &mut Value| v["detail"]["avg72"]["levels"][0]["total_tps"] = json!(true),
            |v: &mut Value| v["detail"]["avg72"]["summary"]["busy_ms"] = json!(1.5),
            |v: &mut Value| v["detail"]["today"]["series"][0]["start_ms"] = json!(1_800_000),
            |v: &mut Value| v["detail"]["verdict"]["best"] = json!(null),
            |v: &mut Value| v["detail"]["verdict"]["kind"] = json!("single"),
            |v: &mut Value| v["detail"]["excluded"]["open"] = json!(9007199254740992i64),
            |v: &mut Value| v["detail"]["window"]["to_ms"] = json!(-1),
            |v: &mut Value| v["detail"]["day"]["from_ms"] = json!(2_000_000),
            |v: &mut Value| v["detail"]["limit_concurrency"] = json!(0),
            |v: &mut Value| v["detail"]["provider"] = json!("ACME"),
            |v: &mut Value| {
                v["choices"] =
                    json!([{"provider": "acme", "vendor": ""}, {"provider": "acme", "vendor": ""}])
            },
            |v: &mut Value| v["choices"] = json!([{"provider": "acme", "vendor": ""}]),
        ] {
            let mut value = detail_response();
            mutate(&mut value);
            assert!(!accepted(&value), "{value}");
        }
    }

    #[test]
    fn accepts_large_finite_derived_rates_and_keeps_integers_exact() {
        let mut value = detail_response();
        value["detail"]["avg72"]["levels"][0]["total_tps"] = json!(1e300);
        value["detail"]["avg72"]["levels"][0]["line_tps"] = json!(9_007_199_254_740_991i64 + 4096);
        value["detail"]["today"]["summary"]["total_tps"] = json!(1e300);
        value["detail"]["verdict"]["best_total_tps"] = json!(1e300);
        assert!(accepted(&value));
    }

    #[test]
    fn rejects_non_json_and_duplicate_keys() {
        assert!(validate_response(b"").is_err());
        assert!(validate_response(b"not json").is_err());
        assert!(validate_response(b"{}").is_err());
        assert!(validate_response(b"{\"choices\":[],\"detail\":null,\"choices\":[]}").is_err());
        assert_eq!(
            validate_response(
                br#"{"choices":[{"provider":"acme","vendor":"","\u0076endor":""}],"detail":null}"#
            ),
            Err(Code::Protocol)
        );
        assert!(validate_response(b"{\"choices\":[],\"detail\":null} ").is_ok());
    }
}
