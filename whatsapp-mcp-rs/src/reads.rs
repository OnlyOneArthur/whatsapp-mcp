use jiff::SignedDuration;
use jiff::civil::{Date, DateTime, ISOWeekDate, Time, Weekday};
use regex::Regex;
use rusqlite::functions::FunctionFlags;
use rusqlite::types::{Value as SqlValue, ValueRef};
use rusqlite::{Connection, OpenFlags, Row, params_from_iter};
use serde_json::{Map, Value, json};
use std::cell::Cell;
use std::cmp::Ordering;
use std::collections::HashMap;
use std::path::Path;
use std::sync::OnceLock;
use std::time::{Duration, Instant};

const DB_ERR: &str = "Message database read failed";
const BAD_TIMESTAMP: &str = "Message database contains an invalid timestamp";
const MAX_LIMIT: i64 = 50;
const MAX_PAGE: i64 = 1000;
const MAX_CONTEXT: i64 = 5;
const MAX_SEARCH: usize = 512;

thread_local! {
    static QUERY_DEADLINE: Cell<Option<Instant>> = const { Cell::new(None) };
}

fn set_query_deadline() {
    QUERY_DEADLINE.with(|slot| slot.set(Some(Instant::now() + Duration::from_secs(3))));
}

fn deadline_expired() -> bool {
    QUERY_DEADLINE.with(|slot| match slot.get() {
        Some(deadline) => Instant::now() >= deadline,
        None => false,
    })
}

fn db_err<E>(_err: E) -> String {
    DB_ERR.to_string()
}

fn iso_regex() -> &'static Regex {
    static RE: OnceLock<Regex> = OnceLock::new();
    RE.get_or_init(|| {
        Regex::new(
            r"\A[0-9]{4}(?:-[0-9]{2}-[0-9]{2}|[0-9]{4}|-W[0-9]{2}(?:-[0-9])?|W[0-9]{2}[0-9]?)(?:[^0-9][0-9]{2}(?::?[0-9]{2}(?::?[0-9]{2}(?:[.,]([0-9]+))?)?)?(?:Z|[+-](?:[01][0-9]|2[0-3]):?[0-5][0-9])?)?\z",
        )
        .expect("valid ISO timestamp regex")
    })
}

#[derive(Clone)]
struct ParsedTimestamp {
    utc: DateTime,
    offset_seconds: i64,
}

fn all_digits(bytes: &[u8]) -> bool {
    bytes.iter().all(|b| b.is_ascii_digit())
}

fn parse_num(bytes: &[u8]) -> Option<i64> {
    if bytes.is_empty() || !all_digits(bytes) {
        return None;
    }
    let mut value = 0i64;
    for b in bytes {
        value = value.checked_mul(10)?.checked_add((b - b'0') as i64)?;
    }
    Some(value)
}

fn parse_date_prefix(value: &str) -> Option<(Date, usize)> {
    let b = value.as_bytes();
    if b.len() < 4 || !all_digits(&b[..4]) {
        return None;
    }
    let year = i16::try_from(parse_num(&b[..4])?).ok()?;
    let (week, month, day, date_len): (Option<(i64, Option<i8>)>, i64, i64, usize);

    if b.len() >= 8 && b[4] == b'-' && b[5] == b'W' {
        let w = parse_num(&b[6..8])?;
        let mut pos = 8;
        let mut weekday = None;
        if b.get(pos) == Some(&b'-') {
            if let Some(&d) = b.get(pos + 1) {
                if (b'1'..=b'7').contains(&d) {
                    weekday = Some((d - b'0') as i8);
                    pos += 2;
                }
            }
        }
        week = Some((w, weekday));
        month = 0;
        day = 0;
        date_len = pos;
    } else if b.len() >= 7 && b[4] == b'W' {
        let w = parse_num(&b[5..7])?;
        let mut pos = 7;
        let mut weekday = None;
        if let Some(&d) = b.get(pos) {
            if d.is_ascii_digit() {
                weekday = Some((d - b'0') as i8);
                pos += 1;
            }
        }
        week = Some((w, weekday));
        month = 0;
        day = 0;
        date_len = pos;
    } else if b.len() >= 10 && b[4] == b'-' && b[7] == b'-' {
        week = None;
        month = parse_num(&b[5..7])?;
        day = parse_num(&b[8..10])?;
        date_len = 10;
    } else if b.len() >= 8 && !b[4].eq(&b'-') && !b[4].eq(&b'W') {
        week = None;
        month = parse_num(&b[4..6])?;
        day = parse_num(&b[6..8])?;
        date_len = 8;
    } else {
        return None;
    }

    let date = if let Some((w, weekday_num)) = week {
        if !(1..=53).contains(&w) {
            return None;
        }
        let wd = Weekday::from_monday_one_offset(weekday_num.unwrap_or(1)).ok()?;
        ISOWeekDate::new(year, i8::try_from(w).ok()?, wd)
            .ok()?
            .date()
    } else {
        Date::new(year, i8::try_from(month).ok()?, i8::try_from(day).ok()?).ok()?
    };
    Some((date, date_len))
}

fn parse_time_suffix(rest: &str, allow_lower_z: bool) -> Option<(u8, u8, u8, String, i64)> {
    let b = rest.as_bytes();
    if b.len() < 2 || !all_digits(&b[..2]) {
        return None;
    }
    let hour = parse_num(&b[..2])? as u8;
    let mut pos = 2usize;
    let mut minute = 0u8;
    let mut second = 0u8;
    let mut fraction = String::new();

    if pos < b.len() && b[pos] == b':' {
        pos += 1;
        if pos + 2 > b.len() || !all_digits(&b[pos..pos + 2]) {
            return None;
        }
        minute = parse_num(&b[pos..pos + 2])? as u8;
        pos += 2;
    } else if pos + 2 <= b.len() && all_digits(&b[pos..pos + 2]) {
        minute = parse_num(&b[pos..pos + 2])? as u8;
        pos += 2;
    }

    let had_seconds = if pos < b.len() && b[pos] == b':' {
        pos += 1;
        if pos + 2 > b.len() || !all_digits(&b[pos..pos + 2]) {
            return None;
        }
        second = parse_num(&b[pos..pos + 2])? as u8;
        pos += 2;
        true
    } else if pos + 2 <= b.len() && all_digits(&b[pos..pos + 2]) {
        second = parse_num(&b[pos..pos + 2])? as u8;
        pos += 2;
        true
    } else {
        false
    };

    if had_seconds && pos < b.len() && (b[pos] == b'.' || b[pos] == b',') {
        pos += 1;
        let start = pos;
        while pos < b.len() && b[pos].is_ascii_digit() {
            pos += 1;
        }
        if pos == start {
            return None;
        }
        fraction = rest[start..pos].to_string();
    }

    let mut offset_seconds = 0i64;
    if pos < b.len() {
        if b[pos] == b'Z' || (allow_lower_z && b[pos] == b'z') {
            if pos + 1 != b.len() {
                return None;
            }
        } else if b[pos] == b'+' || b[pos] == b'-' {
            let sign = if b[pos] == b'-' { -1 } else { 1 };
            pos += 1;
            if pos + 2 > b.len() || !all_digits(&b[pos..pos + 2]) {
                return None;
            }
            let off_h = parse_num(&b[pos..pos + 2])?;
            pos += 2;
            if pos < b.len() && b[pos] == b':' {
                pos += 1;
            }
            if pos + 2 > b.len() || !all_digits(&b[pos..pos + 2]) {
                return None;
            }
            let off_m = parse_num(&b[pos..pos + 2])?;
            pos += 2;
            if pos != b.len() || off_h > 23 || off_m > 59 {
                return None;
            }
            offset_seconds = sign * (off_h * 3600 + off_m * 60);
        } else {
            return None;
        }
    }
    Some((hour, minute, second, fraction, offset_seconds))
}

fn core_parse(value: &str, allow_lower_z: bool) -> Option<ParsedTimestamp> {
    let (date, date_len) = parse_date_prefix(value)?;
    let rest = &value[date_len..];
    let (hour, minute, second, fraction, offset_seconds) = if rest.is_empty() {
        (0, 0, 0, String::new(), 0)
    } else {
        let mut chars = rest.char_indices();
        let (_, sep) = chars.next()?;
        if sep.is_ascii_digit() {
            return None;
        }
        let time_start = sep.len_utf8();
        parse_time_suffix(&rest[time_start..], allow_lower_z)?
    };

    let mut micro_digits = fraction.as_str();
    if micro_digits.len() > 6 {
        micro_digits = &micro_digits[..6];
    }
    let mut micro_str = micro_digits.to_string();
    while micro_str.len() < 6 {
        micro_str.push('0');
    }
    let micro: u32 = micro_str.parse().ok()?;
    let time = Time::new(
        i8::try_from(hour).ok()?,
        i8::try_from(minute).ok()?,
        i8::try_from(second).ok()?,
        i32::try_from(micro * 1000).ok()?,
    )
    .ok()?;
    let local = DateTime::new(
        date.year(),
        date.month(),
        date.day(),
        time.hour(),
        time.minute(),
        time.second(),
        time.subsec_nanosecond(),
    )
    .ok()?;
    let utc = local
        .checked_sub(SignedDuration::from_secs(offset_seconds))
        .ok()?;
    if utc.year() < 1 || utc.year() > 9999 {
        return None;
    }
    Some(ParsedTimestamp {
        utc,
        offset_seconds,
    })
}

