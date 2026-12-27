use std::collections::BTreeMap;

use base64::Engine as _;
use base64::engine::general_purpose::{STANDARD, URL_SAFE};
use rusqlite::functions::FunctionFlags;
use rusqlite::types::{Value as SqlValue, ValueRef};
use rusqlite::{Connection, Row};
use serde::{Deserialize, Deserializer, Serialize};
use serde_json::{Map, Value as JsonValue, json};
use sha2::{Digest, Sha256};

const MAX_CURSOR: usize = 4096;
const MAX_ID: usize = 128;
const MAX_LIMIT: i64 = 50;
const DEFAULT_LIMIT: i64 = 20;
const CURSOR_VERSION: i64 = 1;
const INVALID_CURSOR: &str = "Invalid message cursor";
const CURSOR_MISMATCH: &str = "Message cursor does not match request";
const DB_ERROR: &str = "Message database read failed";
const UNREAD_TABLE: &str = "chat_read_state_v1";
const MAX_UNREAD_COUNT: i64 = 2_147_483_647;
const MAX_UNIX_SECONDS: i64 = i64::MAX;

const PAGE_VALIDITY: [&str; 6] = [
    "typeof(messages.id) = 'text'",
    "length(messages.id) BETWEEN 1 AND 128",
    "instr(messages.id, char(0)) = 0",
    "typeof(messages.chat_jid) = 'text'",
    "length(messages.chat_jid) BETWEEN 1 AND 128",
    "instr(messages.chat_jid, char(0)) = 0",
];

#[derive(Debug, Serialize)]
struct MessageRecord {
    id: String,
    chat_jid: String,
    sender: String,
    text: String,
    timestamp: String,
    from_me: bool,
    media_type: String,
}

#[derive(Debug, Serialize)]
struct UnreadChat {
    chat_jid: String,
    unread_count: Option<i64>,
    marked_unread: Option<bool>,
    conversation_ts: i64,
    observed_at: i64,
}

#[derive(Debug)]
struct MaybeString(Option<String>);

impl<'de> Deserialize<'de> for MaybeString {
    fn deserialize<D>(deserializer: D) -> Result<Self, D::Error>
    where
        D: Deserializer<'de>,
    {
        Option::<String>::deserialize(deserializer).map(MaybeString)
    }
}

#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
struct RawCursor {
    v: i64,
    d: String,
    c: MaybeString,
    a: MaybeString,
    k: String,
    i: String,
    j: String,
}

#[derive(Debug)]
enum ParsedRequest {
    ListMessagesPage {
        chat_jid: Option<String>,
        input_cursor: Option<String>,
        cursor: Option<(String, String, String)>,
        limit: usize,
    },
    GetMessagesSince {
        after_key: String,
        chat_jid: Option<String>,
        input_cursor: Option<String>,
        cursor: Option<(String, String, String)>,
        limit: usize,
    },
    GetMessageById {
        chat_jid: String,
        message_id: String,
    },
    ListUnreadChats {
        limit: usize,
    },
}

pub fn call(name: &str, args: &JsonValue) -> Result<JsonValue, String> {
    let request = parse_request(name, args)?;
    let conn = crate::reads::open_db()?;
    execute_request(&conn, request)
}

pub fn call_with_db(conn: &Connection, name: &str, args: &JsonValue) -> Result<JsonValue, String> {
    let request = parse_request(name, args)?;
    if !matches!(request, ParsedRequest::ListUnreadChats { .. }) {
        register_utc_key(conn).map_err(|_| DB_ERROR.to_string())?;
    }
    execute_request(conn, request)
}

fn parse_request(name: &str, args: &JsonValue) -> Result<ParsedRequest, String> {
    let obj = args
        .as_object()
        .ok_or_else(|| "Arguments must be an object".to_string())?;
    match name {
        "list_messages_page" => {
            let limit = parse_limit(obj)?;
            let chat_jid = optional_string_field(obj, "chat_jid")?;
            if let Some(ref value) = chat_jid {
                validate_identifier("chat_jid", value)?;
            }
            let input_cursor = optional_string_field(obj, "cursor")?;
            let cursor = match input_cursor.as_deref() {
                Some(value) => Some(decode_cursor(value, "desc", chat_jid.as_deref(), None)?),
                None => None,
            };
            Ok(ParsedRequest::ListMessagesPage {
                chat_jid,
                input_cursor,
                cursor,
                limit,
            })
        }
        "get_messages_since" => {
            let limit = parse_limit(obj)?;
            let chat_jid = optional_string_field(obj, "chat_jid")?;
            if let Some(ref value) = chat_jid {
                validate_identifier("chat_jid", value)?;
            }
            let after = required_string_field(obj, "after")?;
            let after_len = char_count(&after);
            if !(1..=MAX_ID).contains(&after_len) {
                return Err(format!(
                    "after must be a string between 1 and {MAX_ID} characters"
                ));
            }
            let after_key = crate::reads::utc_key(&after)
                .ok_or_else(|| "Invalid ISO-8601 date for 'after'".to_string())?;
            let input_cursor = optional_string_field(obj, "cursor")?;
            let cursor = match input_cursor.as_deref() {
                Some(value) => Some(decode_cursor(
                    value,
                    "asc",
                    chat_jid.as_deref(),
                    Some(&after_key),
                )?),
                None => None,
            };
            Ok(ParsedRequest::GetMessagesSince {
                after_key,
                chat_jid,
                input_cursor,
                cursor,
                limit,
            })
        }
        "get_message_by_id" => {
            let chat_jid = required_string_field(obj, "chat_jid")?;
            validate_identifier("chat_jid", &chat_jid)?;
            let message_id = required_string_field(obj, "message_id")?;
            validate_identifier("message_id", &message_id)?;
            Ok(ParsedRequest::GetMessageById {
                chat_jid,
                message_id,
            })
        }
        "list_unread_chats" => {
            let limit = parse_limit(obj)?;
            Ok(ParsedRequest::ListUnreadChats { limit })
        }
        _ => Err("Unknown tool".to_string()),
    }
}

