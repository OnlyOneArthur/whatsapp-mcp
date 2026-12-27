use regex::Regex;
use serde::de::{self, MapAccess, SeqAccess, Visitor};
use serde::{Deserialize, Deserializer};
use serde_json::{Map, Value, json};
use std::collections::{BTreeSet, HashMap, HashSet};
use std::fmt;
use std::fs::OpenOptions;
use std::io::Read;
use std::os::unix::fs::{MetadataExt, OpenOptionsExt};
use std::path::Path;
use std::sync::OnceLock;
use std::time::Duration;

const WHATSAPP_API_BASE_URL: &str = "http://127.0.0.1:8080/api";
const POLICY_MAX_BYTES: usize = 64 * 1024;
const MAX_BRIDGE_JSON_BYTES: usize = 64 * 1024;
const MAX_DIAGNOSTIC_BYTES: usize = 1024;
const REACTION_CHAT_JID: &str = r"(?:[0-9]+@s\.whatsapp\.net|[0-9]+(?:-[0-9]+)?@g\.us)";
const GROUP_JID: &str = r"[0-9]+(?:-[0-9]+)?@g\.us";
const BRIDGE_MESSAGE_ID: &str = r"[A-Za-z0-9._:-]{1,128}";
const REPLY_TARGET: &str = r"[A-Za-z0-9._:-]{1,128}";
const IDEMPOTENCY_KEY: &str = r"[A-Za-z0-9_-]{16,64}";
const APPROVAL_ID: &str = r"apr_[0-9a-f]{16}";
const TOKEN: &str = r"[0-9a-fA-F]{64}";
const GROUP_MENTION_UNAVAILABLE: &str = "Group mention target is not available";
const REACTION_INELIGIBLE: &str = "Message target is not eligible";

type RuntimePolicy = Option<HashMap<String, String>>;

#[derive(Clone, Debug)]
struct HttpRequest {
    method: &'static str,
    url: String,
    headers: Vec<(String, String)>,
    json_body: Option<Value>,
    connect_timeout: Duration,
    read_timeout: Duration,
    max_body: Option<usize>,
}

#[derive(Clone, Debug)]
struct HttpResponse {
    status: u16,
    body: Option<Vec<u8>>,
    too_large: bool,
}

#[derive(Clone, Copy, Debug)]
enum HttpError {
    Request,
}

trait Transport {
    fn send(&self, req: &HttpRequest) -> Result<HttpResponse, HttpError>;
}

struct RealTransport;

impl Transport for RealTransport {
    fn send(&self, req: &HttpRequest) -> Result<HttpResponse, HttpError> {
        let total = req.connect_timeout.saturating_add(req.read_timeout);
        let config = ureq::Agent::config_builder()
            .http_status_as_error(false)
            .proxy(None)
            .max_redirects(0)
            .timeout_connect(Some(req.connect_timeout))
            .timeout_per_read(Some(req.read_timeout))
            .timeout_global(Some(total))
            .build();
        let agent = ureq::Agent::new_with_config(config);
        let mut response = if req.method == "GET" {
            let mut builder = agent.get(&req.url);
            for (name, value) in &req.headers {
                builder = builder.header(name.as_str(), value.as_str());
            }
            match builder.call() {
                Ok(resp) => resp,
                Err(_) => return Err(HttpError::Request),
            }
        } else {
            let mut builder = agent.post(&req.url);
            for (name, value) in &req.headers {
                builder = builder.header(name.as_str(), value.as_str());
            }
            match builder.send_json(req.json_body.as_ref().unwrap_or(&Value::Null)) {
                Ok(resp) => resp,
                Err(_) => return Err(HttpError::Request),
            }
        };
        let status = response.status().as_u16();
        let mut out = HttpResponse {
            status,
            body: None,
            too_large: false,
        };
        if let Some(max) = req.max_body {
            match response
                .body_mut()
                .with_config()
                .limit(max as u64)
                .read_to_vec()
            {
                Ok(bytes) => out.body = Some(bytes),
                Err(ureq::Error::BodyExceedsLimit(_)) => out.too_large = true,
                Err(_) => return Err(HttpError::Request),
            }
        }
        Ok(out)
    }
}

fn perform_http(transport: &dyn Transport, req: HttpRequest) -> Result<HttpResponse, HttpError> {
    let mut resp = transport.send(&req)?;
    if let Some(max) = req.max_body {
        if let Some(body) = &resp.body {
            if body.len() > max {
                resp.body = None;
                resp.too_large = true;
            }
        }
    }
    Ok(resp)
}

fn http_get(
    transport: &dyn Transport,
    url: String,
    headers: Vec<(String, String)>,
    connect_secs: u64,
    read_secs: u64,
    max_body: Option<usize>,
) -> Result<HttpResponse, HttpError> {
    perform_http(
        transport,
        HttpRequest {
            method: "GET",
            url,
            headers,
            json_body: None,
            connect_timeout: Duration::from_secs(connect_secs),
            read_timeout: Duration::from_secs(read_secs),
            max_body,
        },
    )
}

fn http_post_json(
    transport: &dyn Transport,
    url: String,
    headers: Vec<(String, String)>,
    body: Value,
    connect_secs: u64,
    read_secs: u64,
    max_body: usize,
) -> Result<HttpResponse, HttpError> {
    perform_http(
        transport,
        HttpRequest {
            method: "POST",
            url,
            headers,
            json_body: Some(body),
            connect_timeout: Duration::from_secs(connect_secs),
            read_timeout: Duration::from_secs(read_secs),
            max_body: Some(max_body),
        },
    )
}

fn fullmatch(pattern: &str, value: &str) -> bool {
    let anchored = format!(r"\A(?:{pattern})\z");
    Regex::new(&anchored)
        .map(|re| re.is_match(value))
        .unwrap_or(false)
}

fn effective_uid() -> Option<u32> {
    let status = std::fs::read_to_string("/proc/self/status").ok()?;
    for line in status.lines() {
        if let Some(rest) = line.strip_prefix("Uid:") {
            let mut fields = rest.split_whitespace();
            let _real = fields.next()?;
            return fields.next()?.parse::<u32>().ok();
        }
    }
    None
}

fn parse_policy_file(path: &str) -> HashMap<String, String> {
    let empty = HashMap::new();
    let p = Path::new(path);
    if !p.is_absolute() {
        return empty;
    }
    let Some(euid) = effective_uid() else {
        return empty;
    };
    let file = match OpenOptions::new()
        .read(true)
        .custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK)
        .open(p)
    {
        Ok(f) => f,
        Err(_) => return empty,
    };
    let meta = match file.metadata() {
        Ok(m) => m,
        Err(_) => return empty,
    };
    if !meta.file_type().is_file() {
        return empty;
    }
    if meta.uid() != euid {
        return empty;
    }
    if (meta.mode() & 0o077) != 0 {
        return empty;
    }
    if meta.len() > POLICY_MAX_BYTES as u64 {
        return empty;
    }
    let mut raw = Vec::new();
    let mut limited = file.take((POLICY_MAX_BYTES + 1) as u64);
    if limited.read_to_end(&mut raw).is_err() || raw.len() > POLICY_MAX_BYTES {
        return empty;
    }
    let text = match std::str::from_utf8(&raw) {
        Ok(t) => t,
        Err(_) => return empty,
    };
    let mut values = HashMap::new();
    for raw_line in text.lines() {
        let line = raw_line.trim();
        if line.is_empty() || line.starts_with('#') {
            continue;
        }
        let Some((key_raw, value_raw)) = line.split_once('=') else {
            return empty;
        };
        let key = key_raw.trim();
        let value = value_raw.trim();
        if !fullmatch(r"[A-Z_][A-Z0-9_]*", key) {
            return empty;
        }
        if value
            .chars()
            .any(|ch| (ch as u32) < 0x20 || (ch as u32) == 0x7F)
        {
            return empty;
        }
        values.insert(key.to_string(), value.to_string());
    }
    values
}

fn load_runtime_policy() -> RuntimePolicy {
    match std::env::var_os("WHATSAPP_MCP_ENV_FILE") {
        None => None,
        Some(raw) => {
            let Some(text) = raw.to_str() else {
                return Some(HashMap::new());
            };
            let path = text.trim();
            if path.is_empty() {
                None
            } else {
                Some(parse_policy_file(path))
            }
        }
    }
}

fn policy_get(policy: &RuntimePolicy, key: &str) -> String {
    match policy {
        Some(values) => values.get(key).cloned().unwrap_or_default(),
        None => std::env::var(key).unwrap_or_default(),
    }
}

fn recipient_allowed_or_queueable(
    policy: &RuntimePolicy,
    recipient: &str,
    pattern: &str,
    allow_queue: bool,
) -> bool {
    if !fullmatch(pattern, recipient) {
        return false;
    }
    let allowed = policy_get(policy, "WHATSAPP_MCP_ALLOWED_RECIPIENTS");
    if allowed.split(',').any(|entry| recipient == entry.trim()) {
        return true;
    }
    allow_queue && policy_get(policy, "WHATSAPP_MCP_APPROVAL_QUEUE") == "1"
}

fn token_configured(policy: &RuntimePolicy) -> bool {
    let token = policy_get(policy, "WHATSAPP_MCP_BRIDGE_TOKEN");
    fullmatch(TOKEN, &token)
}

fn parse_json_lenient(resp: &HttpResponse) -> Option<Value> {
    let body = resp.body.as_ref()?;
    let text = std::str::from_utf8(body).ok()?;
    serde_json::from_str(text).ok()
}

fn response_text(resp: &HttpResponse) -> Option<String> {
    resp.body
        .as_ref()
        .map(|body| String::from_utf8_lossy(body).into_owned())
}

fn valid_approval_id(value: &str) -> bool {
    fullmatch(APPROVAL_ID, value)
}

fn pending_approval_id(resp: &HttpResponse) -> Option<String> {
    if resp.status != 202 {
        return None;
    }
    let payload = parse_json_lenient(resp)?;
    let obj = payload.as_object()?;
    if obj.get("status").and_then(Value::as_str) != Some("pending_approval") {
        return None;
    }
    let id = obj.get("approval_id").and_then(Value::as_str)?;
    if valid_approval_id(id) {
        Some(id.to_string())
    } else {
        None
    }
}

fn pending_message(id: &str) -> String {
    format!(
        "Pending approval ({id}). Run: whatsapp-ops approve {id} (or add --allow to trust this contact)"
    )
}