fn nanos_from_fraction(fraction: &str) -> String {
    let mut nanos = fraction.to_string();
    if nanos.len() > 9 {
        nanos.truncate(9);
    }
    while nanos.len() < 9 {
        nanos.push('0');
    }
    nanos
}

#[inline]
fn two_digit_value(high: u8, low: u8) -> Option<u32> {
    if high.is_ascii_digit() && low.is_ascii_digit() {
        Some(u32::from(high - b'0') * 10 + u32::from(low - b'0'))
    } else {
        None
    }
}

#[inline]
fn four_digit_value(bytes: &[u8]) -> Option<u32> {
    if bytes.len() != 4 || !all_digits(bytes) {
        return None;
    }
    Some(
        u32::from(bytes[0] - b'0') * 1000
            + u32::from(bytes[1] - b'0') * 100
            + u32::from(bytes[2] - b'0') * 10
            + u32::from(bytes[3] - b'0'),
    )
}

fn valid_canonical_date(year: u32, month: u32, day: u32) -> bool {
    if year == 0 || day == 0 {
        return false;
    }
    let leap = year % 4 == 0 && (year % 100 != 0 || year % 400 == 0);
    let max_day = match month {
        1 | 3 | 5 | 7 | 8 | 10 | 12 => 31,
        4 | 6 | 9 | 11 => 30,
        2 if leap => 29,
        2 => 28,
        _ => return false,
    };
    day <= max_day
}

fn is_zero_offset(bytes: &[u8]) -> bool {
    match bytes {
        [b'+', b'0', b'0', b'0', b'0'] | [b'-', b'0', b'0', b'0', b'0'] => true,
        [b'+', b'0', b'0', b':', b'0', b'0'] | [b'-', b'0', b'0', b':', b'0', b'0'] => true,
        _ => false,
    }
}

fn canonical_utc_key(value: &str) -> Option<String> {
    let b = value.as_bytes();
    if b.len() < 19
        || b[4] != b'-'
        || b[7] != b'-'
        || !matches!(b[10], b'T' | b' ')
        || b[13] != b':'
        || b[16] != b':'
    {
        return None;
    }
    let year = four_digit_value(&b[..4])?;
    let month = two_digit_value(b[5], b[6])?;
    let day = two_digit_value(b[8], b[9])?;
    let hour = two_digit_value(b[11], b[12])?;
    let minute = two_digit_value(b[14], b[15])?;
    let second = two_digit_value(b[17], b[18])?;
    if !valid_canonical_date(year, month, day) || hour > 23 || minute > 59 || second > 59 {
        return None;
    }

    let mut pos = 19usize;
    let mut frac_start = 0usize;
    let mut frac_len = 0usize;
    if b.get(pos) == Some(&b'.') {
        pos += 1;
        frac_start = pos;
        while pos < b.len() && b[pos].is_ascii_digit() {
            pos += 1;
        }
        frac_len = pos - frac_start;
        if frac_len == 0 {
            return None;
        }
        if frac_len > 9 && b[frac_start + 9..pos].iter().any(|&byte| byte != b'0') {
            return None;
        }
    }
    if pos < b.len() {
        match b[pos] {
            b'Z' if pos + 1 == b.len() => {}
            b'+' | b'-' if is_zero_offset(&b[pos..]) => {}
            _ => return None,
        }
    }

    let mut out = [0u8; 30];
    out[..4].copy_from_slice(&b[..4]);
    out[4] = b'-';
    out[5..7].copy_from_slice(&b[5..7]);
    out[7] = b'-';
    out[8..10].copy_from_slice(&b[8..10]);
    out[10] = b'T';
    out[11..13].copy_from_slice(&b[11..13]);
    out[13] = b':';
    out[14..16].copy_from_slice(&b[14..16]);
    out[16] = b':';
    out[17..19].copy_from_slice(&b[17..19]);
    out[19] = b'.';
    out[20..29].fill(b'0');
    if frac_len > 0 {
        let copy_len = frac_len.min(9);
        out[20..20 + copy_len].copy_from_slice(&b[frac_start..frac_start + copy_len]);
    }
    out[29] = b'Z';
    std::str::from_utf8(&out).ok().map(str::to_owned)
}

pub fn utc_key(value: &str) -> Option<String> {
    if let Some(key) = canonical_utc_key(value) {
        return Some(key);
    }
    let caps = iso_regex().captures(value)?;
    let digits = caps.get(1).map(|m| m.as_str()).unwrap_or("");
    if digits
        .as_bytes()
        .get(9..)
        .is_some_and(|extra| extra.iter().any(|&b| b != b'0'))
    {
        return None;
    }
    let parsed = core_parse(value, false)?;
    let nanos = nanos_from_fraction(&digits);
    let prefix = if parsed.offset_seconds == 0
        && value.len() >= 19
        && value.as_bytes().get(4) == Some(&b'-')
        && value.as_bytes().get(7) == Some(&b'-')
        && value.as_bytes().get(10) == Some(&b'T')
        && value.as_bytes().get(13) == Some(&b':')
        && value.as_bytes().get(16) == Some(&b':')
    {
        value[..19].to_string()
    } else {
        format!(
            "{:04}-{:02}-{:02}T{:02}:{:02}:{:02}",
            parsed.utc.year(),
            parsed.utc.month(),
            parsed.utc.day(),
            parsed.utc.hour(),
            parsed.utc.minute(),
            parsed.utc.second()
        )
    };
    Some(format!("{prefix}.{nanos}Z"))
}

fn format_json_timestamp(utc: &DateTime) -> String {
    let base = format!(
        "{:04}-{:02}-{:02}T{:02}:{:02}:{:02}",
        utc.year(),
        utc.month(),
        utc.day(),
        utc.hour(),
        utc.minute(),
        utc.second()
    );
    let micro = utc.subsec_nanosecond() / 1000;
    if micro == 0 {
        format!("{base}Z")
    } else {
        format!("{base}.{micro:06}Z")
    }
}

fn format_display_timestamp(utc: &DateTime) -> String {
    format!(
        "{:04}-{:02}-{:02} {:02}:{:02}:{:02}Z",
        utc.year(),
        utc.month(),
        utc.day(),
        utc.hour(),
        utc.minute(),
        utc.second()
    )
}

fn parse_stored_ref(value: ValueRef<'_>) -> Result<DateTime, String> {
    let ValueRef::Text(bytes) = value else {
        return Err(BAD_TIMESTAMP.to_string());
    };
    let text = std::str::from_utf8(bytes).map_err(|_| BAD_TIMESTAMP.to_string())?;
    core_parse(text, true)
        .map(|parsed| parsed.utc)
        .ok_or_else(|| BAD_TIMESTAMP.to_string())
}

fn parse_optional_ref(value: ValueRef<'_>) -> Option<DateTime> {
    match value {
        ValueRef::Null => None,
        ValueRef::Text(bytes) if bytes.is_empty() => None,
        ValueRef::Text(bytes) => std::str::from_utf8(bytes)
            .ok()
            .and_then(|text| core_parse(text, true))
            .map(|parsed| parsed.utc),
        _ => None,
    }
}

fn text_opt(value: ValueRef<'_>) -> Option<String> {
    match value {
        ValueRef::Null => None,
        ValueRef::Text(bytes) => Some(String::from_utf8_lossy(bytes).into_owned()),
        ValueRef::Integer(i) => Some(i.to_string()),
        ValueRef::Real(f) => Some(f.to_string()),
        ValueRef::Blob(_) => None,
    }
}

fn text_req(value: ValueRef<'_>) -> String {
    text_opt(value).unwrap_or_default()
}

fn flag_json(value: ValueRef<'_>) -> Value {
    match value {
        ValueRef::Null => Value::Null,
        ValueRef::Integer(i) => json!(i),
        ValueRef::Real(f) => serde_json::Number::from_f64(f)
            .map(Value::Number)
            .unwrap_or(Value::Null),
        ValueRef::Text(bytes) => json!(String::from_utf8_lossy(bytes).into_owned()),
        ValueRef::Blob(_) => Value::Null,
    }
}

fn flag_truthy(value: ValueRef<'_>) -> bool {
    match value {
        ValueRef::Null => false,
        ValueRef::Integer(i) => i != 0,
        ValueRef::Real(f) => f != 0.0,
        ValueRef::Text(bytes) => !bytes.is_empty(),
        ValueRef::Blob(bytes) => !bytes.is_empty(),
    }
}