fn execute_request(conn: &Connection, request: ParsedRequest) -> Result<JsonValue, String> {
    match request {
        ParsedRequest::ListMessagesPage {
            chat_jid,
            input_cursor,
            cursor,
            limit,
        } => execute_page(
            conn,
            "desc",
            chat_jid.as_deref(),
            None,
            cursor.as_ref(),
            input_cursor.as_deref(),
            limit,
        ),
        ParsedRequest::GetMessagesSince {
            after_key,
            chat_jid,
            input_cursor,
            cursor,
            limit,
        } => execute_page(
            conn,
            "asc",
            chat_jid.as_deref(),
            Some(&after_key),
            cursor.as_ref(),
            input_cursor.as_deref(),
            limit,
        ),
        ParsedRequest::GetMessageById {
            chat_jid,
            message_id,
        } => execute_message_by_id(conn, &chat_jid, &message_id),
        ParsedRequest::ListUnreadChats { limit } => execute_unread_chats(conn, limit),
    }
}

fn char_count(value: &str) -> usize {
    value.chars().count()
}

fn parse_limit(obj: &Map<String, JsonValue>) -> Result<usize, String> {
    match obj.get("limit") {
        None => Ok(DEFAULT_LIMIT as usize),
        Some(JsonValue::Number(number)) => {
            let value = number
                .as_i64()
                .filter(|value| (1..=MAX_LIMIT).contains(value))
                .ok_or_else(|| format!("limit must be an integer between 1 and {MAX_LIMIT}"))?;
            Ok(value as usize)
        }
        Some(_) => Err(format!(
            "limit must be an integer between 1 and {MAX_LIMIT}"
        )),
    }
}

fn optional_string_field(
    obj: &Map<String, JsonValue>,
    name: &str,
) -> Result<Option<String>, String> {
    match obj.get(name) {
        None | Some(JsonValue::Null) => Ok(None),
        Some(JsonValue::String(value)) => Ok(Some(value.clone())),
        Some(_) => Err(format!("{name} must be a string")),
    }
}

fn required_string_field(obj: &Map<String, JsonValue>, name: &str) -> Result<String, String> {
    match obj.get(name) {
        None => Err(format!("{name} is required")),
        Some(JsonValue::String(value)) => Ok(value.clone()),
        Some(_) => Err(format!("{name} must be a string")),
    }
}

fn validate_identifier(name: &str, value: &str) -> Result<(), String> {
    let len = char_count(value);
    if !(1..=MAX_ID).contains(&len) {
        return Err(format!(
            "{name} must be a string between 1 and {MAX_ID} characters"
        ));
    }
    Ok(())
}

fn is_utc_key(value: &str) -> bool {
    let bytes = value.as_bytes();
    if bytes.len() != 30 {
        return false;
    }
    for (index, byte) in bytes.iter().enumerate() {
        match index {
            4 | 7 => {
                if *byte != b'-' {
                    return false;
                }
            }
            10 => {
                if *byte != b'T' {
                    return false;
                }
            }
            13 | 16 => {
                if *byte != b':' {
                    return false;
                }
            }
            19 => {
                if *byte != b'.' {
                    return false;
                }
            }
            29 => {
                if *byte != b'Z' {
                    return false;
                }
            }
            _ => {
                if !byte.is_ascii_digit() {
                    return false;
                }
            }
        }
    }
    true
}

fn constant_time_eq(left: &[u8], right: &[u8]) -> bool {
    if left.len() != right.len() {
        return false;
    }
    let mut diff = 0u8;
    for (a, b) in left.iter().zip(right) {
        diff |= a ^ b;
    }
    diff == 0
}

fn encode_cursor(
    direction: &str,
    chat_jid: Option<&str>,
    after_key: Option<&str>,
    key: &str,
    message_id: &str,
    record_chat_jid: &str,
) -> Result<String, String> {
    if !matches!(direction, "asc" | "desc")
        || !is_utc_key(key)
        || !(1..=MAX_ID).contains(&char_count(message_id))
        || !(1..=MAX_ID).contains(&char_count(record_chat_jid))
        || chat_jid.is_some_and(|value| !(1..=MAX_ID).contains(&char_count(value)))
        || after_key.is_some_and(|value| !is_utc_key(value))
    {
        return Err(INVALID_CURSOR.to_string());
    }
    let mut payload_obj: BTreeMap<&str, JsonValue> = BTreeMap::new();
    payload_obj.insert("v", JsonValue::from(CURSOR_VERSION));
    payload_obj.insert("d", JsonValue::String(direction.to_string()));
    payload_obj.insert(
        "c",
        chat_jid
            .map(|value| JsonValue::String(value.to_string()))
            .unwrap_or(JsonValue::Null),
    );
    payload_obj.insert(
        "a",
        after_key
            .map(|value| JsonValue::String(value.to_string()))
            .unwrap_or(JsonValue::Null),
    );
    payload_obj.insert("k", JsonValue::String(key.to_string()));
    payload_obj.insert("i", JsonValue::String(message_id.to_string()));
    payload_obj.insert("j", JsonValue::String(record_chat_jid.to_string()));
    let payload = serde_json::to_vec(&payload_obj).map_err(|_| INVALID_CURSOR.to_string())?;
    let payload_len = u16::try_from(payload.len()).map_err(|_| INVALID_CURSOR.to_string())?;
    let mut raw = Vec::with_capacity(2 + payload.len() + 32);
    raw.extend_from_slice(&payload_len.to_be_bytes());
    raw.extend_from_slice(&payload);
    raw.extend_from_slice(&Sha256::digest(&payload));
    let cursor = URL_SAFE.encode(raw);
    if !(1..=MAX_CURSOR).contains(&char_count(&cursor)) {
        return Err(INVALID_CURSOR.to_string());
    }
    Ok(cursor)
}

