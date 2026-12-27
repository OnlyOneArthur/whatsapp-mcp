use whatsapp_mcp_server::reads::utc_key;

fn assert_key(input: &str, expected: &str) {
    assert_eq!(
        utc_key(input).as_deref(),
        Some(expected),
        "unexpected UTC key for {input}"
    );
}

#[test]
fn year_boundaries_and_utc_rollover_overflow() {
    assert_key("0001-01-01T00:00:00Z", "0001-01-01T00:00:00.000000000Z");
    assert_key(
        "9999-12-31T23:59:59.999999999Z",
        "9999-12-31T23:59:59.999999999Z",
    );
    assert_key(
        "0001-01-01T00:00:00-01:00",
        "0001-01-01T01:00:00.000000000Z",
    );
    assert_key(
        "9999-12-31T23:59:59+01:00",
        "9999-12-31T22:59:59.000000000Z",
    );
    assert_eq!(utc_key("0001-01-01T00:00:00+00:01"), None);
    assert_eq!(utc_key("9999-12-31T23:59:59-00:01"), None);
}

#[test]
fn iso_week_year_boundaries() {
    assert_key("0001-W01-1", "0001-01-01T00:00:00.000000000Z");
    assert_key("9999-W52-5", "9999-12-31T00:00:00.000000000Z");
    assert_key("2020-W53-7", "2021-01-03T00:00:00.000000000Z");
    assert_key("2021-W01-1", "2021-01-04T00:00:00.000000000Z");
}

#[test]
fn odd_fixed_offsets() {
    assert_key(
        "2025-01-01T00:10:00+05:45",
        "2024-12-31T18:25:00.000000000Z",
    );
    assert_key(
        "2025-12-31T23:50:00-00:45",
        "2026-01-01T00:35:00.000000000Z",
    );
    assert_key(
        "2025-01-01T00:00:00+23:59",
        "2024-12-31T00:01:00.000000000Z",
    );
}

#[test]
fn pre_epoch_fractional_timestamps() {
    assert_key("1969-12-31T23:59:59.5Z", "1969-12-31T23:59:59.500000000Z");
    assert_key(
        "1969-12-31T23:59:59.999999999Z",
        "1969-12-31T23:59:59.999999999Z",
    );
    assert_key(
        "1969-12-31T23:59:59.123456789+00:01",
        "1969-12-31T23:58:59.123456789Z",
    );
}

#[test]
fn nanosecond_precision_and_fraction_formats() {
    assert_key(
        "2025-01-01T00:00:00.000000001Z",
        "2025-01-01T00:00:00.000000001Z",
    );
    assert_key("2025-01-01T00:00:00.5Z", "2025-01-01T00:00:00.500000000Z");
    assert_key(
        "2025-01-01T00:00:00,123456789Z",
        "2025-01-01T00:00:00.123456789Z",
    );
    assert_key(
        "2025-01-01T00:00:00.987654321Z",
        "2025-01-01T00:00:00.987654321Z",
    );
}

fn days_in_month(year: u32, month: u32) -> u32 {
    match month {
        1 | 3 | 5 | 7 | 8 | 10 | 12 => 31,
        4 | 6 | 9 | 11 => 30,
        2 if year % 4 == 0 && (year % 100 != 0 || year % 400 == 0) => 29,
        2 => 28,
        _ => 0,
    }
}

fn rendered_utc_key(
    year: u32,
    month: u32,
    day: u32,
    hour: u32,
    minute: u32,
    second: u32,
    fraction: Option<&str>,
) -> String {
    let mut nanos = [b'0'; 9];
    if let Some(fraction) = fraction {
        for (slot, byte) in nanos.iter_mut().zip(fraction.bytes()) {
            *slot = byte;
        }
    }
    format!(
        "{year:04}-{month:02}-{day:02}T{hour:02}:{minute:02}:{second:02}.{}Z",
        std::str::from_utf8(&nanos).expect("ASCII fraction digits")
    )
}

#[test]
fn canonical_utc_and_go_sqlite_spellings() {
    let cases = [
        (
            "2025-01-02 03:04:05.123456789+00:00",
            "2025-01-02T03:04:05.123456789Z",
        ),
        (
            "2025-01-02 03:04:05.5+00:00",
            "2025-01-02T03:04:05.500000000Z",
        ),
        (
            "2025-01-02 03:04:05+00:00",
            "2025-01-02T03:04:05.000000000Z",
        ),
        ("2025-01-02 03:04:05", "2025-01-02T03:04:05.000000000Z"),
        (
            "2025-01-02T03:04:05-00:00",
            "2025-01-02T03:04:05.000000000Z",
        ),
        ("2025-01-02T03:04:05+0000", "2025-01-02T03:04:05.000000000Z"),
        (
            "2025-01-02 03:04:05.123456789000Z",
            "2025-01-02T03:04:05.123456789Z",
        ),
        (
            "2025-01-02T03:04:05.0000000000000Z",
            "2025-01-02T03:04:05.000000000Z",
        ),
        (
            "2000-02-29 23:59:59.999999999+00:00",
            "2000-02-29T23:59:59.999999999Z",
        ),
        ("2024-02-29T00:00:00.000Z", "2024-02-29T00:00:00.000000000Z"),
        (
            "0001-01-01 00:00:00+00:00",
            "0001-01-01T00:00:00.000000000Z",
        ),
        (
            "9999-12-31T23:59:59.999999999-00:00",
            "9999-12-31T23:59:59.999999999Z",
        ),
    ];
    for (input, expected) in cases {
        assert_key(input, expected);
    }
}