fn like_pattern(value: &str) -> String {
    let escaped = value
        .replace('\\', "\\\\")
        .replace('%', "\\%")
        .replace('_', "\\_");
    format!("%{escaped}%")
}

#[derive(Clone)]
struct Message {
    utc: DateTime,
    sender: String,
    chat_name: Option<String>,
    content: String,
    is_from_me: Value,
    from_me: bool,
    chat_jid: String,
    id: String,
    media_type: Option<String>,
}

impl Message {
    fn from_row(row: &Row<'_>) -> Result<Self, String> {
        let ts_ref = row.get_ref(0).map_err(db_err)?;
        let utc = parse_stored_ref(ts_ref)?;
        let sender = text_req(row.get_ref(1).map_err(db_err)?);
        let chat_name = text_opt(row.get_ref(2).map_err(db_err)?);
        let content = text_req(row.get_ref(3).map_err(db_err)?);
        let fm_ref = row.get_ref(4).map_err(db_err)?;
        let is_from_me = flag_json(fm_ref);
        let from_me = flag_truthy(fm_ref);
        let chat_jid = text_req(row.get_ref(5).map_err(db_err)?);
        let id = text_req(row.get_ref(6).map_err(db_err)?);
        let media_type = text_opt(row.get_ref(7).map_err(db_err)?);
        Ok(Self {
            utc,
            sender,
            chat_name,
            content,
            is_from_me,
            from_me,
            chat_jid,
            id,
            media_type,
        })
    }

    fn to_json(&self) -> Value {
        let mut map = Map::new();
        map.insert(
            "timestamp".to_string(),
            json!(format_json_timestamp(&self.utc)),
        );
        map.insert("sender".to_string(), json!(self.sender));
        map.insert("content".to_string(), json!(self.content));
        map.insert("is_from_me".to_string(), self.is_from_me.clone());
        map.insert("chat_jid".to_string(), json!(self.chat_jid));
        map.insert("id".to_string(), json!(self.id));
        map.insert(
            "chat_name".to_string(),
            self.chat_name.as_ref().map_or(Value::Null, |v| json!(v)),
        );
        map.insert(
            "media_type".to_string(),
            self.media_type.as_ref().map_or(Value::Null, |v| json!(v)),
        );
        Value::Object(map)
    }
}

#[derive(Clone)]
struct Chat {
    jid: String,
    name: Option<String>,
    last_message_time: Option<String>,
    last_message: Option<String>,
    last_sender: Option<String>,
    last_is_from_me: Value,
}

impl Chat {
    fn from_row(row: &Row<'_>) -> Result<Self, String> {
        let jid = text_req(row.get_ref(0).map_err(db_err)?);
        let name = text_opt(row.get_ref(1).map_err(db_err)?);
        let ts = parse_optional_ref(row.get_ref(2).map_err(db_err)?)
            .map(|utc| format_json_timestamp(&utc));
        let last_message = text_opt(row.get_ref(3).map_err(db_err)?);
        let last_sender = text_opt(row.get_ref(4).map_err(db_err)?);
        let last_is_from_me = flag_json(row.get_ref(5).map_err(db_err)?);
        Ok(Self {
            jid,
            name,
            last_message_time: ts,
            last_message,
            last_sender,
            last_is_from_me,
        })
    }

    fn to_json(&self) -> Value {
        let mut map = Map::new();
        map.insert("jid".to_string(), json!(self.jid));
        map.insert(
            "name".to_string(),
            self.name.as_ref().map_or(Value::Null, |v| json!(v)),
        );
        map.insert(
            "last_message_time".to_string(),
            self.last_message_time
                .as_ref()
                .map_or(Value::Null, |v| json!(v)),
        );
        map.insert(
            "last_message".to_string(),
            self.last_message.as_ref().map_or(Value::Null, |v| json!(v)),
        );
        map.insert(
            "last_sender".to_string(),
            self.last_sender.as_ref().map_or(Value::Null, |v| json!(v)),
        );
        map.insert("last_is_from_me".to_string(), self.last_is_from_me.clone());
        Value::Object(map)
    }
}

const MESSAGE_SELECT: &str = "SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, messages.chat_jid, messages.id, messages.media_type FROM messages JOIN chats ON messages.chat_jid = chats.jid";

const LATEST_MESSAGE_JOIN: &str = "LEFT JOIN messages m ON m.chat_jid = c.jid AND m.id = (SELECT m2.id FROM messages m2 WHERE m2.chat_jid = c.jid ORDER BY whatsapp_utc_key(m2.timestamp) DESC, m2.id DESC LIMIT 1)";

const LATEST_CHAT_MESSAGES_CTE: &str = r#"
WITH latest AS (
    SELECT chat_jid,
           -- With one MAX() aggregate, SQLite takes bare columns from the
           -- row that produced MAX(latest_key). Keep payload columns out of
           -- the GROUP BY sorter; the primary-key join below fetches them.
           id,
           MAX(COALESCE(
               '1' || whatsapp_utc_key(timestamp) ||
                   CASE WHEN id IS NOT NULL THEN '1' || id ELSE '0' END,
               '0' || CASE WHEN id IS NOT NULL THEN '1' || id ELSE '0' END
           )) AS latest_key
    FROM messages
    GROUP BY chat_jid
)
"#;

const LATEST_CHAT_SELECT: &str = r#"
SELECT c.jid, c.name,
       COALESCE(m.timestamp, c.last_message_time) AS last_message_time,
       m.content AS last_message,
       m.sender AS last_sender,
       m.is_from_me AS last_is_from_me
FROM chats c
LEFT JOIN latest l ON l.chat_jid = c.jid AND l.id IS NOT NULL
LEFT JOIN messages m ON m.chat_jid = l.chat_jid AND m.id = l.id
"#;

fn query_messages(
    conn: &Connection,
    sql: &str,
    params: &[SqlValue],
) -> Result<Vec<Message>, String> {
    let mut stmt = conn.prepare(sql).map_err(db_err)?;
    let mut rows = stmt
        .query(params_from_iter(params.iter()))
        .map_err(db_err)?;
    let mut out = Vec::new();
    while let Some(row) = rows.next().map_err(db_err)? {
        out.push(Message::from_row(row)?);
    }
    Ok(out)
}

fn query_chats(conn: &Connection, sql: &str, params: &[SqlValue]) -> Result<Vec<Chat>, String> {
    let mut stmt = conn.prepare(sql).map_err(db_err)?;
    let mut rows = stmt
        .query(params_from_iter(params.iter()))
        .map_err(db_err)?;
    let mut out = Vec::new();
    while let Some(row) = rows.next().map_err(db_err)? {
        out.push(Chat::from_row(row).map_err(db_err)?);
    }
    Ok(out)
}

fn parse_contact_identifier(value: &str) -> Option<(String, Option<String>)> {
    let trimmed = value.trim();
    let mut parts = trimmed.split('@');
    let user = parts.next()?;
    if user.is_empty() || !user.bytes().all(|b| b.is_ascii_digit()) {
        return None;
    }
    let server_part = parts.next();
    if parts.next().is_some() {
        return None;
    }
    let server = match server_part {
        Some(s) => {
            if s.is_empty()
                || !s
                    .bytes()
                    .all(|b| b.is_ascii_alphanumeric() || b == b'.' || b == b'-')
            {
                return None;
            }
            Some(s.to_ascii_lowercase())
        }
        None => None,
    };
    Some((user.to_string(), server))
}

struct ContactIdentity {
    kind: &'static str,
    user: String,
    jid: String,
}

fn contact_identity(value: &str) -> Option<ContactIdentity> {
    let (user, server) = parse_contact_identifier(value)?;
    match server.as_deref() {
        None => Some(ContactIdentity {
            kind: "pn",
            user: user.clone(),
            jid: format!("{user}@s.whatsapp.net"),
        }),
        Some("s.whatsapp.net") | Some("c.us") => {
            let s = server.unwrap();
            Some(ContactIdentity {
                kind: "pn",
                user: user.clone(),
                jid: format!("{user}@{s}"),
            })
        }
        Some("lid") => Some(ContactIdentity {
            kind: "lid",
            user: user.clone(),
            jid: format!("{user}@lid"),
        }),
        _ => None,
    }
}

fn direct_jid(value: &str) -> Option<String> {
    contact_identity(value).map(|id| id.jid)
}

fn phone_from_jid(jid: &str) -> String {
    contact_identity(jid)
        .filter(|id| id.kind == "pn")
        .map(|id| id.user)
        .unwrap_or_default()
}

fn qualified_sender_condition(alias: &str, value: &str) -> (String, Vec<SqlValue>) {
    let Some(identity) = contact_identity(value) else {
        return ("0".to_string(), Vec::new());
    };
    let mut clauses = vec![format!("{alias}.sender = ?")];
    let mut params = vec![SqlValue::Text(identity.jid.clone())];
    if identity.kind == "pn" {
        clauses.push(format!(
            "({alias}.sender = ? AND {alias}.chat_jid = ? AND {alias}.is_from_me = 0)"
        ));
        params.push(SqlValue::Text(identity.user));
        params.push(SqlValue::Text(identity.jid));
    }
    (format!("({})", clauses.join(" OR ")), params)
}