fn decode_cursor(
    cursor: &str,
    direction: &str,
    chat_jid: Option<&str>,
    after_key: Option<&str>,
) -> Result<(String, String, String), String> {
    if !(1..=MAX_CURSOR).contains(&char_count(cursor)) || !cursor.is_ascii() {
        return Err(INVALID_CURSOR.to_string());
    }
    let raw = URL_SAFE
        .decode(cursor)
        .or_else(|_| STANDARD.decode(cursor))
        .map_err(|_| INVALID_CURSOR.to_string())?;
    if raw.len() < 2 + 32 {
        return Err(INVALID_CURSOR.to_string());
    }
    let payload_len = u16::from_be_bytes([raw[0], raw[1]]) as usize;
    if payload_len == 0 || raw.len() != 2 + payload_len + 32 {
        return Err(INVALID_CURSOR.to_string());
    }
    let payload = &raw[2..2 + payload_len];
    let digest = &raw[2 + payload_len..];
    if !constant_time_eq(&Sha256::digest(payload), digest) {
        return Err(INVALID_CURSOR.to_string());
    }
    let payload_text = std::str::from_utf8(payload).map_err(|_| INVALID_CURSOR.to_string())?;
    let decoded: RawCursor =
        serde_json::from_str(payload_text).map_err(|_| INVALID_CURSOR.to_string())?;
    if decoded.v != CURSOR_VERSION {
        return Err(INVALID_CURSOR.to_string());
    }
    let cursor_chat = decoded.c.0;
    let cursor_after = decoded.a.0;
    if decoded.d != direction
        || cursor_chat != chat_jid.map(str::to_owned)
        || cursor_after != after_key.map(str::to_owned)
    {
        return Err(CURSOR_MISMATCH.to_string());
    }
    if !is_utc_key(&decoded.k)
        || cursor_after
            .as_deref()
            .is_some_and(|value| !is_utc_key(value))
        || cursor_chat
            .as_deref()
            .is_some_and(|value| !(1..=MAX_ID).contains(&char_count(value)))
        || !(1..=MAX_ID).contains(&char_count(&decoded.i))
        || !(1..=MAX_ID).contains(&char_count(&decoded.j))
    {
        return Err(INVALID_CURSOR.to_string());
    }
    Ok((decoded.k, decoded.i, decoded.j))
}

fn register_utc_key(conn: &Connection) -> rusqlite::Result<()> {
    conn.create_scalar_function(
        "whatsapp_utc_key",
        1,
        FunctionFlags::SQLITE_UTF8 | FunctionFlags::SQLITE_DETERMINISTIC,
        |ctx| {
            let key = match ctx.get_raw(0) {
                ValueRef::Text(bytes) => std::str::from_utf8(bytes)
                    .ok()
                    .and_then(crate::reads::utc_key),
                _ => None,
            };
            Ok(key)
        },
    )
}

fn strict_text_value(value: ValueRef<'_>) -> Option<String> {
    match value {
        ValueRef::Text(bytes) => std::str::from_utf8(bytes).ok().map(str::to_owned),
        _ => None,
    }
}

fn format_real(value: f64) -> String {
    if !value.is_finite() {
        return value.to_string();
    }
    let rendered = value.to_string();
    if rendered.contains('.') || rendered.contains('e') || rendered.contains('E') {
        rendered
    } else {
        format!("{rendered}.0")
    }
}

fn loose_text_value(value: ValueRef<'_>) -> String {
    match value {
        ValueRef::Null => String::new(),
        ValueRef::Text(bytes) | ValueRef::Blob(bytes) => {
            String::from_utf8_lossy(bytes).into_owned()
        }
        ValueRef::Integer(value) => value.to_string(),
        ValueRef::Real(value) => format_real(value),
    }
}

fn bool_value(value: ValueRef<'_>) -> bool {
    match value {
        ValueRef::Text(bytes) => {
            let text = String::from_utf8_lossy(bytes).trim().to_lowercase();
            matches!(text.as_str(), "1" | "true" | "t" | "yes")
        }
        ValueRef::Null => false,
        ValueRef::Integer(value) => value != 0,
        ValueRef::Real(value) => value != 0.0,
        ValueRef::Blob(bytes) => !bytes.is_empty(),
    }
}

fn valid_message_id(value: &str) -> bool {
    let len = char_count(value);
    (1..=MAX_ID).contains(&len) && !value.contains('\0')
}

fn row_to_record(row: &Row<'_>) -> rusqlite::Result<Option<MessageRecord>> {
    let id = match strict_text_value(row.get_ref(0)?) {
        Some(value) => value,
        None => return Ok(None),
    };
    let chat_jid = match strict_text_value(row.get_ref(1)?) {
        Some(value) => value,
        None => return Ok(None),
    };
    let sender = loose_text_value(row.get_ref(2)?);
    let text = loose_text_value(row.get_ref(3)?);
    let timestamp = match strict_text_value(row.get_ref(4)?) {
        Some(value) => value,
        None => return Ok(None),
    };
    let from_me = bool_value(row.get_ref(5)?);
    let media_type = loose_text_value(row.get_ref(6)?);
    if !valid_message_id(&id) || !valid_message_id(&chat_jid) || !is_utc_key(&timestamp) {
        return Ok(None);
    }
    Ok(Some(MessageRecord {
        id,
        chat_jid,
        sender,
        text,
        timestamp,
        from_me,
        media_type,
    }))
}

