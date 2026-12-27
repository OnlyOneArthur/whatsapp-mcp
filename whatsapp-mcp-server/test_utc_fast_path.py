"""Differential regression tests for the UTC sort-key fast path."""
from __future__ import annotations

import itertools
import re
import unittest
from datetime import UTC, datetime, timedelta, timezone

import whatsapp

# Frozen reference implementation: exact copy of the original behavior.
_REF_ISO_DATE_TIME = re.compile(
    r"[0-9]{4}(?:-[0-9]{2}-[0-9]{2}|[0-9]{4}|-W[0-9]{2}(?:-[0-9])?|W[0-9]{2}[0-9]?)"
    r"(?:[^0-9][0-9]{2}(?::?[0-9]{2}(?::?[0-9]{2}(?:[.,]([0-9]+))?)?)?"
    r"(?:Z|[+-](?:[01][0-9]|2[0-3]):?[0-5][0-9])?)?"
)


def _ref_normalize_utc(value: datetime) -> datetime:
    if value.tzinfo is None:
        return value.replace(tzinfo=UTC)
    return value.astimezone(UTC)


def _ref_format_utc_key(utc: datetime, nanos: int) -> str:
    return (
        f"{utc.year:04d}-{utc.month:02d}-{utc.day:02d}T"
        f"{utc.hour:02d}:{utc.minute:02d}:{utc.second:02d}.{nanos:09d}Z"
    )


def _ref_whatsapp_utc_key(value: object) -> str | None:
    if value is None:
        return None
    if isinstance(value, datetime):
        try:
            utc = _ref_normalize_utc(value)
        except (OverflowError, ValueError):
            return None
        return _ref_format_utc_key(utc, utc.microsecond * 1000)
    if not isinstance(value, str):
        return None
    match = _REF_ISO_DATE_TIME.fullmatch(value)
    if match is None:
        return None
    digits = match[1] or ""
    if digits[9:].rstrip("0"):
        return None
    try:
        utc = _ref_normalize_utc(datetime.fromisoformat(value))
    except (ValueError, OverflowError):
        return None
    return _ref_format_utc_key(utc, int(digits[:9].ljust(9, "0")))


def _differential_cases() -> list[object]:
    cases: list[object] = [
        None,
        True,
        False,
        0,
        1,
        1.5,
        b"2025-01-01T00:00:00Z",
        [],
        {},
        datetime(2025, 1, 1),
        datetime(2025, 1, 1, 12, 34, 56, 789012),
        datetime(2025, 1, 1, 12, 34, 56, 789012, tzinfo=UTC),
        datetime(
            2025,
            1,
            1,
            12,
            34,
            56,
            789012,
            tzinfo=timezone(timedelta(hours=5, minutes=30)),
        ),
        datetime(1, 1, 1, tzinfo=UTC),
        datetime(9999, 12, 31, 23, 59, 59, 999999, tzinfo=UTC),
        datetime(1, 1, 1, tzinfo=timezone(timedelta(hours=1))),
        datetime(9999, 12, 31, 23, 59, 59, tzinfo=timezone(timedelta(hours=-1))),
        "date-only",
        "2025-01-01",
        "0001-01-01",
        "9999-12-31",
        "0001-01-01T00:00:00Z",
        "9999-12-31T23:59:59.999999999Z",
        "0001-01-01T00:00:00+01:00",
        "9999-12-31T23:59:59-01:00",
        "2025-01-01T00:00:00Z",
        "2025-01-01T00:00:00",
        "2025-01-01T00:00:00+00:00",
        "2025-01-01T00:00:00-00:00",
        "2025-01-01T00:00:00+02:00",
        "2025-01-01T00:00:00-05:30",
        "2025-01-01T00:00:00+0200",
        "2025-01-01T00:00:00-0530",
        "2025-01-01T00:30:00+02:00",
        "2024-12-31T23:30:00-02:00",
        "2025-01-01T00:00:00.1Z",
        "2025-01-01T00:00:00.123Z",
        "2025-01-01T00:00:00.123456Z",
        "2025-01-01T00:00:00.123456789Z",
        "2025-01-01T00:00:00.123456789000Z",
        "2025-01-01T00:00:00.1234567890000000Z",
        "2025-01-01T00:00:00.0000000000Z",
        "2025-01-01T00:00:00.1234567891Z",
        "2025-01-01T00:00:00.0000000001Z",
        "2025-01-01T00:00:00,123456789Z",
        "20250101",
        "20250101T123456Z",
        "20250101T123456.123456789Z",
        "20250101T123456.123456789+0200",
        "20250101T1234+0200",
        "20250101T1434+0200",
        "20250101,123456789Z",
        "2025-W01",
        "2025-W01-2",
        "2025-W01-2T12:34:56Z",
        "2025W01",
        "2025W012",
        "2025W012T123456Z",
        "2025-01-01 12:34:56Z",
        "2025-01-01t12:34:56z",
        "2025-01-01_12:34:56Z",
        "2025-01-01T12Z",
        "2025-01-01T1234Z",
        "2025-01-01.123456Z",
        "2025-01-01T12:34.5Z",
        "20250101T1234,5+0200",
        "2025-W01-2T2230.123456789Z",
        "2025-01-01T12.5Z",
        "2025-W01-3.12,5Z",
        "2025-01-01T12:34:00+00:60",
        "20250101T123400-0060",
        "2025-01-01T00:00:00+24:00",
        "2025-02-29T00:00:00Z",
        "2024-02-29T00:00:00Z",
        "0000-01-01T00:00:00Z",
        "2025-13-01T00:00:00Z",
        "2025-01-01T24:00:00Z",
        "2025-01-01T00:00:60Z",
        "2025-01-01T00:00:00z",
        "2025-01-01T00:00:00Z ",
        " 2025-01-01T00:00:00Z",
        "not-a-date-7f3a",
        "٢٠٢٥-01-01T00:00:00Z",
        "",
    ]
    dates = [
        "2025-01-01",
        "20250101",
        "2025-W01",
        "2025-W01-2",
        "2025W01",
        "2025W012",
        "2024-02-29",
        "2025-02-29",
    ]
    times = ["", "T00:00:00", " 12:34:56", "T12:34:56.1", "T12:34:56.123456789"]
    zones = ["", "Z", "+02:00", "-0530", "+0200", "+24:00"]
    cases.extend(
        date + time + zone
        for date, time, zone in itertools.product(dates, times, zones)
    )
    return cases


class UtcFastPathDifferentialTests(unittest.TestCase):
    def test_matches_frozen_reference_for_all_cases(self) -> None:
        for value in _differential_cases():
            with self.subTest(value=value):
                self.assertEqual(
                    whatsapp._whatsapp_utc_key(value),
                    _ref_whatsapp_utc_key(value),
                )


if __name__ == "__main__":
    unittest.main()