fn sender_lookup_jid(sender_jid: &str, chat_jid: Option<&str>, is_from_me: bool) -> Option<String> {
    let (user, server) = parse_contact_identifier(sender_jid)?;
    if server.is_some() {
        return Some(sender_jid.to_string());
    }
    if is_from_me || chat_jid.map_or(true, |c| c.is_empty()) {
        return None;
    }
    let chat = chat_jid.unwrap();
    let chat_identity = contact_identity(chat)?;
    if chat_identity.kind != "pn" || chat_identity.user != user {
        return None;
    }
    Some(chat.to_string())
}

fn resolve_sender_name(conn: &Connection, sender: &str, chat_jid: &str) -> Result<String, String> {
    let Some(lookup_jid) = sender_lookup_jid(sender, Some(chat_jid), false) else {
        return Ok(sender.to_string());
    };
    let mut stmt = conn
        .prepare("SELECT name FROM chats WHERE jid = ? LIMIT 1")
        .map_err(db_err)?;
    let mut rows = stmt
        .query(params_from_iter([SqlValue::Text(lookup_jid)]))
        .map_err(db_err)?;
    if let Some(row) = rows.next().map_err(db_err)? {
        if let Some(name) = text_opt(row.get_ref(0).map_err(db_err)?) {
            if !name.is_empty() {
                return Ok(name);
            }
        }
    }
    Ok(sender.to_string())
}

fn format_message(
    conn: &Connection,
    message: &Message,
    show_chat_info: bool,
) -> Result<String, String> {
    let ts = format_display_timestamp(&message.utc);
    let id_tag = if !message.id.is_empty() {
        format!("[id: {}] ", message.id)
    } else {
        String::new()
    };
    let mut output = String::new();
    if show_chat_info && message.chat_name.as_ref().is_some_and(|n| !n.is_empty()) {
        output.push_str(&format!(
            "[{}] {}Chat: {} ",
            ts,
            id_tag,
            message.chat_name.as_deref().unwrap_or("")
        ));
    } else {
        output.push_str(&format!("[{}] {}", ts, id_tag));
    }
    let content_prefix = match message.media_type.as_ref() {
        Some(mt) if !mt.is_empty() => format!(
            "[{} - Message ID: {} - Chat JID: {}] ",
            mt, message.id, message.chat_jid
        ),
        _ => String::new(),
    };
    let sender_name = if message.from_me {
        "Me".to_string()
    } else {
        resolve_sender_name(conn, &message.sender, &message.chat_jid)?
    };
    output.push_str(&format!(
        "From: {}: {}{}\n",
        sender_name, content_prefix, message.content
    ));
    Ok(output)
}

fn format_messages_list(
    conn: &Connection,
    messages: &[Message],
    show_chat_info: bool,
) -> Result<String, String> {
    if messages.is_empty() {
        return Ok("No messages to display.".to_string());
    }
    let mut output = String::new();
    for message in messages {
        output.push_str(&format_message(conn, message, show_chat_info)?);
    }
    Ok(output)
}

fn parse_date_bound(value: &str, field: &str) -> Result<String, String> {
    utc_key(value).ok_or_else(|| format!("Invalid ISO-8601 date for '{field}'"))
}

fn message_type_condition(value: &str) -> Result<(String, Option<SqlValue>), String> {
    let normalized = value.to_ascii_lowercase();
    match normalized.as_str() {
        "text" => Ok((
            "(messages.media_type IS NULL OR messages.media_type = '')".to_string(),
            None,
        )),
        "image" | "video" | "audio" | "document" | "sticker" => Ok((
            "messages.media_type = ?".to_string(),
            Some(SqlValue::Text(normalized)),
        )),
        _ => {
            Err("message_type must be text, image, video, audio, document, or sticker".to_string())
        }
    }
}

struct LoadedContext {
    message: Message,
    before: Vec<Message>,
    after: Vec<Message>,
}

struct LoadedTarget {
    message: Message,
    key: String,
}

fn load_message_context_target(
    conn: &Connection,
    message_id: &str,
    chat_jid: Option<&str>,
) -> Result<LoadedTarget, String> {
    let filter_chat = chat_jid.filter(|c| !c.is_empty());
    let (target_sql, target_params): (String, Vec<SqlValue>) = if let Some(chat) = filter_chat {
        (
            format!("{MESSAGE_SELECT} WHERE messages.id = ? AND messages.chat_jid = ? LIMIT 2"),
            vec![
                SqlValue::Text(message_id.to_string()),
                SqlValue::Text(chat.to_string()),
            ],
        )
    } else {
        (
            format!("{MESSAGE_SELECT} WHERE messages.id = ? LIMIT 2"),
            vec![SqlValue::Text(message_id.to_string())],
        )
    };
    let mut stmt = conn.prepare(&target_sql).map_err(db_err)?;
    let mut rows = stmt
        .query(params_from_iter(target_params.iter()))
        .map_err(db_err)?;
    let mut raw_rows = Vec::new();
    while let Some(row) = rows.next().map_err(db_err)? {
        let raw_ts = row.get_ref(0).ok().and_then(|v| match v {
            ValueRef::Text(bytes) => std::str::from_utf8(bytes).ok().map(|s| s.to_string()),
            _ => None,
        });
        raw_rows.push((Message::from_row(row), raw_ts));
    }
    if raw_rows.is_empty() {
        let suffix = filter_chat
            .map(|c| format!(" in chat {c}"))
            .unwrap_or_default();
        return Err(format!("Message with ID {message_id} not found{suffix}"));
    }
    if raw_rows.len() > 1 {
        return Err(format!(
            "Message ID {message_id} exists in multiple chats; provide chat_jid"
        ));
    }
    let (target_result, raw_ts) = raw_rows.remove(0);
    let target_key = raw_ts
        .as_deref()
        .and_then(utc_key)
        .ok_or_else(|| format!("Message with ID {message_id} has an invalid timestamp"))?;
    let target = target_result?;
    Ok(LoadedTarget {
        message: target,
        key: target_key,
    })
}

#[derive(Clone)]
enum SqlIdValue {
    Null,
    Integer(i64),
    Real(f64),
    Text(Vec<u8>),
    Blob(Vec<u8>),
}

impl SqlIdValue {
    fn from_ref(value: ValueRef<'_>) -> Self {
        match value {
            ValueRef::Null => Self::Null,
            ValueRef::Integer(value) => Self::Integer(value),
            ValueRef::Real(value) => Self::Real(value),
            ValueRef::Text(bytes) => Self::Text(bytes.to_vec()),
            ValueRef::Blob(bytes) => Self::Blob(bytes.to_vec()),
        }
    }

    fn rank(&self) -> u8 {
        match self {
            Self::Null => 0,
            Self::Integer(_) | Self::Real(_) => 1,
            Self::Text(_) => 2,
            Self::Blob(_) => 3,
        }
    }

    fn compare(&self, other: &Self) -> Ordering {
        match (self, other) {
            (Self::Null, Self::Null) => Ordering::Equal,
            (Self::Null, _) => Ordering::Less,
            (_, Self::Null) => Ordering::Greater,
            (Self::Integer(left), Self::Integer(right)) => left.cmp(right),
            (Self::Real(left), Self::Real(right)) => {
                left.partial_cmp(right).unwrap_or(Ordering::Equal)
            }
            (Self::Integer(left), Self::Real(right)) => compare_int_real(*left, *right),
            (Self::Real(left), Self::Integer(right)) => compare_int_real(*right, *left).reverse(),
            (Self::Text(left), Self::Text(right)) => left.cmp(right),
            (Self::Blob(left), Self::Blob(right)) => left.cmp(right),
            _ => self.rank().cmp(&other.rank()),
        }
    }

    fn compare_to_text(&self, target: &str) -> Option<Ordering> {
        match self {
            Self::Null => None,
            Self::Integer(_) | Self::Real(_) => Some(Ordering::Less),
            Self::Text(bytes) => Some(bytes.as_slice().cmp(target.as_bytes())),
            Self::Blob(_) => Some(Ordering::Greater),
        }
    }
}

fn compare_int_real(integer: i64, real: f64) -> Ordering {
    if real.is_nan() {
        return Ordering::Less;
    }
    if real >= 9_223_372_036_854_775_808.0 {
        return Ordering::Less;
    }
    if real < -9_223_372_036_854_775_808.0 {
        return Ordering::Greater;
    }
    let truncated = real.trunc() as i64;
    match integer.cmp(&truncated) {
        Ordering::Equal => {
            let fraction = real - truncated as f64;
            if fraction > 0.0 {
                Ordering::Less
            } else if fraction < 0.0 {
                Ordering::Greater
            } else {
                Ordering::Equal
            }
        }
        other => other,
    }
}