fn execute_page(
    conn: &Connection,
    direction: &str,
    chat_jid: Option<&str>,
    after_key: Option<&str>,
    cursor: Option<&(String, String, String)>,
    input_cursor: Option<&str>,
    limit: usize,
) -> Result<JsonValue, String> {
    let (operator, order) = match direction {
        "asc" => (">", "ASC"),
        "desc" => ("<", "DESC"),
        _ => return Err("Invalid page direction".to_string()),
    };
    let mut conditions: Vec<String> = Vec::new();
    let mut params: Vec<SqlValue> = Vec::new();
    if let Some(chat_jid) = chat_jid {
        conditions.push("messages.chat_jid = ?".to_string());
        params.push(SqlValue::Text(chat_jid.to_string()));
    }
    conditions.extend(PAGE_VALIDITY.iter().map(|value| (*value).to_string()));
    conditions.push("whatsapp_utc_key(messages.timestamp) IS NOT NULL".to_string());
    if let Some(after_key) = after_key {
        conditions.push("whatsapp_utc_key(messages.timestamp) > ?".to_string());
        params.push(SqlValue::Text(after_key.to_string()));
    }
    if let Some((key, message_id, record_chat_jid)) = cursor {
        conditions.push(format!(
            "(whatsapp_utc_key(messages.timestamp), messages.id, \
             messages.chat_jid) {operator} (?, ?, ?)"
        ));
        params.push(SqlValue::Text(key.clone()));
        params.push(SqlValue::Text(message_id.clone()));
        params.push(SqlValue::Text(record_chat_jid.clone()));
    }
    let sql = format!(
        "SELECT messages.id, messages.chat_jid, messages.sender, \
         messages.content, whatsapp_utc_key(messages.timestamp), \
         messages.is_from_me, messages.media_type FROM messages WHERE {} \
         ORDER BY whatsapp_utc_key(messages.timestamp) {order}, \
         messages.id {order}, messages.chat_jid {order} LIMIT ?",
        conditions.join(" AND ")
    );
    params.push(SqlValue::Integer(limit as i64 + 1));
    let mut stmt = conn.prepare(&sql).map_err(|_| DB_ERROR.to_string())?;
    let mut rows = stmt
        .query(rusqlite::params_from_iter(params.iter()))
        .map_err(|_| DB_ERROR.to_string())?;
    let mut records: Vec<MessageRecord> = Vec::new();
    while let Some(row) = rows.next().map_err(|_| DB_ERROR.to_string())? {
        if let Some(record) = row_to_record(row).map_err(|_| DB_ERROR.to_string())? {
            records.push(record);
        }
    }
    let has_more = records.len() > limit;
    let emitted: Vec<MessageRecord> = records.into_iter().take(limit).collect();
    let next_cursor = match emitted.last() {
        Some(last) => Some(encode_cursor(
            direction,
            chat_jid,
            after_key,
            &last.timestamp,
            &last.id,
            &last.chat_jid,
        )?),
        None => input_cursor.map(str::to_owned),
    };
    Ok(json!({
        "messages": emitted,
        "next_cursor": next_cursor,
        "has_more": has_more,
    }))
}

fn execute_message_by_id(
    conn: &Connection,
    chat_jid: &str,
    message_id: &str,
) -> Result<JsonValue, String> {
    let sql = "SELECT messages.id, messages.chat_jid, messages.sender, \
               messages.content, whatsapp_utc_key(messages.timestamp), \
               messages.is_from_me, messages.media_type FROM messages \
               WHERE typeof(messages.id) = 'text' \
               AND length(messages.id) BETWEEN 1 AND 128 \
               AND typeof(messages.chat_jid) = 'text' \
               AND length(messages.chat_jid) BETWEEN 1 AND 128 \
               AND instr(messages.id, char(0)) = 0 \
               AND instr(messages.chat_jid, char(0)) = 0 \
               AND messages.chat_jid = ? AND messages.id = ? \
               AND whatsapp_utc_key(messages.timestamp) IS NOT NULL LIMIT 1";
    let params = [
        SqlValue::Text(chat_jid.to_string()),
        SqlValue::Text(message_id.to_string()),
    ];
    let mut stmt = conn.prepare(sql).map_err(|_| DB_ERROR.to_string())?;
    let mut rows = stmt
        .query(rusqlite::params_from_iter(params.iter()))
        .map_err(|_| DB_ERROR.to_string())?;
    let record = match rows.next().map_err(|_| DB_ERROR.to_string())? {
        Some(row) => row_to_record(row).map_err(|_| DB_ERROR.to_string())?,
        None => None,
    };
    match record {
        Some(record) => serde_json::to_value(record).map_err(|_| DB_ERROR.to_string()),
        None => Ok(JsonValue::Null),
    }
}

fn valid_unread_chat_jid(value: &str) -> bool {
    let len = char_count(value);
    (1..=MAX_ID).contains(&len)
        && value
            .chars()
            .all(|character| (character as u32) >= 32 && (character as u32) != 127)
}

fn row_to_unread(row: &Row<'_>) -> rusqlite::Result<Option<UnreadChat>> {
    let chat_jid = match strict_text_value(row.get_ref(0)?) {
        Some(value) => value,
        None => return Ok(None),
    };
    if !valid_unread_chat_jid(&chat_jid) {
        return Ok(None);
    }
    let unread_count = match row.get_ref(1)? {
        ValueRef::Null => None,
        ValueRef::Integer(value) if (0..=MAX_UNREAD_COUNT).contains(&value) => Some(value),
        _ => return Ok(None),
    };
    let marked_unread = match row.get_ref(2)? {
        ValueRef::Null => None,
        ValueRef::Integer(0) => Some(false),
        ValueRef::Integer(1) => Some(true),
        _ => return Ok(None),
    };
    if unread_count.is_none() && marked_unread.is_none() {
        return Ok(None);
    }
    let conversation_ts = match row.get_ref(3)? {
        ValueRef::Integer(value) if (1..=MAX_UNIX_SECONDS).contains(&value) => value,
        _ => return Ok(None),
    };
    let observed_at = match row.get_ref(4)? {
        ValueRef::Integer(value) if (1..=MAX_UNIX_SECONDS).contains(&value) => value,
        _ => return Ok(None),
    };
    Ok(Some(UnreadChat {
        chat_jid,
        unread_count,
        marked_unread,
        conversation_ts,
        observed_at,
    }))
}

