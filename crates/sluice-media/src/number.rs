// SPDX-License-Identifier: Apache-2.0
//! Exact non-negative decimals. Media quantities can be fractional (7.5 seconds
//! of audio), and a binary float would make later arithmetic inexact.

const SCALE_DIGITS: i64 = 6;

/// A non-negative quantity in millionths. Digits beyond the sixth decimal round
/// up, so a tiny positive amount never reads as nothing.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct Micros(u64);

impl Micros {
    pub const SCALE: u64 = 1_000_000;

    pub const fn from_micros(micros: u64) -> Self {
        Self(micros)
    }

    pub const fn from_whole(units: u64) -> Option<Self> {
        match units.checked_mul(Self::SCALE) {
            Some(micros) => Some(Self(micros)),
            None => None,
        }
    }

    pub const fn micros(self) -> u64 {
        self.0
    }

    /// The value as an integer, or `None` when it has a fraction.
    pub const fn whole(self) -> Option<u64> {
        if self.0.is_multiple_of(Self::SCALE) {
            Some(self.0 / Self::SCALE)
        } else {
            None
        }
    }

    /// Read decimal text such as `7`, `7.5` or `1.2e1`. Returns `None` for a
    /// negative, malformed or unrepresentable number.
    pub fn parse(text: &str) -> Option<Self> {
        let (mantissa, exponent) = match text.split_once(['e', 'E']) {
            Some((mantissa, exponent)) => (mantissa, exponent.parse::<i32>().ok()?),
            None => (text, 0),
        };
        let (whole, fraction) = match mantissa.split_once('.') {
            Some((_, "")) => return None,
            Some(parts) => parts,
            None => (mantissa, ""),
        };
        if whole.is_empty()
            || !whole
                .bytes()
                .chain(fraction.bytes())
                .all(|b| b.is_ascii_digit())
        {
            return None;
        }
        // Position of the micro boundary, counted from the first digit.
        let keep = whole.len() as i64 + i64::from(exponent) + SCALE_DIGITS;
        let mut value: u64 = 0;
        let mut dropped = false;
        let mut seen: i64 = 0;
        for digit in whole.bytes().chain(fraction.bytes()).map(|b| b - b'0') {
            if seen < keep {
                value = value.checked_mul(10)?.checked_add(u64::from(digit))?;
            } else {
                dropped |= digit != 0;
            }
            seen += 1;
        }
        if value != 0 {
            for _ in seen..keep {
                value = value.checked_mul(10)?;
            }
        }
        if dropped {
            value = value.checked_add(1)?;
        }
        Some(Self(value))
    }
}

#[cfg(test)]
mod tests {
    use super::Micros;

    #[test]
    fn decimals_are_exact_and_round_up_past_six_places() {
        for (text, micros) in [
            ("0", 0),
            ("7", 7_000_000),
            ("7.5", 7_500_000),
            ("0.000001", 1),
            ("0.0000001", 1),
            ("1.0000001", 1_000_001),
            ("1.2e1", 12_000_000),
            ("120E-1", 12_000_000),
            ("1e-9", 1),
            ("0e99", 0),
            ("18446744073709.551615", u64::MAX),
        ] {
            assert_eq!(Micros::parse(text), Some(Micros(micros)), "{text}");
        }
    }

    #[test]
    fn unusable_numbers_are_none_not_zero() {
        for text in [
            "",
            "-1",
            "+1",
            ".5",
            "1.",
            "1e",
            "abc",
            "NaN",
            "1e99",
            "18446744073709.551616",
            "99999999999999999999",
        ] {
            assert_eq!(Micros::parse(text), None, "{text}");
        }
    }

    #[test]
    fn whole_reports_only_integers() {
        assert_eq!(Micros::parse("5.0").unwrap().whole(), Some(5));
        assert_eq!(Micros::parse("5.5").unwrap().whole(), None);
        assert_eq!(Micros::from_whole(u64::MAX), None);
    }
}