fn bridge_message_id(value: Option<&Value>) -> Option<String> {
    value
        .and_then(Value::as_str)
        .filter(|s| fullmatch(BRIDGE_MESSAGE_ID, s))
        .map(str::to_string)
}

fn action_result(success: bool, message: &str) -> Value {
    let mut obj = Map::new();
    obj.insert("success".into(), Value::Bool(success));
    obj.insert("message".into(), Value::String(message.to_string()));
    Value::Object(obj)
}

fn text_outcome(
    success: bool,
    message: &str,
    status: &str,
    message_id: Option<&str>,
    approval_id: Option<&str>,
) -> Value {
    let mut obj = Map::new();
    obj.insert("success".into(), Value::Bool(success));
    obj.insert("message".into(), Value::String(message.to_string()));
    obj.insert("status".into(), Value::String(status.to_string()));
    if let Some(id) = message_id {
        obj.insert("message_id".into(), Value::String(id.to_string()));
    }
    if let Some(id) = approval_id {
        obj.insert("approval_id".into(), Value::String(id.to_string()));
    }
    Value::Object(obj)
}

fn failure(message: &str) -> Value {
    action_result(false, message)
}

fn valid_action_message_id(value: &str) -> bool {
    !value.is_empty() && value.len() <= 128
}

fn media_path_is_valid(media_path: &str) -> bool {
    if media_path.is_empty() || media_path.chars().count() > 4096 {
        return false;
    }
    if media_path.starts_with('/') || media_path.contains('\\') || media_path.contains(':') {
        return false;
    }
    if media_path
        .chars()
        .any(|ch| (ch as u32) < 0x20 || (ch as u32) == 0x7F)
    {
        return false;
    }
    media_path
        .split('/')
        .all(|part| !matches!(part, "" | "." | ".."))
}

fn media_caption_is_valid(caption: &str) -> bool {
    if caption.chars().count() > 1024 || caption.as_bytes().len() > 4096 {
        return false;
    }
    caption.chars().all(|ch| {
        let code = ch as u32;
        ch == '\n' || ch == '\t' || (code >= 0x20 && code != 0x7F)
    })
}

fn media_bridge_messages() -> &'static [&'static str] {
    &[
        "Invalid media path",
        "Media file is empty",
        "Media file is too large",
        "Unsupported or invalid media file",
        "Invalid media type",
        "Invalid audio file",
        "Media upload failed; delivery may be unknown",
        "WhatsApp send failed; delivery may be unknown",
        "Media sending is disabled",
        "Media downloads are disabled",
        "Invalid caption",
        "Caption requires media_path",
        "Captions are not supported for audio",
    ]
}

fn media_bridge_message(resp: &HttpResponse, fallback: &str) -> String {
    if let Some(payload) = parse_json_lenient(resp) {
        if let Some(message) = payload
            .as_object()
            .and_then(|o| o.get("message"))
            .and_then(Value::as_str)
        {
            if media_bridge_messages().contains(&message) {
                return message.to_string();
            }
        }
    }
    if let Some(text) = response_text(resp) {
        let trimmed = text.trim();
        if media_bridge_messages().contains(&trimmed) {
            return trimmed.to_string();
        }
    }
    fallback.to_string()
}

fn emoji_forbidden(ch: char) -> bool {
    static RE: OnceLock<Option<Regex>> = OnceLock::new();
    let re = RE.get_or_init(|| Regex::new(r"\A(?:[\p{Cc}\p{Co}\p{Cn}\p{Cf}])\z").ok());
    let mut buf = [0u8; 4];
    let text = ch.encode_utf8(&mut buf);
    if !re.as_ref().map(|r| r.is_match(text)).unwrap_or(false) {
        return false;
    }
    let cp = ch as u32;
    if cp == 0x200D || (0xE0020..=0xE007F).contains(&cp) {
        return false;
    }
    true
}

fn valid_reaction_emoji(emoji: &str) -> bool {
    if emoji.trim().is_empty() || emoji.as_bytes().len() > 64 {
        return false;
    }
    !emoji.chars().any(emoji_forbidden)
}

fn send_message_tool(
    policy: &RuntimePolicy,
    transport: &dyn Transport,
    recipient: &str,
    message: &str,
    reply_to: Option<&str>,
    mention_all: bool,
    idempotency_key: Option<&str>,
) -> Value {
    if policy_get(policy, "WHATSAPP_MCP_ENABLE_TEXT_SEND") != "1" {
        return text_outcome(false, "Text sending is disabled", "rejected", None, None);
    }
    if mention_all && !fullmatch(GROUP_JID, recipient) {
        return text_outcome(
            false,
            "Mention-all requires a group recipient",
            "rejected",
            None,
            None,
        );
    }
    if !recipient_allowed_or_queueable(policy, recipient, REACTION_CHAT_JID, true) {
        return text_outcome(false, "Recipient is not allowed", "rejected", None, None);
    }
    if !token_configured(policy) {
        return text_outcome(
            false,
            "Bridge credential is not configured",
            "rejected",
            None,
            None,
        );
    }
    if message.trim().is_empty() {
        return text_outcome(false, "Message is required", "rejected", None, None);
    }
    if let Some(reply) = reply_to {
        if !fullmatch(REPLY_TARGET, reply) {
            return text_outcome(false, "Invalid reply target", "rejected", None, None);
        }
    }
    if let Some(key) = idempotency_key {
        if !fullmatch(IDEMPOTENCY_KEY, key) {
            return text_outcome(false, "Invalid idempotency key", "rejected", None, None);
        }
    }
    let mut payload = Map::new();
    payload.insert("recipient".into(), Value::String(recipient.to_string()));
    payload.insert("message".into(), Value::String(message.to_string()));
    if let Some(reply) = reply_to {
        payload.insert(
            "reply_to_message_id".into(),
            Value::String(reply.to_string()),
        );
    }
    if mention_all {
        payload.insert("mention_all".into(), Value::Bool(true));
    }
    let token = policy_get(policy, "WHATSAPP_MCP_BRIDGE_TOKEN");
    let mut headers = vec![("Authorization".to_string(), format!("Bearer {token}"))];
    if let Some(key) = idempotency_key {
        headers.push(("Idempotency-Key".to_string(), key.to_string()));
    }
    let url = format!("{}/send", WHATSAPP_API_BASE_URL.trim_end_matches('/'));
    let resp = match http_post_json(
        transport,
        url,
        headers,
        Value::Object(payload),
        3,
        32,
        MAX_BRIDGE_JSON_BYTES,
    ) {
        Ok(r) => r,
        Err(_) => {
            return text_outcome(
                false,
                "Bridge request failed; delivery may be unknown",
                "unknown_delivery",
                None,
                None,
            );
        }
    };
    if let Some(id) = pending_approval_id(&resp) {
        return text_outcome(
            false,
            &pending_message(&id),
            "pending_approval",
            None,
            Some(&id),
        );
    }
    if resp.status == 429 {
        let full = parse_json_lenient(&resp)
            .and_then(|v| {
                v.as_object()
                    .and_then(|o| o.get("status"))
                    .and_then(Value::as_str)
                    .map(|s| s == "idempotency_full")
            })
            .unwrap_or(false);
        if full {
            return text_outcome(
                false,
                "Idempotency capacity is full",
                "rejected",
                None,
                None,
            );
        }
        return text_outcome(false, "Too many pending approvals", "rejected", None, None);
    }
    if resp.status == 404 && reply_to.is_some() {
        return text_outcome(false, "Reply target not found", "rejected", None, None);
    }
    if resp.status == 409 {
        if let Some(payload) = parse_json_lenient(&resp) {
            if let Some(obj) = payload.as_object() {
                if obj.get("success") == Some(&Value::Bool(false)) {
                    match obj.get("status").and_then(Value::as_str) {
                        Some("in_progress") => {
                            return text_outcome(
                                false,
                                "Message send is already in progress",
                                "in_progress",
                                None,
                                None,
                            );
                        }
                        Some("idempotency_conflict") => {
                            return text_outcome(
                                false,
                                "Idempotency key conflict",
                                "rejected",
                                None,
                                None,
                            );
                        }
                        _ => {}
                    }
                    if obj.get("message").and_then(Value::as_str) == Some(GROUP_MENTION_UNAVAILABLE)
                    {
                        return text_outcome(
                            false,
                            GROUP_MENTION_UNAVAILABLE,
                            "rejected",
                            None,
                            None,
                        );
                    }
                }
            }
        }
        return text_outcome(
            false,
            "Reply target is not eligible",
            "rejected",
            None,
            None,
        );
    }
    if (400..500).contains(&resp.status) {
        return text_outcome(
            false,
            &format!("Bridge rejected the send (HTTP {})", resp.status),
            "rejected",
            None,
            None,
        );
    }
    if resp.status != 200 {
        if resp.status == 502 {
            if let Some(payload) = parse_json_lenient(&resp) {
                if let Some(obj) = payload.as_object() {
                    if obj.get("success") == Some(&Value::Bool(false))
                        && obj.get("message").and_then(Value::as_str)
                            == Some("Not connected to WhatsApp")
                    {
                        return text_outcome(
                            false,
                            "Not connected to WhatsApp",
                            "rejected",
                            None,
                            None,
                        );
                    }
                }
            }
        }
        return text_outcome(
            false,
            &format!(
                "Bridge failed to confirm delivery (HTTP {}); delivery may be unknown",
                resp.status
            ),
            "unknown_delivery",
            None,
            None,
        );
    }
    let Some(payload) = parse_json_lenient(&resp) else {
        return text_outcome(
            false,
            "Invalid bridge response; delivery may be unknown",
            "unknown_delivery",
            None,
            None,
        );
    };
    if let Some(obj) = payload.as_object() {
        if obj.get("success") == Some(&Value::Bool(true)) {
            let message_id = bridge_message_id(obj.get("message_id"));
            return text_outcome(true, "Message sent", "sent", message_id.as_deref(), None);
        }
    }
    text_outcome(
        false,
        "Bridge did not confirm the send; delivery may be unknown",
        "unknown_delivery",
        None,
        None,
    )
}