fn execute_unread_chats(conn: &Connection, limit: usize) -> Result<JsonValue, String> {
    let has_table: i64 = conn
        .query_row(
            "SELECT EXISTS(SELECT 1 FROM sqlite_master \
             WHERE type = 'table' AND name = ?1)",
            rusqlite::params![UNREAD_TABLE],
            |row| row.get(0),
        )
        .map_err(|_| DB_ERROR.to_string())?;
    if has_table == 0 {
        return Ok(json!({
            "available": false,
            "source": "history_sync",
            "chats": [],
        }));
    }
    let sql = "SELECT chat_jid, unread_count, marked_unread, conversation_ts, \
               observed_at FROM chat_read_state_v1 WHERE \
               typeof(chat_jid) = 'text' \
               AND length(chat_jid) BETWEEN 1 AND ? \
               AND instr(chat_jid, char(0)) = 0 \
               AND (unread_count IS NULL OR (typeof(unread_count) = 'integer' \
               AND unread_count BETWEEN 0 AND ?)) \
               AND (marked_unread IS NULL OR (typeof(marked_unread) = 'integer' \
               AND marked_unread IN (0, 1))) \
               AND typeof(conversation_ts) = 'integer' \
               AND conversation_ts BETWEEN 1 AND ? \
               AND typeof(observed_at) = 'integer' \
               AND observed_at BETWEEN 1 AND ? \
               AND (unread_count IS NOT NULL OR marked_unread IS NOT NULL) \
               ORDER BY CASE WHEN unread_count > 0 OR marked_unread = 1 \
               THEN 0 ELSE 1 END, conversation_ts DESC, chat_jid ASC";
    let params = [
        SqlValue::Integer(MAX_ID as i64),
        SqlValue::Integer(MAX_UNREAD_COUNT),
        SqlValue::Integer(MAX_UNIX_SECONDS),
        SqlValue::Integer(MAX_UNIX_SECONDS),
    ];
    let mut stmt = conn.prepare(sql).map_err(|_| DB_ERROR.to_string())?;
    let mut rows = stmt
        .query(rusqlite::params_from_iter(params.iter()))
        .map_err(|_| DB_ERROR.to_string())?;
    let mut chats: Vec<UnreadChat> = Vec::new();
    let mut available = false;
    while let Some(row) = rows.next().map_err(|_| DB_ERROR.to_string())? {
        let record = match row_to_unread(row).map_err(|_| DB_ERROR.to_string())? {
            Some(record) => record,
            None => continue,
        };
        available = true;
        let listed = record.unread_count.is_some_and(|value| value > 0)
            || record.marked_unread == Some(true);
        if !listed {
            break;
        }
        if chats.len() < limit {
            chats.push(record);
        }
        if chats.len() >= limit {
            break;
        }
    }
    Ok(json!({
        "available": available,
        "source": "history_sync",
        "chats": chats,
    }))
}

#[cfg(test)]
mod tests {
    use super::*;
    use rusqlite::params;

    fn message_conn() -> Connection {
        let conn = Connection::open_in_memory().unwrap();
        conn.execute_batch(
            "CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, \
             last_message_time TIMESTAMP);\
             CREATE TABLE messages (\
             id TEXT, chat_jid TEXT, sender TEXT, content TEXT, \
             timestamp TIMESTAMP, is_from_me BOOLEAN, media_type TEXT, \
             filename TEXT, url TEXT, media_key BLOB, file_sha256 BLOB, \
             file_enc_sha256 BLOB, file_length INTEGER, \
             PRIMARY KEY (id, chat_jid));",
        )
        .unwrap();
        conn
    }

    fn add_message(
        conn: &Connection,
        id: Option<&str>,
        chat_jid: &str,
        content: &str,
        timestamp: &str,
        from_me: Option<i64>,
        media_type: Option<&str>,
    ) {
        conn.execute(
            "INSERT INTO messages \
             (id, chat_jid, sender, content, timestamp, is_from_me, media_type) \
             VALUES (?, ?, ?, ?, ?, ?, ?)",
            params![
                id,
                chat_jid,
                "sender@s.whatsapp.net",
                content,
                timestamp,
                from_me,
                media_type
            ],
        )
        .unwrap();
    }

    #[test]
    fn list_page_orders_filters_interoperates_and_omits_invalid_rows() {
        let conn = message_conn();
        let chat = "a@g.us";
        add_message(
            &conn,
            Some("m-old"),
            chat,
            "old",
            "2025-01-01T00:00:00.000000100Z",
            Some(0),
            None,
        );
        add_message(
            &conn,
            Some("m-new"),
            chat,
            "new",
            "2025-01-01T00:00:00.000000900Z",
            Some(1),
            Some("image"),
        );
        add_message(
            &conn,
            Some("b"),
            chat,
            "tie b",
            "2025-01-01T00:00:01+00:00",
            Some(0),
            None,
        );
        add_message(
            &conn,
            Some("a"),
            chat,
            "tie a",
            "2025-01-01T02:00:01+02:00",
            Some(0),
            None,
        );
        add_message(
            &conn,
            Some("c"),
            chat,
            "tie c",
            "2025-01-01T00:00:01.000000000Z",
            Some(0),
            Some(""),
        );
        add_message(
            &conn,
            Some("bad-ts"),
            chat,
            "bad timestamp",
            "not-a-timestamp",
            None,
            None,
        );
        add_message(
            &conn,
            Some(""),
            chat,
            "empty id",
            "2025-01-01T00:00:02Z",
            None,
            None,
        );
        add_message(
            &conn,
            None,
            chat,
            "null id",
            "2025-01-01T00:00:03Z",
            None,
            None,
        );

        let first = call_with_db(
            &conn,
            "list_messages_page",
            &json!({"chat_jid": chat, "limit": 2}),
        )
        .unwrap();
        let first_messages = first["messages"].as_array().unwrap();
        assert_eq!(
            first_messages
                .iter()
                .map(|item| item["id"].as_str().unwrap())
                .collect::<Vec<_>>(),
            vec!["c", "b"]
        );
        assert_eq!(first["has_more"], true);
        assert_eq!(
            first["next_cursor"].as_str().unwrap(),
            "AGJ7ImEiOm51bGwsImMiOiJhQGcudXMiLCJkIjoiZGVzYyIsImkiOiJiIiwiaiI6ImFAZy51cyIsImsiOiIyMDI1LTAxLTAxVDAwOjAwOjAxLjAwMDAwMDAwMFoiLCJ2Ijoxfaw_IszxxDMcG2BrUT0W3LmMCIkctkvHthdzpKhmpTSt"
        );
        let rec = &first_messages[0];
        assert_eq!(rec["timestamp"], "2025-01-01T00:00:01.000000000Z");
        assert_eq!(rec["from_me"], false);
        assert_eq!(rec["media_type"], "");
        assert_eq!(
            rec.as_object().unwrap().keys().collect::<Vec<_>>(),
            vec![
                "chat_jid",
                "from_me",
                "id",
                "media_type",
                "sender",
                "text",
                "timestamp"
            ]
            .into_iter()
            .collect::<std::collections::BTreeSet<_>>()
            .into_iter()
            .collect::<Vec<_>>()
        );

        let second = call_with_db(
            &conn,
            "list_messages_page",
            &json!({
                "chat_jid": chat,
                "cursor": first["next_cursor"],
                "limit": 2
            }),
        )
        .unwrap();
        assert_eq!(
            second["messages"]
                .as_array()
                .unwrap()
                .iter()
                .map(|item| item["id"].as_str().unwrap())
                .collect::<Vec<_>>(),
            vec!["a", "m-new"]
        );
        assert_eq!(second["has_more"], true);

        let third = call_with_db(
            &conn,
            "list_messages_page",
            &json!({
                "chat_jid": chat,
                "cursor": second["next_cursor"],
                "limit": 2
            }),
        )
        .unwrap();
        assert_eq!(
            third["messages"]
                .as_array()
                .unwrap()
                .iter()
                .map(|item| item["id"].as_str().unwrap())
                .collect::<Vec<_>>(),
            vec!["m-old"]
        );
        assert_eq!(third["has_more"], false);
        assert!(third["next_cursor"].is_string());

        let empty = call_with_db(
            &conn,
            "list_messages_page",
            &json!({
                "chat_jid": chat,
                "cursor": third["next_cursor"],
                "limit": 2
            }),
        )
        .unwrap();
        assert_eq!(empty["messages"], json!([]));
        assert_eq!(empty["has_more"], false);
        assert_eq!(empty["next_cursor"], third["next_cursor"]);
        let missing = call_with_db(
            &conn,
            "list_messages_page",
            &json!({"chat_jid": "missing@g.us"}),
        )
        .unwrap();
        assert_eq!(
            missing,
            json!({"messages": [], "next_cursor": null, "has_more": false})
        );
    }