fn compare_context_values(
    left_key: &str,
    left_id: &SqlIdValue,
    right_key: &str,
    right_id: &SqlIdValue,
) -> Ordering {
    left_key
        .as_bytes()
        .cmp(right_key.as_bytes())
        .then_with(|| left_id.compare(right_id))
}

fn compare_row_to_target(
    row_key: &str,
    row_id: &SqlIdValue,
    target_key: &str,
    target_id: &str,
) -> Option<Ordering> {
    match row_key.as_bytes().cmp(target_key.as_bytes()) {
        Ordering::Less => Some(Ordering::Less),
        Ordering::Greater => Some(Ordering::Greater),
        Ordering::Equal => row_id.compare_to_text(target_id),
    }
}

struct ContextCandidate {
    key: String,
    id: SqlIdValue,
    message: Message,
}

fn before_accepts(
    candidates: &[ContextCandidate],
    key: &str,
    id: &SqlIdValue,
    limit: usize,
) -> bool {
    if limit == 0 {
        return false;
    }
    if candidates.len() < limit {
        return true;
    }
    candidates.last().is_some_and(|last| {
        compare_context_values(key, id, &last.key, &last.id) == Ordering::Greater
    })
}

fn after_accepts(
    candidates: &[ContextCandidate],
    key: &str,
    id: &SqlIdValue,
    limit: usize,
) -> bool {
    if limit == 0 {
        return false;
    }
    if candidates.len() < limit {
        return true;
    }
    candidates
        .last()
        .is_some_and(|last| compare_context_values(key, id, &last.key, &last.id) == Ordering::Less)
}

fn insert_before(
    candidates: &mut Vec<ContextCandidate>,
    candidate: ContextCandidate,
    limit: usize,
) {
    let position = candidates
        .iter()
        .position(|existing| {
            compare_context_values(&candidate.key, &candidate.id, &existing.key, &existing.id)
                == Ordering::Greater
        })
        .unwrap_or(candidates.len());
    candidates.insert(position, candidate);
    if candidates.len() > limit {
        candidates.pop();
    }
}

fn insert_after(candidates: &mut Vec<ContextCandidate>, candidate: ContextCandidate, limit: usize) {
    let position = candidates
        .iter()
        .position(|existing| {
            compare_context_values(&candidate.key, &candidate.id, &existing.key, &existing.id)
                == Ordering::Less
        })
        .unwrap_or(candidates.len());
    candidates.insert(position, candidate);
    if candidates.len() > limit {
        candidates.pop();
    }
}

struct ContextTargetState {
    context_index: usize,
    message: Message,
    key: String,
    id: String,
    before: Vec<ContextCandidate>,
    after: Vec<ContextCandidate>,
}

fn load_message_contexts(
    conn: &Connection,
    messages: &[Message],
    before: i64,
    after: i64,
) -> Result<Vec<Option<LoadedContext>>, String> {
    let mut contexts: Vec<Option<LoadedContext>> = (0..messages.len()).map(|_| None).collect();
    let mut states: Vec<ContextTargetState> = Vec::new();
    let mut targets_by_chat: HashMap<String, Vec<usize>> = HashMap::new();
    for (context_index, message) in messages.iter().enumerate() {
        if message.id.is_empty() {
            continue;
        }
        let loaded =
            load_message_context_target(conn, &message.id, Some(message.chat_jid.as_str()))?;
        let state_index = states.len();
        let chat_jid = loaded.message.chat_jid.clone();
        targets_by_chat
            .entry(chat_jid)
            .or_default()
            .push(state_index);
        states.push(ContextTargetState {
            context_index,
            id: loaded.message.id.clone(),
            message: loaded.message,
            key: loaded.key,
            before: Vec::new(),
            after: Vec::new(),
        });
    }

    if (before > 0 || after > 0) && !states.is_empty() {
        let mut chats: Vec<String> = targets_by_chat.keys().cloned().collect();
        chats.sort();
        let placeholders = vec!["?"; chats.len()].join(", ");
        let sql = format!("{MESSAGE_SELECT} WHERE messages.chat_jid IN ({placeholders})");
        let params: Vec<SqlValue> = chats.into_iter().map(SqlValue::Text).collect();
        let before_limit = before.max(0) as usize;
        let after_limit = after.max(0) as usize;
        let mut stmt = conn.prepare(&sql).map_err(db_err)?;
        let mut rows = stmt
            .query(params_from_iter(params.iter()))
            .map_err(db_err)?;
        while let Some(row) = rows.next().map_err(db_err)? {
            let row_key = match row.get_ref(0).ok() {
                Some(ValueRef::Text(bytes)) => std::str::from_utf8(bytes).ok().and_then(utc_key),
                _ => None,
            };
            let Some(row_key) = row_key else {
                continue;
            };
            let row_chat = row.get_ref(5).map(text_req).map_err(db_err)?;
            let Some(target_indices) = targets_by_chat.get(&row_chat) else {
                continue;
            };
            let row_id = SqlIdValue::from_ref(row.get_ref(6).map_err(db_err)?);
            let mut before_indices = Vec::new();
            let mut after_indices = Vec::new();
            for &state_index in target_indices {
                let state = &states[state_index];
                match compare_row_to_target(&row_key, &row_id, &state.key, &state.id) {
                    Some(Ordering::Less)
                        if before_accepts(&state.before, &row_key, &row_id, before_limit) =>
                    {
                        before_indices.push(state_index);
                    }
                    Some(Ordering::Greater)
                        if after_accepts(&state.after, &row_key, &row_id, after_limit) =>
                    {
                        after_indices.push(state_index);
                    }
                    _ => {}
                }
            }
            if before_indices.is_empty() && after_indices.is_empty() {
                continue;
            }
            let message = Message::from_row(row)?;
            for state_index in before_indices {
                let state = &mut states[state_index];
                insert_before(
                    &mut state.before,
                    ContextCandidate {
                        key: row_key.clone(),
                        id: row_id.clone(),
                        message: message.clone(),
                    },
                    before_limit,
                );
            }
            for state_index in after_indices {
                let state = &mut states[state_index];
                insert_after(
                    &mut state.after,
                    ContextCandidate {
                        key: row_key.clone(),
                        id: row_id.clone(),
                        message: message.clone(),
                    },
                    after_limit,
                );
            }
        }
    }

    for state in states {
        contexts[state.context_index] = Some(LoadedContext {
            message: state.message,
            before: state
                .before
                .into_iter()
                .map(|candidate| candidate.message)
                .collect(),
            after: state
                .after
                .into_iter()
                .map(|candidate| candidate.message)
                .collect(),
        });
    }
    Ok(contexts)
}

fn load_message_context(
    conn: &Connection,
    message_id: &str,
    before: i64,
    after: i64,
    chat_jid: Option<&str>,
) -> Result<LoadedContext, String> {
    let LoadedTarget {
        message: target,
        key: target_key,
    } = load_message_context_target(conn, message_id, chat_jid)?;
    let target_chat = target.chat_jid.clone();

    let before_sql = format!(
        "{MESSAGE_SELECT} WHERE messages.chat_jid = ? AND (whatsapp_utc_key(messages.timestamp) < ? OR (whatsapp_utc_key(messages.timestamp) = ? AND messages.id < ?)) ORDER BY whatsapp_utc_key(messages.timestamp) DESC, messages.id DESC LIMIT ?"
    );
    let before_params = vec![
        SqlValue::Text(target_chat.clone()),
        SqlValue::Text(target_key.clone()),
        SqlValue::Text(target_key.clone()),
        SqlValue::Text(target.id.clone()),
        SqlValue::Integer(before),
    ];
    let before_messages = if before > 0 {
        query_messages(conn, &before_sql, &before_params)?
    } else {
        Vec::new()
    };

    let after_sql = format!(
        "{MESSAGE_SELECT} WHERE messages.chat_jid = ? AND (whatsapp_utc_key(messages.timestamp) > ? OR (whatsapp_utc_key(messages.timestamp) = ? AND messages.id > ?)) ORDER BY whatsapp_utc_key(messages.timestamp) ASC, messages.id ASC LIMIT ?"
    );
    let after_params = vec![
        SqlValue::Text(target_chat),
        SqlValue::Text(target_key.clone()),
        SqlValue::Text(target_key),
        SqlValue::Text(target.id.clone()),
        SqlValue::Integer(after),
    ];
    let after_messages = if after > 0 {
        query_messages(conn, &after_sql, &after_params)?
    } else {
        Vec::new()
    };

    Ok(LoadedContext {
        message: target,
        before: before_messages,
        after: after_messages,
    })
}

fn arg_required_string(
    args: &Value,
    name: &str,
    min_chars: usize,
    max_chars: usize,
) -> Result<String, String> {
    let Some(value) = args.get(name) else {
        return Err(format!("Missing required argument: {name}"));
    };
    if value.is_null() {
        return Err(format!("Missing required argument: {name}"));
    }
    let Value::String(text) = value else {
        return Err(string_type_error(name));
    };
    check_str_len(name, text, min_chars, max_chars)?;
    Ok(text.clone())
}