fn send_reaction_tool(
    policy: &RuntimePolicy,
    transport: &dyn Transport,
    chat_jid: &str,
    message_id: &str,
    emoji: &str,
) -> Value {
    if policy_get(policy, "WHATSAPP_MCP_ENABLE_REACTION_SEND") != "1" {
        return action_result(false, "Reactions are disabled");
    }
    if !recipient_allowed_or_queueable(policy, chat_jid, REACTION_CHAT_JID, true) {
        return action_result(false, "Recipient is not allowed");
    }
    if !token_configured(policy) {
        return action_result(false, "Bridge credential is not configured");
    }
    let target_id = message_id.trim();
    if !valid_action_message_id(target_id) {
        return action_result(false, "Message id is required");
    }
    if !valid_reaction_emoji(emoji) {
        return action_result(false, "Invalid emoji");
    }
    let payload = json!({"chat_jid": chat_jid, "message_id": target_id, "emoji": emoji});
    let token = policy_get(policy, "WHATSAPP_MCP_BRIDGE_TOKEN");
    let headers = vec![("Authorization".to_string(), format!("Bearer {token}"))];
    let url = format!("{}/react", WHATSAPP_API_BASE_URL.trim_end_matches('/'));
    let resp = match http_post_json(
        transport,
        url,
        headers,
        payload,
        3,
        32,
        MAX_BRIDGE_JSON_BYTES,
    ) {
        Ok(r) => r,
        Err(_) => return action_result(false, "Bridge request failed; delivery may be unknown"),
    };
    if let Some(id) = pending_approval_id(&resp) {
        return action_result(false, &pending_message(&id));
    }
    if resp.status == 429 {
        return action_result(false, "Too many pending approvals");
    }
    if resp.status == 404 {
        return action_result(false, "Message target not found");
    }
    if resp.status == 409 {
        if response_text(&resp)
            .map(|t| t.contains(REACTION_INELIGIBLE))
            .unwrap_or(false)
        {
            return action_result(false, REACTION_INELIGIBLE);
        }
        return action_result(false, "Message target identity is not verified");
    }
    if (400..500).contains(&resp.status) {
        return action_result(
            false,
            &format!("Bridge rejected the reaction (HTTP {})", resp.status),
        );
    }
    if resp.status != 200 {
        return action_result(
            false,
            &format!(
                "Bridge failed to confirm reaction (HTTP {}); delivery may be unknown",
                resp.status
            ),
        );
    }
    let Some(payload) = parse_json_lenient(&resp) else {
        return action_result(false, "Invalid bridge response; delivery may be unknown");
    };
    if payload.as_object().and_then(|o| o.get("success")) == Some(&Value::Bool(true)) {
        return action_result(true, "Reaction sent");
    }
    action_result(
        false,
        "Bridge did not confirm the reaction; delivery may be unknown",
    )
}

fn send_media_tool(
    policy: &RuntimePolicy,
    transport: &dyn Transport,
    recipient: &str,
    media_path: &str,
    media_type: Option<&str>,
    caption: Option<&str>,
) -> Value {
    if policy_get(policy, "WHATSAPP_MCP_ENABLE_MEDIA_SEND") != "1" {
        return action_result(false, "Media sending is disabled");
    }
    if !recipient_allowed_or_queueable(policy, recipient, REACTION_CHAT_JID, true) {
        return action_result(false, "Recipient is not allowed");
    }
    if !token_configured(policy) {
        return action_result(false, "Bridge credential is not configured");
    }
    if !media_path_is_valid(media_path) {
        return action_result(false, "Invalid media path");
    }
    if let Some(caption) = caption {
        if !media_caption_is_valid(caption) {
            return action_result(false, "Invalid caption");
        }
        if media_type == Some("audio") {
            return action_result(false, "Captions are not supported for audio");
        }
    }
    let mut payload = Map::new();
    payload.insert("recipient".into(), Value::String(recipient.to_string()));
    payload.insert("media_path".into(), Value::String(media_path.to_string()));
    if let Some(kind) = media_type {
        payload.insert("media_type".into(), Value::String(kind.to_string()));
    }
    if let Some(caption) = caption {
        payload.insert("caption".into(), Value::String(caption.to_string()));
    }
    let token = policy_get(policy, "WHATSAPP_MCP_BRIDGE_TOKEN");
    let headers = vec![("Authorization".to_string(), format!("Bearer {token}"))];
    let url = format!("{}/send", WHATSAPP_API_BASE_URL.trim_end_matches('/'));
    let resp = match http_post_json(
        transport,
        url,
        headers,
        Value::Object(payload),
        3,
        32,
        MAX_BRIDGE_JSON_BYTES,
    ) {
        Ok(r) => r,
        Err(_) => return action_result(false, "Bridge request failed; delivery may be unknown"),
    };
    if let Some(id) = pending_approval_id(&resp) {
        return action_result(false, &pending_message(&id));
    }
    if resp.status == 429 {
        return action_result(false, "Too many pending approvals");
    }
    if resp.status == 413 {
        return action_result(false, "Media file is too large");
    }
    if resp.status == 403 {
        return action_result(false, "Media sending is disabled");
    }
    if (400..500).contains(&resp.status) {
        return action_result(
            false,
            &media_bridge_message(&resp, "Media file was rejected"),
        );
    }
    if resp.status == 502 {
        let detail = media_bridge_message(&resp, "");
        if !detail.is_empty() {
            return action_result(false, &detail);
        }
    }
    if resp.status != 200 {
        return action_result(
            false,
            &format!(
                "Bridge failed to confirm delivery (HTTP {}); delivery may be unknown",
                resp.status
            ),
        );
    }
    let Some(payload) = parse_json_lenient(&resp) else {
        return action_result(false, "Invalid bridge response; delivery may be unknown");
    };
    if payload.as_object().and_then(|o| o.get("success")) == Some(&Value::Bool(true)) {
        return action_result(true, "Media sent");
    }
    action_result(
        false,
        "Bridge did not confirm the send; delivery may be unknown",
    )
}

fn post_action_tool(
    policy: &RuntimePolicy,
    transport: &dyn Transport,
    path: &str,
    payload: Value,
    action: &str,
    success_message: &str,
) -> Value {
    if !token_configured(policy) {
        return action_result(false, "Bridge credential is not configured");
    }
    let token = policy_get(policy, "WHATSAPP_MCP_BRIDGE_TOKEN");
    let headers = vec![("Authorization".to_string(), format!("Bearer {token}"))];
    let url = format!("{}{}", WHATSAPP_API_BASE_URL.trim_end_matches('/'), path);
    let resp = match http_post_json(
        transport,
        url,
        headers,
        payload,
        3,
        32,
        MAX_BRIDGE_JSON_BYTES,
    ) {
        Ok(r) => r,
        Err(_) => return action_result(false, "Bridge request failed; delivery may be unknown"),
    };
    if let Some(id) = pending_approval_id(&resp) {
        return action_result(false, &pending_message(&id));
    }
    if resp.status == 429 {
        return action_result(false, "Too many pending approvals");
    }
    if resp.status == 404 {
        return action_result(false, "Message target not found");
    }
    if resp.status == 409 {
        return action_result(false, "Message target is not eligible");
    }
    if (400..500).contains(&resp.status) {
        return action_result(
            false,
            &format!("Bridge rejected the {} (HTTP {})", action, resp.status),
        );
    }
    if resp.status != 200 {
        return action_result(
            false,
            &format!(
                "Bridge failed to confirm the {} (HTTP {}); delivery may be unknown",
                action, resp.status
            ),
        );
    }
    let Some(payload) = parse_json_lenient(&resp) else {
        return action_result(false, "Invalid bridge response; delivery may be unknown");
    };
    if payload.as_object().and_then(|o| o.get("success")) == Some(&Value::Bool(true)) {
        return action_result(true, success_message);
    }
    action_result(
        false,
        &format!(
            "Bridge did not confirm the {}; delivery may be unknown",
            action
        ),
    )
}

fn edit_message_tool(
    policy: &RuntimePolicy,
    transport: &dyn Transport,
    chat_jid: &str,
    message_id: &str,
    message: &str,
) -> Value {
    if policy_get(policy, "WHATSAPP_MCP_ENABLE_MESSAGE_EDIT") != "1" {
        return action_result(false, "Message editing is disabled");
    }
    if !recipient_allowed_or_queueable(policy, chat_jid, REACTION_CHAT_JID, true) {
        return action_result(false, "Recipient is not allowed");
    }
    let target_id = message_id.trim();
    if !valid_action_message_id(target_id) {
        return action_result(false, "Message id is required");
    }
    let new_text = message.trim();
    if new_text.is_empty() {
        return action_result(false, "Message is required");
    }
    if new_text.as_bytes().len() > 4096 {
        return action_result(false, "Message is too long");
    }
    post_action_tool(
        policy,
        transport,
        "/edit",
        json!({"chat_jid": chat_jid, "message_id": target_id, "message": new_text}),
        "edit",
        "Message edited",
    )
}

fn revoke_message_tool(
    policy: &RuntimePolicy,
    transport: &dyn Transport,
    chat_jid: &str,
    message_id: &str,
) -> Value {
    if policy_get(policy, "WHATSAPP_MCP_ENABLE_MESSAGE_REVOKE") != "1" {
        return action_result(false, "Message revocation is disabled");
    }
    if !recipient_allowed_or_queueable(policy, chat_jid, REACTION_CHAT_JID, true) {
        return action_result(false, "Recipient is not allowed");
    }
    let target_id = message_id.trim();
    if !valid_action_message_id(target_id) {
        return action_result(false, "Message id is required");
    }
    post_action_tool(
        policy,
        transport,
        "/revoke",
        json!({"chat_jid": chat_jid, "message_id": target_id}),
        "revocation",
        "Message revoked",
    )
}

fn mark_read_tool(
    policy: &RuntimePolicy,
    transport: &dyn Transport,
    chat_jid: &str,
    message_ids: &[String],
) -> Value {
    if policy_get(policy, "WHATSAPP_MCP_ENABLE_MARK_READ") != "1" {
        return action_result(false, "Read receipts are disabled");
    }
    if !recipient_allowed_or_queueable(policy, chat_jid, REACTION_CHAT_JID, true) {
        return action_result(false, "Recipient is not allowed");
    }
    if message_ids.is_empty() || message_ids.len() > 50 {
        return action_result(false, "Invalid message ids");
    }
    let mut deduped = Vec::new();
    let mut seen = HashSet::new();
    for raw in message_ids {
        let target = raw.trim();
        if !valid_action_message_id(target) {
            return action_result(false, "Invalid message id");
        }
        if seen.insert(target.to_string()) {
            deduped.push(target.to_string());
        }
    }
    if deduped.is_empty() {
        return action_result(false, "Invalid message ids");
    }
    post_action_tool(
        policy,
        transport,
        "/mark-read",
        json!({"chat_jid": chat_jid, "message_ids": deduped}),
        "mark-read",
        "Messages marked read",
    )
}