    #[test]
    fn page_cross_chat_ties_complete_and_do_not_truncate() {
        let conn = message_conn();
        add_message(
            &conn,
            Some("same"),
            "a@g.us",
            "chat a",
            "2025-01-01T00:00:00Z",
            Some(0),
            None,
        );
        add_message(
            &conn,
            Some("same"),
            "b@g.us",
            "chat b",
            "2025-01-01T00:00:00Z",
            Some(0),
            None,
        );
        let page1 = call_with_db(&conn, "list_messages_page", &json!({"limit": 1})).unwrap();
        assert_eq!(page1["messages"][0]["chat_jid"], "b@g.us");
        let page2 = call_with_db(
            &conn,
            "list_messages_page",
            &json!({"limit": 1, "cursor": page1["next_cursor"]}),
        )
        .unwrap();
        assert_eq!(page2["messages"][0]["chat_jid"], "a@g.us");
        assert_eq!(page2["has_more"], false);

        let large = "x".repeat(70_000);
        add_message(
            &conn,
            Some("large"),
            "a@g.us",
            &large,
            "2025-01-01T00:00:01Z",
            None,
            None,
        );
        let result = call_with_db(
            &conn,
            "list_messages_page",
            &json!({"chat_jid": "a@g.us", "limit": 1}),
        )
        .unwrap();
        assert_eq!(
            result["messages"][0]["text"]
                .as_str()
                .unwrap()
                .chars()
                .count(),
            70_000
        );
    }

    #[test]
    fn messages_since_after_and_cursor_binding() {
        let conn = message_conn();
        let chat = "a@g.us";
        add_message(
            &conn,
            Some("before-equal"),
            chat,
            "equal",
            "2025-01-02T03:04:03Z",
            None,
            None,
        );
        add_message(
            &conn,
            Some("first"),
            chat,
            "first",
            "2025-01-02T03:04:04.000000001Z",
            None,
            None,
        );
        add_message(
            &conn,
            Some("second"),
            chat,
            "second",
            "2025-01-02T03:04:05Z",
            None,
            None,
        );
        let first = call_with_db(
            &conn,
            "get_messages_since",
            &json!({"after": "2025-01-02T03:04:03Z", "chat_jid": chat, "limit": 1}),
        )
        .unwrap();
        assert_eq!(first["messages"][0]["id"], "first");
        assert_eq!(first["has_more"], true);
        assert_eq!(
            first["next_cursor"].as_str().unwrap(),
            "AIF7ImEiOiIyMDI1LTAxLTAyVDAzOjA0OjAzLjAwMDAwMDAwMFoiLCJjIjoiYUBnLnVzIiwiZCI6ImFzYyIsImkiOiJmaXJzdCIsImoiOiJhQGcudXMiLCJrIjoiMjAyNS0wMS0wMlQwMzowNDowNC4wMDAwMDAwMDFaIiwidiI6MX3TvLI30y6RaVuwwT5YElVkTPV8i89UXDlYkIfICkYBrw=="
        );
        let second = call_with_db(
            &conn,
            "get_messages_since",
            &json!({
                "after": "2025-01-02T03:04:03Z",
                "chat_jid": chat,
                "cursor": first["next_cursor"],
                "limit": 1
            }),
        )
        .unwrap();
        assert_eq!(second["messages"][0]["id"], "second");
        assert_eq!(second["has_more"], false);
        assert!(second["next_cursor"].is_string());
        let empty = call_with_db(
            &conn,
            "get_messages_since",
            &json!({
                "after": "2025-01-02T03:04:03Z",
                "chat_jid": chat,
                "cursor": second["next_cursor"],
                "limit": 1
            }),
        )
        .unwrap();
        assert_eq!(empty["messages"], json!([]));
        assert_eq!(empty["next_cursor"], second["next_cursor"]);

        let mismatch = call_with_db(
            &conn,
            "get_messages_since",
            &json!({
                "after": "2025-01-02T03:04:04Z",
                "chat_jid": chat,
                "cursor": first["next_cursor"],
                "limit": 1
            }),
        );
        assert!(mismatch.is_err());
        let wrong_direction = call_with_db(
            &conn,
            "list_messages_page",
            &json!({"chat_jid": chat, "cursor": first["next_cursor"]}),
        );
        assert!(wrong_direction.is_err());
        let invalid_after =
            call_with_db(&conn, "get_messages_since", &json!({"after": "not-a-date"}));
        assert_eq!(
            invalid_after.unwrap_err(),
            "Invalid ISO-8601 date for 'after'"
        );
        let empty_after = call_with_db(&conn, "get_messages_since", &json!({"after": ""}));
        assert!(empty_after.is_err());
    }