fn arg_optional_string(
    args: &Value,
    name: &str,
    min_chars: usize,
    max_chars: usize,
) -> Result<Option<String>, String> {
    let Some(value) = args.get(name) else {
        return Ok(None);
    };
    if value.is_null() {
        return Ok(None);
    }
    let Value::String(text) = value else {
        return Err(string_type_error(name));
    };
    check_str_len(name, text, min_chars, max_chars)?;
    Ok(Some(text.clone()))
}

fn string_type_error(name: &str) -> String {
    if name == "query" {
        format!("query must be a string of at most {MAX_SEARCH} characters")
    } else {
        format!("{name} must be a string")
    }
}

fn check_str_len(name: &str, text: &str, min_chars: usize, max_chars: usize) -> Result<(), String> {
    let len = text.chars().count();
    if len < min_chars {
        return Err(format!("{name} must be at least {min_chars} characters"));
    }
    if len > max_chars {
        if name == "query" {
            return Err(format!(
                "query must be a string of at most {MAX_SEARCH} characters"
            ));
        }
        return Err(format!("{name} must be at most {max_chars} characters"));
    }
    Ok(())
}

fn arg_int(args: &Value, name: &str, default: i64, min: i64, max: i64) -> Result<i64, String> {
    let Some(value) = args.get(name) else {
        return Ok(default);
    };
    let parsed = match value {
        Value::Number(n) => n.as_i64(),
        _ => None,
    };
    match parsed {
        Some(v) if (min..=max).contains(&v) => Ok(v),
        _ => Err(format!("{name} must be an integer between {min} and {max}")),
    }
}

fn arg_bool(args: &Value, name: &str, default: bool) -> Result<bool, String> {
    let Some(value) = args.get(name) else {
        return Ok(default);
    };
    match value {
        Value::Bool(b) => Ok(*b),
        _ => Err(format!("{name} must be a boolean")),
    }
}

fn arg_message_type(args: &Value) -> Result<Option<String>, String> {
    let Some(value) = args.get("message_type") else {
        return Ok(None);
    };
    if value.is_null() {
        return Ok(None);
    }
    let Value::String(text) = value else {
        return Err(
            "message_type must be text, image, video, audio, document, or sticker".to_string(),
        );
    };
    match text.as_str() {
        "text" | "image" | "video" | "audio" | "document" | "sticker" => Ok(Some(text.clone())),
        _ => {
            Err("message_type must be text, image, video, audio, document, or sticker".to_string())
        }
    }
}

fn arg_sort_by(args: &Value) -> Result<String, String> {
    let Some(value) = args.get("sort_by") else {
        return Ok("last_active".to_string());
    };
    let Value::String(text) = value else {
        return Err("sort_by must be either 'last_active' or 'name'".to_string());
    };
    if text != "last_active" && text != "name" {
        return Err("sort_by must be either 'last_active' or 'name'".to_string());
    }
    Ok(text.clone())
}

fn validate_inputs(name: &str, args: &Value) -> Result<(), String> {
    match name {
        "search_contacts" => {
            arg_required_string(args, "query", 0, MAX_SEARCH)?;
        }
        "list_messages" => {
            arg_optional_string(args, "after", 1, 128)?;
            arg_optional_string(args, "before", 1, 128)?;
            arg_optional_string(args, "sender_phone_number", 1, 128)?;
            arg_optional_string(args, "chat_jid", 1, 128)?;
            arg_optional_string(args, "query", 0, MAX_SEARCH)?;
            arg_int(args, "limit", 20, 1, MAX_LIMIT)?;
            arg_int(args, "page", 0, 0, MAX_PAGE)?;
            arg_bool(args, "include_context", true)?;
            arg_int(args, "context_before", 1, 0, MAX_CONTEXT)?;
            arg_int(args, "context_after", 1, 0, MAX_CONTEXT)?;
            arg_message_type(args)?;
        }
        "list_chats" => {
            arg_optional_string(args, "query", 0, MAX_SEARCH)?;
            arg_int(args, "limit", 20, 1, MAX_LIMIT)?;
            arg_int(args, "page", 0, 0, MAX_PAGE)?;
            arg_bool(args, "include_last_message", true)?;
            arg_sort_by(args)?;
        }
        "get_chat" => {
            arg_required_string(args, "chat_jid", 1, 128)?;
            arg_bool(args, "include_last_message", true)?;
        }
        "get_direct_chat_by_contact" => {
            arg_required_string(args, "sender_phone_number", 1, 128)?;
        }
        "get_contact_chats" => {
            arg_required_string(args, "jid", 1, 128)?;
            arg_int(args, "limit", 20, 1, MAX_LIMIT)?;
            arg_int(args, "page", 0, 0, MAX_PAGE)?;
        }
        "get_last_interaction" => {
            arg_required_string(args, "jid", 1, 128)?;
        }
        "get_message_context" => {
            arg_required_string(args, "message_id", 1, 128)?;
            arg_int(args, "before", 5, 0, MAX_CONTEXT)?;
            arg_int(args, "after", 5, 0, MAX_CONTEXT)?;
            arg_optional_string(args, "chat_jid", 1, 128)?;
        }
        _ => return Err(format!("Unknown tool: {name}")),
    }
    Ok(())
}

fn search_contacts_impl(conn: &Connection, args: &Value) -> Result<Value, String> {
    let query = arg_required_string(args, "query", 0, MAX_SEARCH)?;
    let pattern = like_pattern(&query);
    let sql = "SELECT DISTINCT jid, name FROM chats WHERE (LOWER(name) LIKE LOWER(?) ESCAPE '\\' OR LOWER(jid) LIKE LOWER(?) ESCAPE '\\') AND jid NOT LIKE '%@g.us' ORDER BY name, jid LIMIT 50";
    let params = vec![SqlValue::Text(pattern.clone()), SqlValue::Text(pattern)];
    let mut stmt = conn.prepare(sql).map_err(db_err)?;
    let mut rows = stmt
        .query(params_from_iter(params.iter()))
        .map_err(db_err)?;
    let mut out = Vec::new();
    while let Some(row) = rows.next().map_err(db_err)? {
        let jid = text_req(row.get_ref(0).map_err(db_err)?);
        let name = text_opt(row.get_ref(1).map_err(db_err)?);
        let mut map = Map::new();
        map.insert("phone_number".to_string(), json!(phone_from_jid(&jid)));
        map.insert("name".to_string(), name.map_or(Value::Null, |v| json!(v)));
        map.insert("jid".to_string(), json!(jid));
        out.push(Value::Object(map));
    }
    Ok(Value::Array(out))
}

fn list_messages_impl(conn: &Connection, args: &Value) -> Result<Value, String> {
    let after = arg_optional_string(args, "after", 1, 128)?;
    let before = arg_optional_string(args, "before", 1, 128)?;
    let sender = arg_optional_string(args, "sender_phone_number", 1, 128)?;
    let chat_jid = arg_optional_string(args, "chat_jid", 1, 128)?;
    let query = arg_optional_string(args, "query", 0, MAX_SEARCH)?;
    let limit = arg_int(args, "limit", 20, 1, MAX_LIMIT)?;
    let page = arg_int(args, "page", 0, 0, MAX_PAGE)?;
    let include_context = arg_bool(args, "include_context", true)?;
    let context_before = arg_int(args, "context_before", 1, 0, MAX_CONTEXT)?;
    let context_after = arg_int(args, "context_after", 1, 0, MAX_CONTEXT)?;
    let message_type = arg_message_type(args)?;

    let type_info = match message_type.as_deref() {
        Some(mt) => Some(message_type_condition(mt)?),
        None => None,
    };

    let mut query_parts = vec![MESSAGE_SELECT.to_string()];
    let mut where_clauses = Vec::new();
    let mut params: Vec<SqlValue> = Vec::new();
    if let Some(after) = after.as_deref().filter(|s| !s.is_empty()) {
        where_clauses.push("whatsapp_utc_key(messages.timestamp) > ?".to_string());
        params.push(SqlValue::Text(parse_date_bound(after, "after")?));
    }
    if let Some(before) = before.as_deref().filter(|s| !s.is_empty()) {
        where_clauses.push("whatsapp_utc_key(messages.timestamp) < ?".to_string());
        params.push(SqlValue::Text(parse_date_bound(before, "before")?));
    }
    if let Some(sender) = sender.as_deref().filter(|s| !s.is_empty()) {
        let (cond, sender_params) = qualified_sender_condition("messages", sender);
        where_clauses.push(cond);
        params.extend(sender_params);
    }
    if let Some(chat) = chat_jid.as_deref().filter(|s| !s.is_empty()) {
        where_clauses.push("messages.chat_jid = ?".to_string());
        params.push(SqlValue::Text(chat.to_string()));
    }
    if let Some(q) = query.as_deref().filter(|s| !s.is_empty()) {
        where_clauses.push("LOWER(messages.content) LIKE LOWER(?) ESCAPE '\\'".to_string());
        params.push(SqlValue::Text(like_pattern(q)));
    }
    if let Some((cond, type_param)) = type_info {
        where_clauses.push(cond);
        if let Some(p) = type_param {
            params.push(p);
        }
    }
    if !where_clauses.is_empty() {
        query_parts.push(format!("WHERE {}", where_clauses.join(" AND ")));
    }
    let offset = page * limit;
    query_parts.push("ORDER BY whatsapp_utc_key(messages.timestamp) DESC, messages.id DESC, messages.chat_jid DESC".to_string());
    query_parts.push("LIMIT ? OFFSET ?".to_string());
    params.push(SqlValue::Integer(limit));
    params.push(SqlValue::Integer(offset));
    let sql = query_parts.join(" ");
    let messages = query_messages(conn, &sql, &params)?;

    if include_context && !messages.is_empty() {
        let contexts = load_message_contexts(conn, &messages, context_before, context_after)?;
        let mut expanded = Vec::new();
        for (message, context) in messages.into_iter().zip(contexts) {
            if let Some(context) = context {
                expanded.extend(context.before);
                expanded.push(context.message);
                expanded.extend(context.after);
            } else {
                expanded.push(message);
            }
        }
        Ok(json!(format_messages_list(conn, &expanded, true)?))
    } else {
        Ok(json!(format_messages_list(conn, &messages, true)?))
    }
}