fn bridge_json_message(resp: &HttpResponse) -> Option<String> {
    let payload = parse_json_lenient(resp)?;
    payload
        .as_object()
        .and_then(|o| o.get("message"))
        .and_then(Value::as_str)
        .map(str::to_string)
}

fn validated_group_info(expected_jid: &str, group: Option<&Value>) -> Option<Value> {
    let obj = group?.as_object()?;
    let mut text_fields = Vec::new();
    for field in ["jid", "name", "topic", "owner_jid", "created_at"] {
        let value = obj.get(field)?.as_str()?;
        text_fields.push(value.to_string());
    }
    if text_fields[0] != expected_jid {
        return None;
    }
    let count_value = obj.get("participant_count")?;
    let count = match count_value {
        Value::Number(n) => {
            if let Some(i) = n.as_i64() {
                if i < 0 {
                    return None;
                }
            } else if n.as_u64().is_none() {
                return None;
            }
            n.clone()
        }
        _ => return None,
    };
    let truncated = obj.get("truncated")?.as_bool()?;
    let participants = obj.get("participants")?.as_array()?;
    if participants.len() > 100 {
        return None;
    }
    let mut validated_participants = Vec::new();
    for participant in participants {
        let p = participant.as_object()?;
        let jid = p.get("jid")?.as_str()?;
        if jid.is_empty() {
            return None;
        }
        let is_admin = p.get("is_admin")?.as_bool()?;
        let is_super_admin = p.get("is_super_admin")?.as_bool()?;
        validated_participants.push(json!({
            "jid": jid,
            "is_admin": is_admin,
            "is_super_admin": is_super_admin
        }));
    }
    Some(json!({
        "jid": text_fields[0],
        "name": text_fields[1],
        "topic": text_fields[2],
        "owner_jid": text_fields[3],
        "created_at": text_fields[4],
        "participant_count": count,
        "participants": validated_participants,
        "truncated": truncated
    }))
}

fn group_info_tool(policy: &RuntimePolicy, transport: &dyn Transport, chat_jid: &str) -> Value {
    if policy_get(policy, "WHATSAPP_MCP_ENABLE_GROUP_INFO") != "1" {
        return failure("Group info is disabled");
    }
    if !recipient_allowed_or_queueable(policy, chat_jid, GROUP_JID, false) {
        return failure("Recipient is not allowed");
    }
    if !token_configured(policy) {
        return failure("Bridge credential is not configured");
    }
    let token = policy_get(policy, "WHATSAPP_MCP_BRIDGE_TOKEN");
    let headers = vec![("Authorization".to_string(), format!("Bearer {token}"))];
    let url = format!("{}/group-info", WHATSAPP_API_BASE_URL.trim_end_matches('/'));
    let resp = match http_post_json(
        transport,
        url,
        headers,
        json!({"chat_jid": chat_jid}),
        3,
        20,
        MAX_BRIDGE_JSON_BYTES,
    ) {
        Ok(r) => r,
        Err(_) => return failure("Bridge request failed"),
    };
    if resp.too_large || resp.body.is_none() {
        return failure("Invalid bridge response");
    }
    if resp.status == 403 {
        if let Some(message) = bridge_json_message(&resp) {
            if matches!(
                message.as_str(),
                "Group info is disabled" | "Recipient is not allowed"
            ) {
                return failure(&message);
            }
        }
        return failure("Bridge rejected group info (HTTP 403)");
    }
    if (400..500).contains(&resp.status) {
        return failure(&format!(
            "Bridge rejected group info (HTTP {})",
            resp.status
        ));
    }
    if resp.status != 200 {
        return failure(&format!(
            "Bridge failed to retrieve group info (HTTP {})",
            resp.status
        ));
    }
    let Some(payload) = parse_json_lenient(&resp) else {
        return failure("Invalid bridge response");
    };
    if payload.as_object().and_then(|o| o.get("success")) != Some(&Value::Bool(true)) {
        return failure("Bridge did not confirm group info");
    }
    let Some(group) =
        validated_group_info(chat_jid, payload.as_object().and_then(|o| o.get("group")))
    else {
        return failure("Invalid bridge response");
    };
    json!({
        "success": true,
        "message": "Group info retrieved",
        "group": group
    })
}

fn validated_profile_picture(expected_jid: &str, payload: &Value) -> Option<Value> {
    let obj = payload.as_object()?;
    if obj.get("success") != Some(&Value::Bool(true)) {
        return None;
    }
    if obj.get("jid").and_then(Value::as_str) != Some(expected_jid) {
        return None;
    }
    let has_picture = obj.get("has_picture")?.as_bool()?;
    let status = obj.get("status")?.as_str()?;
    if !matches!(status, "available" | "not_set" | "unauthorized") {
        return None;
    }
    if status == "available" && !has_picture {
        return None;
    }
    if status != "available" && has_picture {
        return None;
    }
    let mut result = Map::new();
    result.insert("success".into(), Value::Bool(true));
    result.insert(
        "message".into(),
        Value::String("Profile picture retrieved".into()),
    );
    result.insert("jid".into(), Value::String(expected_jid.to_string()));
    result.insert("has_picture".into(), Value::Bool(has_picture));
    result.insert("status".into(), Value::String(status.to_string()));
    for field in ["id", "type", "direct_path"] {
        match obj.get(field) {
            None | Some(Value::Null) => continue,
            Some(Value::String(value)) => {
                if value.chars().count() > 4096 {
                    return None;
                }
                if field == "direct_path"
                    && !value.is_empty()
                    && (!value.starts_with('/')
                        || value.starts_with("//")
                        || value.contains("..")
                        || value.contains("://"))
                {
                    return None;
                }
                result.insert(field.into(), Value::String(value.clone()));
            }
            _ => return None,
        }
    }
    Some(Value::Object(result))
}

fn profile_picture_tool(
    policy: &RuntimePolicy,
    transport: &dyn Transport,
    jid: &str,
    preview: bool,
) -> Value {
    if policy_get(policy, "WHATSAPP_MCP_ENABLE_PROFILE_PICTURE") != "1" {
        return failure("Profile picture is disabled");
    }
    if !recipient_allowed_or_queueable(policy, jid, REACTION_CHAT_JID, false) {
        return failure("Recipient is not allowed");
    }
    if !token_configured(policy) {
        return failure("Bridge credential is not configured");
    }
    let token = policy_get(policy, "WHATSAPP_MCP_BRIDGE_TOKEN");
    let headers = vec![("Authorization".to_string(), format!("Bearer {token}"))];
    let url = format!(
        "{}/profile-picture",
        WHATSAPP_API_BASE_URL.trim_end_matches('/')
    );
    let resp = match http_post_json(
        transport,
        url,
        headers,
        json!({"jid": jid, "preview": preview}),
        3,
        20,
        MAX_BRIDGE_JSON_BYTES,
    ) {
        Ok(r) => r,
        Err(_) => return failure("Bridge request failed"),
    };
    if resp.too_large || resp.body.is_none() {
        return failure("Invalid bridge response");
    }
    if resp.status == 403 {
        if let Some(message) = bridge_json_message(&resp) {
            if matches!(
                message.as_str(),
                "Profile picture is disabled" | "Recipient is not allowed"
            ) {
                return failure(&message);
            }
        }
        return failure("Bridge rejected profile picture (HTTP 403)");
    }
    if (400..500).contains(&resp.status) {
        return failure(&format!(
            "Bridge rejected profile picture (HTTP {})",
            resp.status
        ));
    }
    if resp.status != 200 {
        return failure(&format!(
            "Bridge failed to retrieve profile picture (HTTP {})",
            resp.status
        ));
    }
    let Some(payload) = parse_json_lenient(&resp) else {
        return failure("Invalid bridge response");
    };
    let Some(result) = validated_profile_picture(jid, &payload) else {
        return failure("Invalid bridge response");
    };
    result
}

fn download_media_tool(
    policy: &RuntimePolicy,
    transport: &dyn Transport,
    message_id: &str,
    chat_jid: &str,
) -> Value {
    if policy_get(policy, "WHATSAPP_MCP_ENABLE_MEDIA_DOWNLOAD") != "1" {
        return failure("Media downloads are disabled");
    }
    if !fullmatch(REACTION_CHAT_JID, chat_jid) {
        return failure("Invalid chat JID");
    }
    if !recipient_allowed_or_queueable(policy, chat_jid, REACTION_CHAT_JID, true) {
        return failure("Recipient is not allowed");
    }
    if !token_configured(policy) {
        return failure("Bridge credential is not configured");
    }
    let target_id = message_id.trim();
    if !fullmatch(REPLY_TARGET, target_id) {
        return failure("Invalid message id");
    }
    let token = policy_get(policy, "WHATSAPP_MCP_BRIDGE_TOKEN");
    let headers = vec![("Authorization".to_string(), format!("Bearer {token}"))];
    let url = format!("{}/download", WHATSAPP_API_BASE_URL.trim_end_matches('/'));
    let resp = match http_post_json(
        transport,
        url,
        headers,
        json!({"chat_jid": chat_jid, "message_id": target_id}),
        3,
        32,
        MAX_BRIDGE_JSON_BYTES,
    ) {
        Ok(r) => r,
        Err(_) => return failure("Bridge request failed; media may be unavailable"),
    };
    if let Some(id) = pending_approval_id(&resp) {
        return failure(&pending_message(&id));
    }
    if resp.status == 429 {
        return failure("Too many pending approvals");
    }
    if resp.status == 404 {
        return failure("Message target not found");
    }
    if resp.status == 409 {
        return failure("Message target is not eligible");
    }
    if resp.status == 403 {
        return failure("Media downloads are disabled");
    }
    if (400..500).contains(&resp.status) {
        return failure("Invalid media request");
    }
    if resp.status != 200 {
        return failure(&format!(
            "Bridge failed to download media (HTTP {})",
            resp.status
        ));
    }
    let Some(payload) = parse_json_lenient(&resp) else {
        return failure("Invalid bridge response");
    };
    let Some(obj) = payload.as_object() else {
        return failure("Bridge did not confirm the download");
    };
    if obj.get("success") != Some(&Value::Bool(true)) {
        return failure("Bridge did not confirm the download");
    }
    let Some(path) = obj.get("path").and_then(Value::as_str) else {
        return failure("Invalid bridge response");
    };
    if !path.starts_with('/') {
        return failure("Invalid bridge response");
    }
    json!({"success": true, "message": "Media downloaded", "path": path})
}