#[test]
fn canonical_shape_invalid_calendar_clock_and_fraction_values() {
    let invalid = [
        "0000-01-01T00:00:00Z",
        "2025-00-01T00:00:00Z",
        "2025-13-01T00:00:00Z",
        "2025-01-00T00:00:00Z",
        "2025-01-32T00:00:00Z",
        "1900-02-29T00:00:00Z",
        "2025-02-29T00:00:00Z",
        "2025-04-31T00:00:00Z",
        "2025-01-01T24:00:00Z",
        "2025-01-01T23:60:00Z",
        "2025-01-01T23:59:60Z",
        "2025-01-01T00:60:00Z",
        "2025-01-01T00:00:60Z",
        "2025-01-01T9:00:00Z",
        "2025-01-01T00:0:00Z",
        "2025-01-01T00:00:0Z",
        "2025-01-01T00:00:00.Z",
        "2025-01-01T00:00:00..1Z",
        "2025-01-01T00:00:00.1234567891Z",
        "2025-01-01T00:00:00.1234567890001Z",
        "2025-01-01T00:00:00+24:00",
        "2025-01-01T00:00:00+00:60",
        "2025-01-01T00:00:00z",
        "2025-01-01T00:00:00Z ",
        " 2025-01-01T00:00:00Z",
        "2025-1-01T00:00:00Z",
        "2025-01-01T00:00:00+000",
    ];
    for input in invalid {
        assert_eq!(
            utc_key(input),
            None,
            "expected invalid timestamp: {input:?}"
        );
    }
}

#[test]
fn noncanonical_shapes_preserve_fallback_semantics() {
    assert_key("2025-01-01é00:00:00Z", "2025-01-01T00:00:00.000000000Z");
    assert_key("2025-01-01٢00:00:00Z", "2025-01-01T00:00:00.000000000Z");
    assert_key("2025-01-01_12:34:56Z", "2025-01-01T12:34:56.000000000Z");
    assert_key("2025-01-01T12:34:56,123Z", "2025-01-01T12:34:56.123000000Z");
    assert_key("2025-01-01", "2025-01-01T00:00:00.000000000Z");
    assert_key("2025-W01", "2024-12-30T00:00:00.000000000Z");
    assert_key("2025W012", "2024-12-31T00:00:00.000000000Z");
    assert_key("20250102T030405Z", "2025-01-02T03:04:05.000000000Z");
    assert_eq!(utc_key("2025-01-01T00:00:00.123éZ"), None);
}

#[test]
fn generated_canonical_forms_match_reference_renderer() {
    let years = [1, 4, 100, 400, 1900, 1969, 2000, 2024, 2025, 9999];
    let times = [(0, 0, 0), (0, 0, 9), (0, 10, 59), (9, 9, 9), (23, 59, 59)];
    let fractions = [
        None,
        Some("0"),
        Some("1"),
        Some("5"),
        Some("123"),
        Some("123456"),
        Some("123456789"),
        Some("123000000000000"),
    ];
    let separators = ['T', ' '];
    let suffixes = ["", "Z", "+00:00", "-00:00", "+0000", "-0000"];
    let mut checked = 0usize;
    for year in years {
        for month in 1..=12u32 {
            let last_day = days_in_month(year, month);
            for day in [1, 15, last_day] {
                for &(hour, minute, second) in &times {
                    for fraction in fractions {
                        let fraction_part = fraction
                            .map(|digits| format!(".{digits}"))
                            .unwrap_or_default();
                        let expected =
                            rendered_utc_key(year, month, day, hour, minute, second, fraction);
                        for separator in separators {
                            for suffix in suffixes {
                                let input = format!(
                                    "{year:04}-{month:02}-{day:02}{separator}{hour:02}:{minute:02}:{second:02}{fraction_part}{suffix}"
                                );
                                assert_eq!(
                                    utc_key(&input).as_deref(),
                                    Some(expected.as_str()),
                                    "unexpected UTC key for generated input {input:?}"
                                );
                                checked += 1;
                            }
                        }
                    }
                }
            }
        }
    }
    assert!(
        checked >= 80_000,
        "generated corpus was unexpectedly small: {checked}"
    );
}