fn list_chats_impl(conn: &Connection, args: &Value) -> Result<Value, String> {
    let query = arg_optional_string(args, "query", 0, MAX_SEARCH)?;
    let limit = arg_int(args, "limit", 20, 1, MAX_LIMIT)?;
    let page = arg_int(args, "page", 0, 0, MAX_PAGE)?;
    let include_last = arg_bool(args, "include_last_message", true)?;
    let sort_by = arg_sort_by(args)?;

    let mut query_parts = Vec::new();
    if include_last {
        query_parts.push(format!("{LATEST_CHAT_MESSAGES_CTE} {LATEST_CHAT_SELECT}"));
    } else {
        query_parts.push("SELECT c.jid, c.name, c.last_message_time AS last_message_time, NULL AS last_message, NULL AS last_sender, NULL AS last_is_from_me FROM chats c".to_string());
    }
    let mut params = Vec::new();
    if let Some(q) = query.as_deref().filter(|s| !s.is_empty()) {
        query_parts.push(
            "WHERE (LOWER(c.name) LIKE LOWER(?) ESCAPE '\\' OR c.jid LIKE ? ESCAPE '\\')"
                .to_string(),
        );
        let pattern = like_pattern(q);
        params.push(SqlValue::Text(pattern.clone()));
        params.push(SqlValue::Text(pattern));
    }
    let order = if sort_by == "last_active" {
        if include_last {
            "whatsapp_utc_key(COALESCE(m.timestamp, c.last_message_time)) DESC, c.jid ASC"
        } else {
            "whatsapp_utc_key(c.last_message_time) DESC, c.jid ASC"
        }
    } else {
        "c.name ASC, c.jid ASC"
    };
    query_parts.push(format!("ORDER BY {order}"));
    query_parts.push("LIMIT ? OFFSET ?".to_string());
    params.push(SqlValue::Integer(limit));
    params.push(SqlValue::Integer(page * limit));
    let chats = query_chats(conn, &query_parts.join(" "), &params)?;
    Ok(Value::Array(
        chats.into_iter().map(|c| c.to_json()).collect(),
    ))
}

fn get_chat_impl(conn: &Connection, args: &Value) -> Result<Value, String> {
    let chat_jid = arg_required_string(args, "chat_jid", 1, 128)?;
    let include_last = arg_bool(args, "include_last_message", true)?;
    let sql = if include_last {
        format!(
            "SELECT c.jid, c.name, COALESCE(m.timestamp, c.last_message_time) AS last_message_time, m.content AS last_message, m.sender AS last_sender, m.is_from_me AS last_is_from_me FROM chats c {LATEST_MESSAGE_JOIN} WHERE c.jid = ?"
        )
    } else {
        "SELECT c.jid, c.name, c.last_message_time, NULL, NULL, NULL FROM chats c WHERE c.jid = ?"
            .to_string()
    };
    let chats = query_chats(conn, &sql, &[SqlValue::Text(chat_jid)])?;
    Ok(chats
        .into_iter()
        .next()
        .map_or(Value::Null, |c| c.to_json()))
}

fn get_direct_chat_by_contact_impl(conn: &Connection, args: &Value) -> Result<Value, String> {
    let identifier = arg_required_string(args, "sender_phone_number", 1, 128)?;
    let Some(jid) = direct_jid(&identifier) else {
        return Ok(Value::Null);
    };
    let sql = format!(
        "SELECT c.jid, c.name, COALESCE(m.timestamp, c.last_message_time) AS last_message_time, m.content AS last_message, m.sender AS last_sender, m.is_from_me AS last_is_from_me FROM chats c {LATEST_MESSAGE_JOIN} WHERE c.jid = ? LIMIT 1"
    );
    let chats = query_chats(conn, &sql, &[SqlValue::Text(jid)])?;
    Ok(chats
        .into_iter()
        .next()
        .map_or(Value::Null, |c| c.to_json()))
}

fn get_contact_chats_impl(conn: &Connection, args: &Value) -> Result<Value, String> {
    let identifier = arg_required_string(args, "jid", 1, 128)?;
    let limit = arg_int(args, "limit", 20, 1, MAX_LIMIT)?;
    let page = arg_int(args, "page", 0, 0, MAX_PAGE)?;
    let Some(identity) = contact_identity(&identifier) else {
        return Ok(Value::Array(Vec::new()));
    };
    let legacy_user = if identity.kind == "pn" {
        identity.user.clone()
    } else {
        String::new()
    };
    let legacy_chat = if identity.kind == "pn" {
        identity.jid.clone()
    } else {
        String::new()
    };
    let sql = format!(
        "SELECT c.jid, c.name, COALESCE(m.timestamp, c.last_message_time) AS last_message_time, m.content AS last_message, m.sender AS last_sender, m.is_from_me AS last_is_from_me FROM chats c {LATEST_MESSAGE_JOIN} WHERE c.jid = ? OR (c.jid LIKE '%@g.us' AND EXISTS (SELECT 1 FROM messages gm WHERE gm.chat_jid = c.jid AND (gm.sender = ? OR (gm.sender = ? AND gm.chat_jid = ? AND gm.is_from_me = 0)))) ORDER BY whatsapp_utc_key(COALESCE(m.timestamp, c.last_message_time)) DESC, c.jid ASC LIMIT ? OFFSET ?"
    );
    let params = vec![
        SqlValue::Text(identity.jid.clone()),
        SqlValue::Text(identity.jid.clone()),
        SqlValue::Text(legacy_user),
        SqlValue::Text(legacy_chat),
        SqlValue::Integer(limit),
        SqlValue::Integer(page * limit),
    ];
    let chats = query_chats(conn, &sql, &params)?;
    Ok(Value::Array(
        chats.into_iter().map(|c| c.to_json()).collect(),
    ))
}

fn get_last_interaction_impl(conn: &Connection, args: &Value) -> Result<Value, String> {
    let identifier = arg_required_string(args, "jid", 1, 128)?;
    let Some(identity) = contact_identity(&identifier) else {
        return Ok(Value::Null);
    };
    let legacy_user = if identity.kind == "pn" {
        identity.user.clone()
    } else {
        String::new()
    };
    let legacy_chat = if identity.kind == "pn" {
        identity.jid.clone()
    } else {
        String::new()
    };
    let sql = "SELECT m.timestamp, m.sender, c.name, m.content, m.is_from_me, c.jid, m.id, m.media_type FROM messages m JOIN chats c ON m.chat_jid = c.jid WHERE c.jid = ? OR (c.jid LIKE '%@g.us' AND (m.sender = ? OR (m.sender = ? AND m.chat_jid = ? AND m.is_from_me = 0))) ORDER BY whatsapp_utc_key(m.timestamp) DESC, m.id DESC, m.chat_jid DESC LIMIT 1";
    let params = vec![
        SqlValue::Text(identity.jid.clone()),
        SqlValue::Text(identity.jid),
        SqlValue::Text(legacy_user),
        SqlValue::Text(legacy_chat),
    ];
    let messages = query_messages(conn, sql, &params)?;
    match messages.into_iter().next() {
        Some(message) => Ok(json!(format_message(conn, &message, true)?)),
        None => Ok(Value::Null),
    }
}