struct NoDupValue(Value);

impl<'de> Deserialize<'de> for NoDupValue {
    fn deserialize<D>(deserializer: D) -> Result<Self, D::Error>
    where
        D: Deserializer<'de>,
    {
        struct NoDupVisitor;
        impl<'de> Visitor<'de> for NoDupVisitor {
            type Value = NoDupValue;
            fn expecting(&self, formatter: &mut fmt::Formatter) -> fmt::Result {
                formatter.write_str("a JSON value")
            }
            fn visit_bool<E>(self, v: bool) -> Result<Self::Value, E> {
                Ok(NoDupValue(Value::Bool(v)))
            }
            fn visit_i64<E>(self, v: i64) -> Result<Self::Value, E> {
                Ok(NoDupValue(Value::Number(v.into())))
            }
            fn visit_u64<E>(self, v: u64) -> Result<Self::Value, E> {
                Ok(NoDupValue(Value::Number(v.into())))
            }
            fn visit_f64<E>(self, v: f64) -> Result<Self::Value, E> {
                Ok(NoDupValue(
                    serde_json::Number::from_f64(v)
                        .map(Value::Number)
                        .unwrap_or(Value::Null),
                ))
            }
            fn visit_str<E>(self, v: &str) -> Result<Self::Value, E> {
                Ok(NoDupValue(Value::String(v.to_string())))
            }
            fn visit_string<E>(self, v: String) -> Result<Self::Value, E> {
                Ok(NoDupValue(Value::String(v)))
            }
            fn visit_none<E>(self) -> Result<Self::Value, E> {
                Ok(NoDupValue(Value::Null))
            }
            fn visit_unit<E>(self) -> Result<Self::Value, E> {
                Ok(NoDupValue(Value::Null))
            }
            fn visit_seq<A>(self, mut seq: A) -> Result<Self::Value, A::Error>
            where
                A: SeqAccess<'de>,
            {
                let mut values = Vec::new();
                while let Some(NoDupValue(v)) = seq.next_element()? {
                    values.push(v);
                }
                Ok(NoDupValue(Value::Array(values)))
            }
            fn visit_map<A>(self, mut map: A) -> Result<Self::Value, A::Error>
            where
                A: MapAccess<'de>,
            {
                let mut obj = Map::new();
                while let Some(key) = map.next_key::<String>()? {
                    if obj.contains_key(&key) {
                        return Err(de::Error::custom("duplicate key"));
                    }
                    let NoDupValue(value) = map.next_value()?;
                    obj.insert(key, value);
                }
                Ok(NoDupValue(Value::Object(obj)))
            }
        }
        deserializer.deserialize_any(NoDupVisitor)
    }
}

fn parse_json_no_duplicates(raw: &[u8]) -> Option<Value> {
    serde_json::from_slice::<NoDupValue>(raw)
        .ok()
        .map(|wrapped| wrapped.0)
}

fn connection_status_tool(transport: &dyn Transport) -> Value {
    let mut base = WHATSAPP_API_BASE_URL.trim_end_matches('/');
    if let Some(stripped) = base.strip_suffix("/api") {
        base = stripped;
    }
    let url = format!("{base}/readyz");
    match http_get(transport, url, Vec::new(), 2, 2, None) {
        Ok(resp) => json!({"reachable": true, "ready": resp.status == 204}),
        Err(_) => json!({"reachable": false, "ready": false}),
    }
}

fn capabilities_tool(policy: &RuntimePolicy) -> Value {
    const PREFIX: &str = "WHATSAPP_MCP_ENABLE_";
    let mut enabled = BTreeSet::new();
    match policy {
        Some(values) => {
            for (key, value) in values {
                if let Some(suffix) = key.strip_prefix(PREFIX) {
                    if !suffix.is_empty() && value == "1" {
                        enabled.insert(suffix.to_lowercase());
                    }
                }
            }
        }
        None => {
            for (key, value) in std::env::vars() {
                if let Some(suffix) = key.strip_prefix(PREFIX) {
                    if !suffix.is_empty() && value == "1" {
                        enabled.insert(suffix.to_lowercase());
                    }
                }
            }
        }
    }
    json!({"enabled": enabled.into_iter().collect::<Vec<_>>()})
}

fn action_status_tool(
    policy: &RuntimePolicy,
    transport: &dyn Transport,
    approval_id: &str,
) -> Value {
    if !valid_approval_id(approval_id) {
        return json!({"status": "unavailable"});
    }
    if !token_configured(policy) {
        return json!({"status": "unavailable"});
    }
    let token = policy_get(policy, "WHATSAPP_MCP_BRIDGE_TOKEN");
    let headers = vec![("Authorization".to_string(), format!("Bearer {token}"))];
    let url = format!(
        "{}/action-status?id={}",
        WHATSAPP_API_BASE_URL.trim_end_matches('/'),
        approval_id
    );
    let resp = match http_get(transport, url, headers, 2, 2, Some(MAX_DIAGNOSTIC_BYTES)) {
        Ok(r) => r,
        Err(_) => return json!({"status": "unavailable"}),
    };
    if resp.status != 200 {
        return json!({"status": "unavailable"});
    }
    let Some(body) = resp.body.as_ref() else {
        return json!({"status": "unavailable"});
    };
    if body.len() > MAX_DIAGNOSTIC_BYTES {
        return json!({"status": "unavailable"});
    }
    let Some(payload) = parse_json_no_duplicates(body) else {
        return json!({"status": "unavailable"});
    };
    let Some(obj) = payload.as_object() else {
        return json!({"status": "unavailable"});
    };
    if obj.len() != 1 || !obj.contains_key("status") {
        return json!({"status": "unavailable"});
    }
    let Some(status) = obj.get("status").and_then(Value::as_str) else {
        return json!({"status": "unavailable"});
    };
    if !matches!(
        status,
        "pending_approval"
            | "in_progress"
            | "approved"
            | "denied"
            | "expired"
            | "failed"
            | "unknown_delivery"
            | "not_found"
    ) {
        return json!({"status": "unavailable"});
    }
    json!({"status": status})
}

fn args_object(args: &Value) -> Result<&Map<String, Value>, String> {
    args.as_object()
        .ok_or_else(|| "Invalid arguments".to_string())
}

fn required_string(
    args: &Map<String, Value>,
    key: &str,
    min_chars: usize,
    max_chars: usize,
) -> Result<String, String> {
    let value = args
        .get(key)
        .and_then(Value::as_str)
        .ok_or_else(|| "Invalid arguments".to_string())?;
    let count = value.chars().count();
    if count < min_chars || count > max_chars {
        return Err("Invalid arguments".to_string());
    }
    Ok(value.to_string())
}

fn optional_nullable_string(
    args: &Map<String, Value>,
    key: &str,
    min_chars: usize,
    max_chars: usize,
) -> Result<Option<String>, String> {
    match args.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(Value::String(value)) => {
            let count = value.chars().count();
            if count < min_chars || count > max_chars {
                return Err("Invalid arguments".to_string());
            }
            Ok(Some(value.clone()))
        }
        Some(_) => Err("Invalid arguments".to_string()),
    }
}

fn optional_strict_bool(
    args: &Map<String, Value>,
    key: &str,
    default: bool,
) -> Result<bool, String> {
    match args.get(key) {
        None => Ok(default),
        Some(Value::Bool(value)) => Ok(*value),
        Some(_) => Err("Invalid arguments".to_string()),
    }
}

fn required_string_list(
    args: &Map<String, Value>,
    key: &str,
    min_items: usize,
    max_items: usize,
    min_chars: usize,
    max_chars: usize,
) -> Result<Vec<String>, String> {
    let array = args
        .get(key)
        .and_then(Value::as_array)
        .ok_or_else(|| "Invalid arguments".to_string())?;
    if array.len() < min_items || array.len() > max_items {
        return Err("Invalid arguments".to_string());
    }
    let mut values = Vec::with_capacity(array.len());
    for item in array {
        let value = item
            .as_str()
            .ok_or_else(|| "Invalid arguments".to_string())?;
        let count = value.chars().count();
        if count < min_chars || count > max_chars {
            return Err("Invalid arguments".to_string());
        }
        values.push(value.to_string());
    }
    Ok(values)
}