    #[test]
    fn get_message_by_id_is_exact_pair_and_omits_invalid_rows() {
        let conn = message_conn();
        add_message(
            &conn,
            Some("m1"),
            "a@g.us",
            "chat a",
            "2025-01-02T03:04:05Z",
            Some(1),
            Some("image"),
        );
        add_message(
            &conn,
            Some("m1"),
            "b@g.us",
            "chat b",
            "2025-01-02T03:04:06Z",
            Some(0),
            None,
        );
        add_message(
            &conn,
            Some(""),
            "a@g.us",
            "empty",
            "2025-01-02T03:04:07Z",
            None,
            None,
        );
        add_message(
            &conn,
            Some("bad-ts"),
            "a@g.us",
            "bad",
            "not-a-timestamp",
            None,
            None,
        );
        let found = call_with_db(
            &conn,
            "get_message_by_id",
            &json!({"chat_jid": "a@g.us", "message_id": "m1"}),
        )
        .unwrap();
        assert_eq!(found["text"], "chat a");
        assert_eq!(found["from_me"], true);
        assert_eq!(found["media_type"], "image");
        assert_eq!(found["timestamp"], "2025-01-02T03:04:05.000000000Z");
        let other_chat = call_with_db(
            &conn,
            "get_message_by_id",
            &json!({"chat_jid": "c@g.us", "message_id": "m1"}),
        )
        .unwrap();
        assert_eq!(other_chat, JsonValue::Null);
        let invalid_stored = call_with_db(
            &conn,
            "get_message_by_id",
            &json!({"chat_jid": "a@g.us", "message_id": "bad-ts"}),
        )
        .unwrap();
        assert_eq!(invalid_stored, JsonValue::Null);
        assert!(
            call_with_db(
                &conn,
                "get_message_by_id",
                &json!({"chat_jid": "", "message_id": "m1"}),
            )
            .is_err()
        );
        assert!(
            call_with_db(
                &conn,
                "get_message_by_id",
                &json!({"chat_jid": "a@g.us", "message_id": "x".repeat(129)}),
            )
            .is_err()
        );
    }

    #[test]
    fn cursor_codec_rejects_duplicate_keys_and_tampering() {
        let encoded = encode_cursor(
            "desc",
            Some("a@g.us"),
            None,
            "2025-01-01T00:00:01.000000000Z",
            "b",
            "a@g.us",
        )
        .unwrap();
        assert_eq!(
            encoded,
            "AGJ7ImEiOm51bGwsImMiOiJhQGcudXMiLCJkIjoiZGVzYyIsImkiOiJiIiwiaiI6ImFAZy51cyIsImsiOiIyMDI1LTAxLTAxVDAwOjAwOjAxLjAwMDAwMDAwMFoiLCJ2Ijoxfaw_IszxxDMcG2BrUT0W3LmMCIkctkvHthdzpKhmpTSt"
        );
        let decoded = decode_cursor(&encoded, "desc", Some("a@g.us"), None).unwrap();
        assert_eq!(
            decoded,
            (
                "2025-01-01T00:00:01.000000000Z".to_string(),
                "b".to_string(),
                "a@g.us".to_string()
            )
        );
        let duplicate_payload = br#"{"v":1,"d":"desc","c":"a@g.us","a":null,"a":null,"k":"2025-01-01T00:00:01.000000000Z","i":"b","j":"a@g.us"}"#;
        let payload_len = u16::try_from(duplicate_payload.len()).unwrap();
        let mut raw = Vec::new();
        raw.extend_from_slice(&payload_len.to_be_bytes());
        raw.extend_from_slice(duplicate_payload);
        raw.extend_from_slice(&Sha256::digest(duplicate_payload));
        let duplicate_cursor = URL_SAFE.encode(raw);
        assert!(decode_cursor(&duplicate_cursor, "desc", Some("a@g.us"), None).is_err());
        let mut tampered = encoded.into_bytes();
        let last = tampered.len() - 1;
        tampered[last] = if tampered[last] == b'A' { b'B' } else { b'A' };
        let tampered = String::from_utf8(tampered).unwrap();
        assert!(decode_cursor(&tampered, "desc", Some("a@g.us"), None).is_err());
        let oversized = "A".repeat(4097);
        assert!(decode_cursor(&oversized, "desc", None, None).is_err());
    }

    #[test]
    fn validation_and_unknown_tools_fail_before_database_work() {
        let conn = message_conn();
        for bad_limit in [
            json!(0),
            json!(51),
            json!(-1),
            json!(true),
            json!("20"),
            json!(null),
        ] {
            assert!(
                call_with_db(&conn, "list_messages_page", &json!({"limit": bad_limit}),).is_err()
            );
            assert!(
                call_with_db(&conn, "list_unread_chats", &json!({"limit": bad_limit}),).is_err()
            );
        }
        assert!(call_with_db(&conn, "unknown_tool", &json!({})).is_err());
        assert!(call_with_db(&conn, "list_messages_page", &json!([])).is_err());
        assert!(
            call_with_db(
                &conn,
                "list_messages_page",
                &json!({"chat_jid": "x".repeat(129)}),
            )
            .is_err()
        );
    }