fn get_message_context_impl(conn: &Connection, args: &Value) -> Result<Value, String> {
    let message_id = arg_required_string(args, "message_id", 1, 128)?;
    let before = arg_int(args, "before", 5, 0, MAX_CONTEXT)?;
    let after = arg_int(args, "after", 5, 0, MAX_CONTEXT)?;
    let chat_jid = arg_optional_string(args, "chat_jid", 1, 128)?;
    let context = load_message_context(conn, &message_id, before, after, chat_jid.as_deref())?;
    Ok(json!({
        "message": context.message.to_json(),
        "before": context.before.iter().map(|m| m.to_json()).collect::<Vec<_>>(),
        "after": context.after.iter().map(|m| m.to_json()).collect::<Vec<_>>()
    }))
}

fn dispatch(conn: &Connection, name: &str, args: &Value) -> Result<Value, String> {
    match name {
        "search_contacts" => search_contacts_impl(conn, args),
        "list_messages" => list_messages_impl(conn, args),
        "list_chats" => list_chats_impl(conn, args),
        "get_chat" => get_chat_impl(conn, args),
        "get_direct_chat_by_contact" => get_direct_chat_by_contact_impl(conn, args),
        "get_contact_chats" => get_contact_chats_impl(conn, args),
        "get_last_interaction" => get_last_interaction_impl(conn, args),
        "get_message_context" => get_message_context_impl(conn, args),
        _ => Err(format!("Unknown tool: {name}")),
    }
}

fn register_udf(conn: &Connection) -> Result<(), String> {
    conn.create_scalar_function(
        "whatsapp_utc_key",
        1,
        FunctionFlags::SQLITE_UTF8 | FunctionFlags::SQLITE_DETERMINISTIC,
        |ctx| {
            let result = match ctx.get_raw(0) {
                ValueRef::Text(bytes) => std::str::from_utf8(bytes).ok().and_then(utc_key),
                _ => None,
            };
            Ok(result)
        },
    )
    .map_err(db_err)
}

pub fn open_db() -> Result<Connection, String> {
    let data_dir = std::env::var_os("WHATSAPP_MCP_DATA_DIR")
        .ok_or_else(|| "WHATSAPP_MCP_DATA_DIR must be absolute".to_string())?;
    let dir_path = Path::new(&data_dir);
    if !dir_path.is_absolute() {
        return Err("WHATSAPP_MCP_DATA_DIR must be absolute".to_string());
    }
    let db_path = dir_path.join("messages.db");
    let mut conn =
        Connection::open_with_flags(&db_path, OpenFlags::SQLITE_OPEN_READ_ONLY).map_err(db_err)?;
    conn.busy_timeout(Duration::from_millis(5000))
        .map_err(db_err)?;
    conn.execute_batch("PRAGMA query_only = ON;")
        .map_err(db_err)?;
    set_query_deadline();
    conn.progress_handler(1000, Some(deadline_expired))
        .map_err(db_err)?;
    register_udf(&conn)?;
    Ok(conn)
}

pub fn call_with_db(conn: &Connection, name: &str, args: &Value) -> Result<Value, String> {
    set_query_deadline();
    validate_inputs(name, args)?;
    register_udf(conn)?;
    dispatch(conn, name, args)
}

pub fn call(name: &str, args: &Value) -> Result<Value, String> {
    validate_inputs(name, args)?;
    let conn = open_db()?;
    call_with_db(&conn, name, args)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn test_conn() -> Connection {
        let conn = Connection::open_in_memory().unwrap();
        conn.execute_batch(
            "CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TEXT);
             CREATE TABLE messages (timestamp TEXT, sender TEXT, content TEXT, is_from_me INTEGER, chat_jid TEXT, id TEXT, media_type TEXT);",
        )
        .unwrap();
        register_udf(&conn).unwrap();
        conn
    }

    #[test]
    fn utc_key_parity_and_bounds() {
        assert_eq!(
            utc_key("2025-W01").as_deref(),
            Some("2024-12-30T00:00:00.000000000Z")
        );
        assert_eq!(
            utc_key("2025-W01-2").as_deref(),
            Some("2024-12-31T00:00:00.000000000Z")
        );
        assert_eq!(
            utc_key("2025W012").as_deref(),
            Some("2024-12-31T00:00:00.000000000Z")
        );
        assert_eq!(
            utc_key("2025-01-01T12:34:56.1234567890Z").as_deref(),
            Some("2025-01-01T12:34:56.123456789Z")
        );
        assert_eq!(utc_key("2025-01-01T00:00:00.1234567891Z"), None);
        assert_eq!(
            utc_key("2025-01-01T00:00:00-05:30").as_deref(),
            Some("2025-01-01T05:30:00.000000000Z")
        );
        assert_eq!(
            utc_key("2025-01-01_12:34:56Z").as_deref(),
            Some("2025-01-01T12:34:56.000000000Z")
        );
        assert_eq!(utc_key("0001-01-01T00:00:00+01:00"), None);
        assert_eq!(utc_key("9999-12-31T23:59:59-01:00"), None);
        assert_eq!(utc_key("2025-02-29T00:00:00Z"), None);
        assert_eq!(utc_key("2025-01-01T24:00:00Z"), None);
    }

    #[test]
    fn synthetic_reads_parity() {
        let conn = test_conn();
        conn.execute_batch(
            "INSERT INTO chats VALUES ('123@s.whatsapp.net','Alice','2025-01-01T00:00:00Z');
             INSERT INTO chats VALUES ('group@g.us','Team',NULL);
             INSERT INTO chats VALUES ('123@lid','Lid Name',NULL);
             INSERT INTO messages VALUES ('2025-01-02T03:04:05.123456789Z','123@s.whatsapp.net','hello 100%_x',0,'123@s.whatsapp.net','m3',NULL);
             INSERT INTO messages VALUES ('2025-01-01T00:00:00Z','me@s.whatsapp.net','earlier',1,'123@s.whatsapp.net','m2','image');
             INSERT INTO messages VALUES ('2024-12-31T23:59:59Z','123','group mention',0,'group@g.us','m4','text');
             INSERT INTO messages VALUES ('2025-01-01T00:00:00Z','123','in lid',0,'123@lid','m5',NULL);",
        )
        .unwrap();
        let contacts = call_with_db(&conn, "search_contacts", &json!({"query":"123"})).unwrap();
        assert_eq!(contacts[0]["jid"], "123@s.whatsapp.net");
        assert_eq!(contacts[0]["phone_number"], "123");
        let chats =
            call_with_db(&conn, "list_chats", &json!({"include_last_message":true})).unwrap();
        assert_eq!(chats.as_array().unwrap().len(), 3);
        assert_eq!(chats[0]["last_message"], "hello 100%_x");
        let one = call_with_db(
            &conn,
            "get_chat",
            &json!({"chat_jid":"123@s.whatsapp.net","include_last_message":false}),
        )
        .unwrap();
        assert_eq!(one["last_message"], Value::Null);
        let lp = call_with_db(&conn, "list_messages", &json!({"chat_jid":"123@s.whatsapp.net","limit":1,"include_context":true,"context_before":1,"context_after":0})).unwrap();
        let text = lp.as_str().unwrap();
        assert!(text.contains("Chat: Alice"));
        assert!(text.contains("From: Alice: hello 100%_x"));
        assert!(
            text.contains(
                "From: Me: [image - Message ID: m2 - Chat JID: 123@s.whatsapp.net] earlier"
            )
        );
        let found = call_with_db(&conn, "list_messages", &json!({"query":"100%_","sender_phone_number":"123","chat_jid":"123@s.whatsapp.net","include_context":false})).unwrap();
        assert!(found.as_str().unwrap().contains("hello 100%_x"));
        let ambiguous = call_with_db(
            &conn,
            "list_messages",
            &json!({"sender_phone_number":"123","chat_jid":"123@lid","include_context":false}),
        )
        .unwrap();
        assert_eq!(ambiguous.as_str().unwrap(), "No messages to display.");
        let ctx = call_with_db(
            &conn,
            "get_message_context",
            &json!({"message_id":"m2","before":1,"after":1}),
        )
        .unwrap();
        assert_eq!(ctx["message"]["id"], "m2");
        assert_eq!(ctx["after"][0]["id"], "m3");
        assert_eq!(ctx["before"], json!([]));
        let last = call_with_db(&conn, "get_last_interaction", &json!({"jid":"123@g.us"})).unwrap();
        assert!(last.is_null());
        let direct = call_with_db(
            &conn,
            "get_direct_chat_by_contact",
            &json!({"sender_phone_number":"123"}),
        )
        .unwrap();
        assert_eq!(direct["jid"], "123@s.whatsapp.net");
        assert!(call_with_db(&conn, "list_messages", &json!({"limit":51})).is_err());
        assert!(call_with_db(&conn, "list_messages", &json!({"message_type":"IMAGE"})).is_err());
        assert!(
            call_with_db(
                &conn,
                "get_message_context",
                &json!({"message_id":"m3","chat_jid":"123@lid"})
            )
            .is_err()
        );
    }
}