fn dispatch(
    name: &str,
    args: &Value,
    policy: &RuntimePolicy,
    transport: &dyn Transport,
) -> Result<Value, String> {
    let obj = args_object(args)?;
    match name {
        "send_message" => {
            let recipient = required_string(obj, "recipient", 1, 128)?;
            let message = required_string(obj, "message", 1, 4096)?;
            let reply = optional_nullable_string(obj, "reply_to_message_id", 1, 128)?;
            let mention_all = optional_strict_bool(obj, "mention_all", false)?;
            let idempotency = optional_nullable_string(obj, "idempotency_key", 16, 64)?;
            if let Some(key) = &idempotency {
                if !fullmatch(IDEMPOTENCY_KEY, key) {
                    return Err("Invalid arguments".to_string());
                }
            }
            Ok(send_message_tool(
                policy,
                transport,
                &recipient,
                &message,
                reply.as_deref(),
                mention_all,
                idempotency.as_deref(),
            ))
        }
        "send_reaction" => {
            let chat_jid = required_string(obj, "chat_jid", 1, 128)?;
            let message_id = required_string(obj, "message_id", 1, 128)?;
            let emoji = required_string(obj, "emoji", 1, 64)?;
            Ok(send_reaction_tool(
                policy,
                transport,
                &chat_jid,
                &message_id,
                &emoji,
            ))
        }
        "edit_message" => {
            let chat_jid = required_string(obj, "chat_jid", 1, 128)?;
            let message_id = required_string(obj, "message_id", 1, 128)?;
            let message = required_string(obj, "message", 1, 4096)?;
            Ok(edit_message_tool(
                policy,
                transport,
                &chat_jid,
                &message_id,
                &message,
            ))
        }
        "revoke_message" => {
            let chat_jid = required_string(obj, "chat_jid", 1, 128)?;
            let message_id = required_string(obj, "message_id", 1, 128)?;
            Ok(revoke_message_tool(
                policy,
                transport,
                &chat_jid,
                &message_id,
            ))
        }
        "mark_read" => {
            let chat_jid = required_string(obj, "chat_jid", 1, 128)?;
            let message_ids = required_string_list(obj, "message_ids", 1, 50, 1, 128)?;
            Ok(mark_read_tool(policy, transport, &chat_jid, &message_ids))
        }
        "send_file" => {
            let recipient = required_string(obj, "recipient", 1, 128)?;
            let media_path = required_string(obj, "media_path", 1, 4096)?;
            let caption = optional_nullable_string(obj, "caption", 0, 1024)?;
            Ok(send_media_tool(
                policy,
                transport,
                &recipient,
                &media_path,
                None,
                caption.as_deref(),
            ))
        }
        "send_audio_message" => {
            let recipient = required_string(obj, "recipient", 1, 128)?;
            let media_path = required_string(obj, "media_path", 1, 4096)?;
            Ok(send_media_tool(
                policy,
                transport,
                &recipient,
                &media_path,
                Some("audio"),
                None,
            ))
        }
        "download_media" => {
            let message_id = required_string(obj, "message_id", 1, 128)?;
            let chat_jid = required_string(obj, "chat_jid", 1, 128)?;
            Ok(download_media_tool(
                policy,
                transport,
                &message_id,
                &chat_jid,
            ))
        }
        "get_group_info" => {
            let chat_jid = required_string(obj, "chat_jid", 1, 128)?;
            Ok(group_info_tool(policy, transport, &chat_jid))
        }
        "get_profile_picture" => {
            let jid = required_string(obj, "jid", 1, 128)?;
            let preview = optional_strict_bool(obj, "preview", true)?;
            Ok(profile_picture_tool(policy, transport, &jid, preview))
        }
        "get_connection_status" => Ok(connection_status_tool(transport)),
        "get_capabilities" => Ok(capabilities_tool(policy)),
        "get_action_status" => {
            let approval_id = required_string(obj, "approval_id", 1, 128)?;
            Ok(action_status_tool(policy, transport, &approval_id))
        }
        _ => Err("Unknown tool".to_string()),
    }
}