    #[test]
    fn unread_chats_old_store_zero_availability_and_filtering() {
        let conn = message_conn();
        assert_eq!(
            call_with_db(&conn, "list_unread_chats", &json!({})).unwrap(),
            json!({"available": false, "source": "history_sync", "chats": []})
        );
        conn.execute_batch(
            "CREATE TABLE chat_read_state_v1 (\
             chat_jid TEXT PRIMARY KEY, unread_count INTEGER NULL, \
             marked_unread INTEGER NULL, conversation_ts INTEGER NOT NULL, \
             observed_at INTEGER NOT NULL);",
        )
        .unwrap();
        assert_eq!(
            call_with_db(&conn, "list_unread_chats", &json!({})).unwrap(),
            json!({"available": false, "source": "history_sync", "chats": []})
        );

        let insert = |chat: &str,
                      unread: Option<i64>,
                      marked: Option<i64>,
                      conversation_ts: i64,
                      observed_at: i64| {
            conn.execute(
                "INSERT INTO chat_read_state_v1 VALUES (?, ?, ?, ?, ?)",
                params![chat, unread, marked, conversation_ts, observed_at],
            )
            .unwrap();
        };
        insert("zero-only@g.us", Some(0), Some(0), 500, 600);
        let zero = call_with_db(&conn, "list_unread_chats", &json!({})).unwrap();
        assert_eq!(
            zero,
            json!({"available": true, "source": "history_sync", "chats": []})
        );

        insert("b@g.us", Some(3), Some(0), 200, 300);
        insert("a@g.us", Some(0), Some(1), 200, 300);
        insert("old@g.us", None, Some(1), 100, 150);
        insert("empty@g.us", None, None, 999, 999);
        let result = call_with_db(&conn, "list_unread_chats", &json!({"limit": 3})).unwrap();
        assert_eq!(
            result,
            json!({
                "available": true,
                "source": "history_sync",
                "chats": [
                    {
                        "chat_jid": "a@g.us",
                        "unread_count": 0,
                        "marked_unread": true,
                        "conversation_ts": 200,
                        "observed_at": 300
                    },
                    {
                        "chat_jid": "b@g.us",
                        "unread_count": 3,
                        "marked_unread": false,
                        "conversation_ts": 200,
                        "observed_at": 300
                    },
                    {
                        "chat_jid": "old@g.us",
                        "unread_count": null,
                        "marked_unread": true,
                        "conversation_ts": 100,
                        "observed_at": 150
                    }
                ]
            })
        );
        let limited = call_with_db(&conn, "list_unread_chats", &json!({"limit": 1})).unwrap();
        assert_eq!(limited["chats"].as_array().unwrap().len(), 1);
        assert_eq!(limited["chats"][0]["chat_jid"], "a@g.us");

        let long_chat = "x".repeat(129);
        let invalid_rows: Vec<(&str, SqlValue, SqlValue, SqlValue, SqlValue)> = vec![
            (
                "",
                SqlValue::Integer(1),
                SqlValue::Integer(0),
                SqlValue::Integer(10),
                SqlValue::Integer(20),
            ),
            (
                "nul\0bad@g.us",
                SqlValue::Integer(1),
                SqlValue::Integer(0),
                SqlValue::Integer(10),
                SqlValue::Integer(20),
            ),
            (
                "ctrl\nbad@g.us",
                SqlValue::Integer(1),
                SqlValue::Integer(0),
                SqlValue::Integer(10),
                SqlValue::Integer(20),
            ),
            (
                long_chat.as_str(),
                SqlValue::Integer(1),
                SqlValue::Integer(0),
                SqlValue::Integer(10),
                SqlValue::Integer(20),
            ),
            (
                "zero-ts@g.us",
                SqlValue::Integer(1),
                SqlValue::Integer(0),
                SqlValue::Integer(0),
                SqlValue::Integer(20),
            ),
            (
                "neg-ts@g.us",
                SqlValue::Integer(1),
                SqlValue::Integer(0),
                SqlValue::Integer(-1),
                SqlValue::Integer(20),
            ),
            (
                "real-ts@g.us",
                SqlValue::Integer(1),
                SqlValue::Integer(0),
                SqlValue::Real(10.5),
                SqlValue::Integer(20),
            ),
            (
                "text-ts@g.us",
                SqlValue::Integer(1),
                SqlValue::Integer(0),
                SqlValue::Text("not-int".to_string()),
                SqlValue::Integer(20),
            ),
            (
                "zero-obs@g.us",
                SqlValue::Integer(1),
                SqlValue::Integer(0),
                SqlValue::Integer(10),
                SqlValue::Integer(0),
            ),
            (
                "neg-obs@g.us",
                SqlValue::Integer(1),
                SqlValue::Integer(0),
                SqlValue::Integer(10),
                SqlValue::Integer(-1),
            ),
            (
                "real-obs@g.us",
                SqlValue::Integer(1),
                SqlValue::Integer(0),
                SqlValue::Integer(10),
                SqlValue::Real(20.5),
            ),
            (
                "text-obs@g.us",
                SqlValue::Integer(1),
                SqlValue::Integer(0),
                SqlValue::Integer(10),
                SqlValue::Text("not-int".to_string()),
            ),
            (
                "neg-count@g.us",
                SqlValue::Integer(-1),
                SqlValue::Integer(0),
                SqlValue::Integer(50),
                SqlValue::Integer(20),
            ),
            (
                "real-count@g.us",
                SqlValue::Real(1.5),
                SqlValue::Integer(0),
                SqlValue::Integer(50),
                SqlValue::Integer(20),
            ),
            (
                "text-count@g.us",
                SqlValue::Text("not-int".to_string()),
                SqlValue::Integer(0),
                SqlValue::Integer(50),
                SqlValue::Integer(20),
            ),
            (
                "huge-count@g.us",
                SqlValue::Integer(2_147_483_648),
                SqlValue::Integer(0),
                SqlValue::Integer(50),
                SqlValue::Integer(20),
            ),
            (
                "bad-marked@g.us",
                SqlValue::Integer(1),
                SqlValue::Integer(2),
                SqlValue::Integer(50),
                SqlValue::Integer(20),
            ),
            (
                "text-marked@g.us",
                SqlValue::Integer(1),
                SqlValue::Text("true".to_string()),
                SqlValue::Integer(50),
                SqlValue::Integer(20),
            ),
        ];
        for (chat, unread, marked, conversation_ts, observed_at) in invalid_rows {
            conn.execute(
                "INSERT INTO chat_read_state_v1 VALUES (?, ?, ?, ?, ?)",
                params![chat, unread, marked, conversation_ts, observed_at],
            )
            .unwrap();
        }
        let with_valid = call_with_db(&conn, "list_unread_chats", &json!({})).unwrap();
        assert!(
            with_valid["chats"]
                .as_array()
                .unwrap()
                .iter()
                .all(|row| row["chat_jid"] != "ctrl\nbad@g.us")
        );
        assert!(
            with_valid["chats"]
                .as_array()
                .unwrap()
                .iter()
                .all(|row| row["chat_jid"] != "huge-count@g.us")
        );

        conn.execute(
            "DELETE FROM chat_read_state_v1 WHERE unread_count > 0 OR marked_unread = 1",
            [],
        )
        .unwrap();
        assert_eq!(
            call_with_db(&conn, "list_unread_chats", &json!({})).unwrap(),
            json!({"available": true, "source": "history_sync", "chats": []})
        );
    }
}