pub fn call(name: &str, args: &Value) -> Result<Value, String> {
    let policy = load_runtime_policy();
    dispatch(name, args, &policy, &RealTransport)
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;
    use std::cell::RefCell;
    use std::collections::VecDeque;
    use std::fs::File;
    use std::io::{BufRead, BufReader, Read, Write};
    use std::net::{Shutdown, TcpListener, TcpStream};
    use std::os::unix::fs::PermissionsExt;
    use std::sync::mpsc;
    use std::thread;
    use std::time::Instant;
    use tempfile::TempDir;

    struct MockTransport {
        responses: RefCell<VecDeque<Result<HttpResponse, HttpError>>>,
        requests: RefCell<Vec<HttpRequest>>,
    }

    impl MockTransport {
        fn new(responses: Vec<HttpResponse>) -> Self {
            Self {
                responses: RefCell::new(responses.into_iter().map(Ok).collect()),
                requests: RefCell::new(Vec::new()),
            }
        }
        fn with_results(responses: Vec<Result<HttpResponse, HttpError>>) -> Self {
            Self {
                responses: RefCell::new(responses.into()),
                requests: RefCell::new(Vec::new()),
            }
        }
    }

    impl Transport for MockTransport {
        fn send(&self, req: &HttpRequest) -> Result<HttpResponse, HttpError> {
            self.requests.borrow_mut().push(req.clone());
            self.responses
                .borrow_mut()
                .pop_front()
                .unwrap_or(Err(HttpError::Request))
        }
    }

    fn http_response(status: u16, body: Value) -> HttpResponse {
        HttpResponse {
            status,
            body: Some(serde_json::to_vec(&body).unwrap()),
            too_large: false,
        }
    }

    fn policy(entries: &[(&str, &str)]) -> RuntimePolicy {
        let mut map = HashMap::new();
        for (key, value) in entries {
            map.insert((*key).to_string(), (*value).to_string());
        }
        Some(map)
    }

    const TOKEN_VALUE: &str = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef";

    fn enabled_policy(enable: &str) -> RuntimePolicy {
        policy(&[
            (enable, "1"),
            ("WHATSAPP_MCP_BRIDGE_TOKEN", TOKEN_VALUE),
            (
                "WHATSAPP_MCP_ALLOWED_RECIPIENTS",
                "15550001111@s.whatsapp.net,12345-67890@g.us",
            ),
        ])
    }

    fn tool(name: &str, args: Value, policy: &RuntimePolicy, mock: &MockTransport) -> Value {
        dispatch(name, &args, policy, mock).expect("dispatch")
    }

    struct LoopbackTransport {
        port: u16,
    }

    impl Transport for LoopbackTransport {
        fn send(&self, req: &HttpRequest) -> Result<HttpResponse, HttpError> {
            let mut rewritten = req.clone();
            let rest = rewritten
                .url
                .strip_prefix("http://127.0.0.1:8080")
                .ok_or(HttpError::Request)?
                .to_string();
            rewritten.url = format!("http://127.0.0.1:{}{}", self.port, rest);
            RealTransport.send(&rewritten)
        }
    }

    #[derive(Clone, Debug)]
    struct CapturedRequest {
        method: String,
        path: String,
        headers: HashMap<String, String>,
        body: Vec<u8>,
    }

    fn read_loopback_request(stream: &mut TcpStream) -> CapturedRequest {
        let mut reader = BufReader::new(stream.try_clone().expect("clone loopback stream"));
        let mut request_line = String::new();
        reader
            .read_line(&mut request_line)
            .expect("read request line");
        let mut parts = request_line.trim_end().split_whitespace();
        let method = parts.next().expect("request method").to_string();
        let path = parts.next().expect("request path").to_string();
        let mut headers = HashMap::new();
        loop {
            let mut line = String::new();
            reader.read_line(&mut line).expect("read request header");
            let line = line.trim_end_matches(['\r', '\n']);
            if line.is_empty() {
                break;
            }
            if let Some((name, value)) = line.split_once(':') {
                headers.insert(name.trim().to_ascii_lowercase(), value.trim().to_string());
            }
        }
        let length = headers
            .get("content-length")
            .and_then(|value| value.parse::<usize>().ok())
            .unwrap_or(0);
        let mut body = vec![0u8; length];
        if length > 0 {
            reader.read_exact(&mut body).expect("read request body");
        }
        CapturedRequest {
            method,
            path,
            headers,
            body,
        }
    }

    fn write_loopback_response(
        stream: &mut TcpStream,
        status: u16,
        reason: &str,
        headers: &[(&str, &str)],
        body: &[u8],
    ) {
        let mut head = format!(
            "HTTP/1.1 {status} {reason}\r\nContent-Length: {}\r\nConnection: close\r\n",
            body.len()
        );
        for (name, value) in headers {
            head.push_str(&format!("{name}: {value}\r\n"));
        }
        head.push_str("\r\n");
        let _ = stream.write_all(head.as_bytes());
        let _ = stream.write_all(body);
        let _ = stream.flush();
    }

    fn spawn_loopback_server<F>(
        handler: F,
    ) -> (
        u16,
        mpsc::Receiver<CapturedRequest>,
        thread::JoinHandle<usize>,
    )
    where
        F: FnOnce(&CapturedRequest, &mut TcpStream, u16) + Send + 'static,
    {
        let listener = TcpListener::bind("127.0.0.1:0").expect("bind ephemeral loopback");
        let port = listener.local_addr().expect("local addr").port();
        let (tx, rx) = mpsc::channel();
        let handle = thread::spawn(move || {
            let mut count = 0usize;
            if let Ok((mut stream, _)) = listener.accept() {
                count = 1;
                let request = read_loopback_request(&mut stream);
                let _ = tx.send(request.clone());
                handler(&request, &mut stream, port);
                let _ = stream.flush();
            }
            listener
                .set_nonblocking(true)
                .expect("nonblocking listener");
            let deadline = Instant::now() + Duration::from_millis(250);
            while Instant::now() < deadline {
                match listener.accept() {
                    Ok((stream, _)) => {
                        count += 1;
                        drop(stream);
                    }
                    Err(error) if error.kind() == std::io::ErrorKind::WouldBlock => {
                        thread::sleep(Duration::from_millis(10));
                    }
                    Err(_) => break,
                }
            }
            count
        });
        (port, rx, handle)
    }

    #[test]
    fn policy_file_parses_exact_expected_keys_and_fails_closed_on_malformed() {
        let dir = TempDir::new().unwrap();
        let path = dir.path().join("policy.env");
        let write_policy = |bytes: &[u8]| {
            std::fs::write(&path, bytes).unwrap();
            std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o600)).unwrap();
        };
        write_policy(
            b"# synthetic policy\n\nWHATSAPP_MCP_ENABLE_TEXT_SEND=1\n  WHATSAPP_MCP_ALLOWED_RECIPIENTS = 15550001111@s.whatsapp.net,12345-67890@g.us  \nWHATSAPP_MCP_BRIDGE_TOKEN=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\n",
        );
        let parsed = parse_policy_file(path.to_str().unwrap());
        let mut expected = HashMap::new();
        expected.insert("WHATSAPP_MCP_ENABLE_TEXT_SEND".to_string(), "1".to_string());
        expected.insert(
            "WHATSAPP_MCP_ALLOWED_RECIPIENTS".to_string(),
            "15550001111@s.whatsapp.net,12345-67890@g.us".to_string(),
        );
        expected.insert(
            "WHATSAPP_MCP_BRIDGE_TOKEN".to_string(),
            TOKEN_VALUE.to_string(),
        );
        assert_eq!(parsed, expected);

        let malformed: Vec<Vec<u8>> = vec![
            b"NOT A LINE\n".to_vec(),
            b"=value\n".to_vec(),
            b"lowercase_key=value\n".to_vec(),
            b"WHATSAPP_MCP_BRIDGE_TOKEN=bad\x01value\n".to_vec(),
            b"WHATSAPP_MCP_BRIDGE_TOKEN=ok\nBROKEN\n".to_vec(),
            b"WHATSAPP_MCP_BRIDGE_TOKEN=ok\nWHATSAPP_MCP_ENABLE_TEXT_SEND=bad\x7fvalue\n".to_vec(),
            vec![0xff, 0xfe, 0x00],
            vec![b'X'; POLICY_MAX_BYTES + 1],
        ];
        for (index, body) in malformed.iter().enumerate() {
            write_policy(body);
            assert!(
                parse_policy_file(path.to_str().unwrap()).is_empty(),
                "malformed policy case {index} was accepted"
            );
        }
    }

    #[test]
    fn real_transport_loopback_send_message_headers_and_request_shape() {
        let (port, requests, handle) = spawn_loopback_server(|_, stream, _| {
            write_loopback_response(
                stream,
                200,
                "OK",
                &[("Content-Type", "application/json")],
                br#"{"success":true,"message_id":"MSG-1"}"#,
            );
        });
        let p = enabled_policy("WHATSAPP_MCP_ENABLE_TEXT_SEND");
        let value = send_message_tool(
            &p,
            &LoopbackTransport { port },
            "12345-67890@g.us",
            "hello there",
            Some("ABC_1"),
            true,
            Some("abcdefghijklmnop"),
        );
        assert_eq!(
            value,
            json!({"success": true, "message": "Message sent", "status": "sent", "message_id": "MSG-1"})
        );
        let request = requests
            .recv_timeout(Duration::from_secs(2))
            .expect("captured post request");
        assert_eq!(handle.join().unwrap(), 1);
        assert_eq!(request.method, "POST");
        assert_eq!(request.path, "/api/send");
        assert_eq!(
            request.headers.get("authorization").map(String::as_str),
            Some(format!("Bearer {TOKEN_VALUE}").as_str())
        );
        assert_eq!(
            request.headers.get("idempotency-key").map(String::as_str),
            Some("abcdefghijklmnop")
        );
        assert!(
            request
                .headers
                .get("content-type")
                .is_some_and(|value| value.starts_with("application/json"))
        );
        let body: Value = serde_json::from_slice(&request.body).expect("json request body");
        assert_eq!(
            body,
            json!({
                "recipient": "12345-67890@g.us",
                "message": "hello there",
                "reply_to_message_id": "ABC_1",
                "mention_all": true
            })
        );
    }

    #[test]
    fn real_transport_loopback_does_not_follow_redirects_or_retry_disconnects() {
        let (port, requests, handle) = spawn_loopback_server(|_, stream, port| {
            let location = format!("http://127.0.0.1:{port}/redirected");
            write_loopback_response(
                stream,
                302,
                "Found",
                &[("Location", location.as_str())],
                b"",
            );
        });
        let p = enabled_policy("WHATSAPP_MCP_ENABLE_TEXT_SEND");
        let value = send_message_tool(
            &p,
            &LoopbackTransport { port },
            "15550001111@s.whatsapp.net",
            "hello",
            None,
            false,
            None,
        );
        let _ = requests
            .recv_timeout(Duration::from_secs(2))
            .expect("captured redirect request");
        assert_eq!(handle.join().unwrap(), 1);
        assert_eq!(value["status"], "unknown_delivery");
        assert_eq!(
            value["message"],
            "Bridge failed to confirm delivery (HTTP 302); delivery may be unknown"
        );

        let (port, requests, handle) = spawn_loopback_server(|_, stream, _| {
            let _ = stream.shutdown(Shutdown::Both);
        });
        let value = send_message_tool(
            &p,
            &LoopbackTransport { port },
            "15550001111@s.whatsapp.net",
            "hello",
            None,
            false,
            None,
        );
        let _ = requests
            .recv_timeout(Duration::from_secs(2))
            .expect("captured disconnected request");
        assert_eq!(
            handle.join().unwrap(),
            1,
            "POST must not be retried on disconnect"
        );
        assert_eq!(value["status"], "unknown_delivery");
        assert_eq!(
            value["message"],
            "Bridge request failed; delivery may be unknown"
        );
    }

    #[test]
    fn real_transport_loopback_bounds_oversize_and_sanitizes_malformed_json() {
        let oversize = vec![b'x'; 4096];
        let (port, requests, handle) = spawn_loopback_server(move |_, stream, _| {
            write_loopback_response(
                stream,
                200,
                "OK",
                &[("Content-Type", "application/json")],
                &oversize,
            );
        });
        let response = perform_http(
            &RealTransport,
            HttpRequest {
                method: "POST",
                url: format!("http://127.0.0.1:{port}/bounded"),
                headers: vec![],
                json_body: Some(json!({"synthetic": true})),
                connect_timeout: Duration::from_secs(2),
                read_timeout: Duration::from_secs(2),
                max_body: Some(1024),
            },
        )
        .expect("bounded loopback response");
        assert_eq!(response.status, 200);
        assert!(response.too_large);
        assert!(response.body.is_none());
        let _ = requests
            .recv_timeout(Duration::from_secs(2))
            .expect("captured bounded request");
        assert_eq!(handle.join().unwrap(), 1);

        let p = enabled_policy("WHATSAPP_MCP_ENABLE_TEXT_SEND");
        let (port, requests, handle) = spawn_loopback_server(|_, stream, _| {
            let body = format!("{{\"success\":true,\"pad\":\"{}\"}}", "x".repeat(70_000));
            write_loopback_response(
                stream,
                200,
                "OK",
                &[("Content-Type", "application/json")],
                body.as_bytes(),
            );
        });
        let value = send_message_tool(
            &p,
            &LoopbackTransport { port },
            "15550001111@s.whatsapp.net",
            "hello",
            None,
            false,
            None,
        );
        let _ = requests
            .recv_timeout(Duration::from_secs(2))
            .expect("captured oversize tool request");
        assert_eq!(handle.join().unwrap(), 1);
        assert_eq!(value["status"], "unknown_delivery");
        assert_eq!(
            value["message"],
            "Invalid bridge response; delivery may be unknown"
        );

        let (port, requests, handle) = spawn_loopback_server(|_, stream, _| {
            write_loopback_response(
                stream,
                200,
                "OK",
                &[("Content-Type", "application/json")],
                b"not-json SECRET_MARKER",
            );
        });
        let value = send_message_tool(
            &p,
            &LoopbackTransport { port },
            "15550001111@s.whatsapp.net",
            "hello",
            None,
            false,
            None,
        );
        let _ = requests
            .recv_timeout(Duration::from_secs(2))
            .expect("captured malformed response request");
        assert_eq!(handle.join().unwrap(), 1);
        assert_eq!(value["status"], "unknown_delivery");
        assert_eq!(
            value["message"],
            "Invalid bridge response; delivery may be unknown"
        );
        let rendered = value.to_string();
        assert!(!rendered.contains("SECRET_MARKER"));
        assert!(!rendered.contains("not-json"));
    }

    #[test]
    fn policy_file_rejects_bad_permissions_relative_and_symlink() {
        let dir = TempDir::new().unwrap();
        let path = dir.path().join("policy.env");
        let mut file = File::create(&path).unwrap();
        writeln!(file, "WHATSAPP_MCP_ENABLE_TEXT_SEND=1").unwrap();
        std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o600)).unwrap();
        let parsed = parse_policy_file(path.to_str().unwrap());
        assert_eq!(
            parsed
                .get("WHATSAPP_MCP_ENABLE_TEXT_SEND")
                .map(String::as_str),
            Some("1")
        );
        assert!(parse_policy_file("relative.env").is_empty());
        std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o644)).unwrap();
        assert!(parse_policy_file(path.to_str().unwrap()).is_empty());
        std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o600)).unwrap();
        let link = dir.path().join("link.env");
        std::os::unix::fs::symlink(&path, &link).unwrap();
        assert!(parse_policy_file(link.to_str().unwrap()).is_empty());
    }

    #[test]
    fn policy_file_rejects_fifo_without_blocking() {
        let dir = TempDir::new().unwrap();
        let path = dir.path().join("policy.fifo");
        let status = std::process::Command::new("mkfifo")
            .arg(&path)
            .status()
            .expect("mkfifo available");
        assert!(status.success());
        assert!(parse_policy_file(path.to_str().unwrap()).is_empty());
    }

    #[test]
    fn capabilities_lists_sorted_enabled_suffixes() {
        let p = policy(&[
            ("WHATSAPP_MCP_ENABLE_TEXT_SEND", "1"),
            ("WHATSAPP_MCP_ENABLE_MEDIA_SEND", "1"),
            ("WHATSAPP_MCP_ENABLE_OFF", "0"),
            ("WHATSAPP_MCP_ENABLE_", "1"),
        ]);
        let value = tool(
            "get_capabilities",
            json!({}),
            &p,
            &MockTransport::new(vec![]),
        );
        assert_eq!(value, json!({"enabled": ["media_send", "text_send"]}));
    }

    #[test]
    fn connection_status_ready_and_unreachable() {
        let mock = MockTransport::new(vec![HttpResponse {
            status: 204,
            body: None,
            too_large: false,
        }]);
        let value = tool("get_connection_status", json!({}), &policy(&[]), &mock);
        assert_eq!(value, json!({"reachable": true, "ready": true}));
        assert_eq!(
            mock.requests.borrow()[0].url,
            "http://127.0.0.1:8080/readyz"
        );
        let mock_err = MockTransport::with_results(vec![Err(HttpError::Request)]);
        let value = tool("get_connection_status", json!({}), &policy(&[]), &mock_err);
        assert_eq!(value, json!({"reachable": false, "ready": false}));
    }

    #[test]
    fn action_status_requires_token_and_rejects_duplicate_or_extra_keys() {
        let p = policy(&[("WHATSAPP_MCP_BRIDGE_TOKEN", TOKEN_VALUE)]);
        let approval = "apr_0123456789abcdef";
        let mock = MockTransport::new(vec![http_response(200, json!({"status": "approved"}))]);
        let value = tool(
            "get_action_status",
            json!({"approval_id": approval}),
            &p,
            &mock,
        );
        assert_eq!(value, json!({"status": "approved"}));
        let req = &mock.requests.borrow()[0];
        assert_eq!(
            req.url,
            format!("http://127.0.0.1:8080/api/action-status?id={approval}")
        );
        assert_eq!(
            req.headers,
            vec![("Authorization".to_string(), format!("Bearer {TOKEN_VALUE}"))]
        );

        for body in [
            "{\"status\":\"approved\",\"status\":\"approved\"}",
            "{\"status\":\"approved\",\"extra\":1}",
            "{\"status\":\"bogus\"}",
        ] {
            let mock = MockTransport::new(vec![HttpResponse {
                status: 200,
                body: Some(body.as_bytes().to_vec()),
                too_large: false,
            }]);
            let value = tool(
                "get_action_status",
                json!({"approval_id": approval}),
                &p,
                &mock,
            );
            assert_eq!(value, json!({"status": "unavailable"}));
        }
        let mock = MockTransport::new(vec![HttpResponse {
            status: 200,
            body: Some(vec![b'x'; 1025]),
            too_large: false,
        }]);
        let value = tool(
            "get_action_status",
            json!({"approval_id": approval}),
            &p,
            &mock,
        );
        assert_eq!(value, json!({"status": "unavailable"}));
    }

    #[test]
    fn send_message_policy_idempotency_and_response_mapping() {
        let p = enabled_policy("WHATSAPP_MCP_ENABLE_TEXT_SEND");
        let args = json!({
            "recipient": "15550001111@s.whatsapp.net",
            "message": "hello",
            "idempotency_key": "abcdefghijklmnop",
            "reply_to_message_id": "ABC_1"
        });
        let mock = MockTransport::new(vec![http_response(
            200,
            json!({"success": true, "message_id": "MSG-1"}),
        )]);
        let value = tool("send_message", args.clone(), &p, &mock);
        assert_eq!(
            value,
            json!({"success": true, "message": "Message sent", "status": "sent", "message_id": "MSG-1"})
        );
        let req = &mock.requests.borrow()[0];
        assert_eq!(req.url, "http://127.0.0.1:8080/api/send");
        assert!(req.headers.contains(&(
            "Idempotency-Key".to_string(),
            "abcdefghijklmnop".to_string()
        )));
        assert_eq!(
            req.json_body.as_ref().unwrap()["recipient"],
            "15550001111@s.whatsapp.net"
        );

        let denied = policy(&[("WHATSAPP_MCP_ENABLE_TEXT_SEND", "0")]);
        let value = tool(
            "send_message",
            args.clone(),
            &denied,
            &MockTransport::new(vec![]),
        );
        assert_eq!(
            value,
            json!({"success": false, "message": "Text sending is disabled", "status": "rejected"})
        );

        let pending_id = "apr_0123456789abcdef";
        let mock = MockTransport::new(vec![http_response(
            202,
            json!({"status": "pending_approval", "approval_id": pending_id}),
        )]);
        let value = tool("send_message", args.clone(), &p, &mock);
        assert_eq!(value["status"], "pending_approval");
        assert_eq!(value["approval_id"], pending_id);
        assert!(
            value["message"]
                .as_str()
                .unwrap()
                .contains("whatsapp-ops approve")
        );

        let mock = MockTransport::new(vec![http_response(
            409,
            json!({"success": false, "status": "idempotency_conflict"}),
        )]);
        let value = tool("send_message", args.clone(), &p, &mock);
        assert_eq!(value["status"], "rejected");
        assert_eq!(value["message"], "Idempotency key conflict");

        assert!(
            dispatch(
                "send_message",
                &json!({"recipient": "x", "message": "hello", "mention_all": "yes"}),
                &p,
                &MockTransport::new(vec![])
            )
            .is_err()
        );
    }

    #[test]
    fn reaction_emoji_rejects_forbidden_unicode_categories() {
        assert!(valid_reaction_emoji("👍"));
        assert!(valid_reaction_emoji("👨‍👩‍👧‍👦"));
        assert!(!valid_reaction_emoji("\u{0000}"));
        assert!(!valid_reaction_emoji("a\u{200b}b"));
        assert!(!valid_reaction_emoji("a\u{e000}b"));
        assert!(!valid_reaction_emoji("a\u{0378}b"));
    }

    #[test]
    fn reaction_and_action_validation_and_mapping() {
        let p = enabled_policy("WHATSAPP_MCP_ENABLE_REACTION_SEND");
        let args =
            json!({"chat_jid": "15550001111@s.whatsapp.net", "message_id": "msg1", "emoji": "👍"});
        let mock = MockTransport::new(vec![http_response(200, json!({"success": true}))]);
        let value = tool("send_reaction", args.clone(), &p, &mock);
        assert_eq!(value, json!({"success": true, "message": "Reaction sent"}));
        let mock = MockTransport::new(vec![http_response(
            409,
            json!({"message": "Message target is not eligible"}),
        )]);
        let value = tool("send_reaction", args, &p, &mock);
        assert_eq!(
            value,
            json!({"success": false, "message": "Message target is not eligible"})
        );

        let edit_policy = enabled_policy("WHATSAPP_MCP_ENABLE_MESSAGE_EDIT");
        let edit_args = json!({"chat_jid": "15550001111@s.whatsapp.net", "message_id": " msg1 ", "message": " new "});
        let mock = MockTransport::new(vec![http_response(200, json!({"success": true}))]);
        let value = tool("edit_message", edit_args, &edit_policy, &mock);
        assert_eq!(value, json!({"success": true, "message": "Message edited"}));
        let req = &mock.requests.borrow()[0];
        assert_eq!(req.json_body.as_ref().unwrap()["message_id"], "msg1");
        assert_eq!(req.json_body.as_ref().unwrap()["message"], "new");

        let read_policy = enabled_policy("WHATSAPP_MCP_ENABLE_MARK_READ");
        let read_args = json!({"chat_jid": "12345-67890@g.us", "message_ids": [" a ", "b", "a"]});
        let mock = MockTransport::new(vec![http_response(200, json!({"success": true}))]);
        let value = tool("mark_read", read_args, &read_policy, &mock);
        assert_eq!(
            value,
            json!({"success": true, "message": "Messages marked read"})
        );
        let req = &mock.requests.borrow()[0];
        assert_eq!(
            req.json_body.as_ref().unwrap()["message_ids"],
            json!(["a", "b"])
        );
    }

    #[test]
    fn media_send_download_and_policy_checks() {
        let p = enabled_policy("WHATSAPP_MCP_ENABLE_MEDIA_SEND");
        let args = json!({"recipient": "15550001111@s.whatsapp.net", "media_path": "a/b.txt", "caption": "hi"});
        let mock = MockTransport::new(vec![http_response(200, json!({"success": true}))]);
        let value = tool("send_file", args.clone(), &p, &mock);
        assert_eq!(value, json!({"success": true, "message": "Media sent"}));
        for bad in ["../x", "/x", "a//b", "a\\b", "C:x", "a/./b", "a/\u{1}"] {
            let value = tool(
                "send_file",
                json!({"recipient": "15550001111@s.whatsapp.net", "media_path": bad}),
                &p,
                &MockTransport::new(vec![]),
            );
            assert_eq!(
                value,
                json!({"success": false, "message": "Invalid media path"})
            );
        }
        let mock = MockTransport::new(vec![http_response(
            413,
            json!({"message": "Media file is too large"}),
        )]);
        let value = tool("send_file", args, &p, &mock);
        assert_eq!(
            value,
            json!({"success": false, "message": "Media file is too large"})
        );

        let dl_policy = enabled_policy("WHATSAPP_MCP_ENABLE_MEDIA_DOWNLOAD");
        let mock = MockTransport::new(vec![http_response(
            200,
            json!({"success": true, "path": "/tmp/x"}),
        )]);
        let value = tool(
            "download_media",
            json!({"message_id": "m1", "chat_jid": "15550001111@s.whatsapp.net"}),
            &dl_policy,
            &mock,
        );
        assert_eq!(
            value,
            json!({"success": true, "message": "Media downloaded", "path": "/tmp/x"})
        );
    }

    #[test]
    fn group_info_and_profile_picture_validation() {
        let p = enabled_policy("WHATSAPP_MCP_ENABLE_GROUP_INFO");
        let group = json!({
            "jid": "12345-67890@g.us",
            "name": "G",
            "topic": "T",
            "owner_jid": "15550001111@s.whatsapp.net",
            "created_at": "2026",
            "participant_count": 1,
            "participants": [{"jid": "15550001111@s.whatsapp.net", "is_admin": false, "is_super_admin": false}],
            "truncated": false
        });
        let mock = MockTransport::new(vec![http_response(
            200,
            json!({"success": true, "group": group}),
        )]);
        let value = tool(
            "get_group_info",
            json!({"chat_jid": "12345-67890@g.us"}),
            &p,
            &mock,
        );
        assert_eq!(value["success"], true);
        assert_eq!(value["group"]["participant_count"], 1);

        let pp_policy = enabled_policy("WHATSAPP_MCP_ENABLE_PROFILE_PICTURE");
        let mock = MockTransport::new(vec![http_response(
            200,
            json!({"success": true, "jid": "15550001111@s.whatsapp.net", "has_picture": true, "status": "available", "id": "p1", "direct_path": "/v/t45"}),
        )]);
        let value = tool(
            "get_profile_picture",
            json!({"jid": "15550001111@s.whatsapp.net"}),
            &pp_policy,
            &mock,
        );
        assert_eq!(value["success"], true);
        assert_eq!(value["message"], "Profile picture retrieved");
        assert_eq!(value["id"], "p1");
        let mock = MockTransport::new(vec![http_response(
            200,
            json!({"success": true, "jid": "15550001111@s.whatsapp.net", "has_picture": true, "status": "available", "direct_path": "http://evil"}),
        )]);
        let value = tool(
            "get_profile_picture",
            json!({"jid": "15550001111@s.whatsapp.net"}),
            &pp_policy,
            &mock,
        );
        assert_eq!(
            value,
            json!({"success": false, "message": "Invalid bridge response"})
        );
    }

    #[test]
    fn invalid_arguments_and_size_limits_do_not_send() {
        let p = enabled_policy("WHATSAPP_MCP_ENABLE_TEXT_SEND");
        let mock = MockTransport::new(vec![]);
        assert!(
            dispatch(
                "send_message",
                &json!({"recipient": "15550001111@s.whatsapp.net", "message": ""}),
                &p,
                &mock
            )
            .is_err()
        );
        assert!(
            dispatch(
                "send_message",
                &json!({"recipient": "15550001111@s.whatsapp.net", "message": "a".repeat(4097)}),
                &p,
                &mock
            )
            .is_err()
        );
        assert!(
            dispatch(
                "mark_read",
                &json!({"chat_jid": "15550001111@s.whatsapp.net", "message_ids": []}),
                &p,
                &mock
            )
            .is_err()
        );
        assert!(mock.requests.borrow().is_empty());
    }
}
