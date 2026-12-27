//! Opt-in local FTS5 search over the read-only WhatsApp message store.
//!
//! The source database is never modified.  A separate SQLite database owns
//! only the derived full-text index, row metadata, and source-state metadata.

use regex::Regex;
use rusqlite::types::ValueRef;
use rusqlite::{Connection, OpenFlags, OptionalExtension, params};
use serde_json::Value;
use std::collections::{HashMap, HashSet};
use std::ffi::{OsStr, OsString};
use std::fs::{self, File, OpenOptions};
use std::io::{ErrorKind, Read};
use std::os::unix::fs::{DirBuilderExt, MetadataExt, OpenOptionsExt, PermissionsExt};
use std::path::{Component, Path, PathBuf};
use std::sync::OnceLock;
use std::time::Duration as StdDuration;

const FTS_DB_ENV: &str = "WHATSAPP_MCP_FTS_DB_PATH";
const DATA_DIR_ENV: &str = "WHATSAPP_MCP_DATA_DIR";
const DEFAULT_MAX_CHARS: i64 = 12_000;
const MAX_MAX_CHARS: i64 = 20_000;
const MAX_SEARCH_QUERY: usize = 512;
const MAX_TERMS: usize = 32;
const MAX_PAGE_SIZE: i64 = 50;
const MAX_PAGE: i64 = 1000;
const SCHEMA_VERSION: i64 = 1;
const CURSOR_SEQ_KEY: &str = "change_cursor_seq";
const CURSOR_NONCE_KEY: &str = "change_cursor_nonce";
const DOCUMENT_COUNT_KEY: &str = "document_count";
const MAX_INCREMENTAL_DELTAS: i64 = 1024;

#[cfg(test)]
thread_local! {
    static FULL_SOURCE_STATE_SCANS: std::cell::Cell<usize> = const { std::cell::Cell::new(0) };
}

#[cfg(test)]
fn reset_full_source_state_scans() {
    FULL_SOURCE_STATE_SCANS.with(|count| count.set(0));
}

#[cfg(test)]
fn full_source_state_scans() -> usize {
    FULL_SOURCE_STATE_SCANS.with(|count| count.get())
}

const FTS_DISABLED: &str = "FTS search is disabled";
const SOURCE_UNAVAILABLE: &str = "Message database is unavailable";
const SYNC_FAILED: &str = "FTS index sync failed";
const SEARCH_FAILED: &str = "FTS search failed";
const STALE_INDEX: &str = "FTS index is stale; run sync before searching";
const HEADER_UNAVAILABLE: &str = "Message database header is unavailable";
const ALIAS_ERROR: &str =
    "FTS index path must not alias messages.db, whatsapp.db, or their SQLite sidecars";
const SYMLINK_ERROR: &str = "FTS index path must not be a symlink or use a symlink path";
const PRIVATE_FILE_ERROR: &str = "FTS index path must be a regular non-symlink file";
const INVALID_INDEX: &str = "FTS index path does not contain a supported FTS index";
const SIDECAR_PRESENT: &str = "FTS index must not have SQLite sidecar files";
const ORPHAN_SIDECAR: &str = "FTS index sidecar exists without a derived index";
const NO_RESULTS: &str = "No messages to display.";

const SCHEMA: &str = r#"
CREATE TABLE IF NOT EXISTS fts_documents (
    doc_key TEXT PRIMARY KEY,
    message_id TEXT NOT NULL,
    chat_jid TEXT NOT NULL,
    sender_name TEXT NOT NULL,
    timestamp_key TEXT NOT NULL,
    is_from_me INTEGER NOT NULL,
    media_type TEXT NOT NULL,
    chat_name TEXT NOT NULL,
    content TEXT NOT NULL,
    fts_rowid INTEGER NOT NULL UNIQUE,
    seen INTEGER NOT NULL
);
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
    content,
    tokenize='unicode61'
);
CREATE TABLE IF NOT EXISTS fts_meta (
    key TEXT PRIMARY KEY,
    value INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS fts_documents_chat_time
    ON fts_documents(chat_jid, timestamp_key DESC, message_id);
"#;

#[derive(Clone, Debug)]
struct Config {
    fts_path: Option<PathBuf>,
    source_path: PathBuf,
    session_path: PathBuf,
}

impl Config {
    fn protected_paths(&self) -> Vec<PathBuf> {
        protected_paths_for(&self.source_path, &self.session_path)
    }
}

#[derive(Clone, Debug)]
struct SearchParams {
    terms: Vec<String>,
    chat_jid: Option<String>,
    after_key: Option<String>,
    before_key: Option<String>,
    limit: i64,
    page: i64,
    max_chars: usize,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum SourceStateError {
    HeaderUnavailable,
    Failed,
}

#[derive(Clone, Debug, PartialEq, Eq)]
struct SourceFreshness {
    source_mtime_ns: i64,
    source_size: i64,
    source_change_counter: i64,
}

impl SourceFreshness {
    fn as_meta(&self) -> HashMap<String, i64> {
        HashMap::from([
            ("source_mtime_ns".to_string(), self.source_mtime_ns),
            ("source_size".to_string(), self.source_size),
            (
                "source_change_counter".to_string(),
                self.source_change_counter,
            ),
        ])
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
struct SourceState {
    source_mtime_ns: i64,
    source_size: i64,
    source_rows: i64,
    source_max_rowid: i64,
    source_change_counter: i64,
}

impl SourceState {
    fn as_meta(&self) -> HashMap<String, i64> {
        HashMap::from([
            ("source_mtime_ns".to_string(), self.source_mtime_ns),
            ("source_size".to_string(), self.source_size),
            ("source_rows".to_string(), self.source_rows),
            ("source_max_rowid".to_string(), self.source_max_rowid),
            (
                "source_change_counter".to_string(),
                self.source_change_counter,
            ),
        ])
    }
}

struct SourceRow {
    message_id: String,
    chat_jid: String,
    sender: String,
    content: String,
    timestamp: String,
    is_from_me: bool,
    media_type: String,
    chat_name: String,
}

struct SearchRow {
    message_id: String,
    chat_jid: String,
    sender_name: String,
    timestamp_key: String,
    is_from_me: bool,
    media_type: String,
    chat_name: String,
    content: String,
}

fn fts_path_from(raw: Option<&OsStr>) -> Result<Option<PathBuf>, String> {
    let Some(raw) = raw else {
        return Ok(None);
    };
    if raw.is_empty() {
        return Ok(None);
    }
    let path = PathBuf::from(raw);
    if !path.is_absolute() {
        return Err(format!("{FTS_DB_ENV} must be absolute"));
    }
    Ok(Some(path))
}

fn source_paths_from(data_dir: Option<&OsStr>) -> Result<(PathBuf, PathBuf), String> {
    if let Some(raw) = data_dir.filter(|value| !value.is_empty()) {
        let root = PathBuf::from(raw);
        if !root.is_absolute() {
            return Err(format!("{DATA_DIR_ENV} must be absolute"));
        }
        return Ok((root.join("messages.db"), root.join("whatsapp.db")));
    }

    let manifest_dir = PathBuf::from(env!("CARGO_MANIFEST_DIR"));
    let source_path = manifest_dir
        .parent()
        .unwrap_or_else(|| Path::new(""))
        .join("whatsapp-bridge")
        .join("store")
        .join("messages.db");
    let session_path = source_path
        .parent()
        .unwrap_or_else(|| Path::new(""))
        .join("whatsapp.db");
    Ok((source_path, session_path))
}

fn load_config_from(
    fts_raw: Option<&OsStr>,
    data_raw: Option<&OsStr>,
) -> Result<Option<Config>, String> {
    let fts_path = fts_path_from(fts_raw)?;
    if fts_path.is_none() {
        return Ok(None);
    }
    let (source_path, session_path) = source_paths_from(data_raw)?;
    Ok(Some(Config {
        fts_path,
        source_path,
        session_path,
    }))
}

fn load_config() -> Result<Option<Config>, String> {
    let fts_raw = std::env::var_os(FTS_DB_ENV);
    let data_raw = std::env::var_os(DATA_DIR_ENV);
    load_config_from(fts_raw.as_deref(), data_raw.as_deref())
}

/// Return the configured absolute FTS database path, or `None` when disabled.
pub fn configured_path() -> Result<Option<PathBuf>, String> {
    let raw = std::env::var_os(FTS_DB_ENV);
    fts_path_from(raw.as_deref())
}

fn append_suffix(base: &Path, suffix: &str) -> PathBuf {
    let mut value: OsString = base.as_os_str().to_os_string();
    value.push(suffix);
    PathBuf::from(value)
}

fn protected_paths_for(source: &Path, session: &Path) -> Vec<PathBuf> {
    let mut protected = Vec::with_capacity(8);
    for base in [source, session] {
        protected.push(base.to_path_buf());
        for suffix in ["-wal", "-shm", "-journal"] {
            protected.push(append_suffix(base, suffix));
        }
    }
    protected
}

fn has_symlink_component(path: &Path) -> bool {
    let mut current = path.to_path_buf();
    loop {
        if fs::symlink_metadata(&current)
            .map(|metadata| metadata.file_type().is_symlink())
            .unwrap_or(false)
        {
            return true;
        }
        match current.parent() {
            Some(parent) if parent != current => current = parent.to_path_buf(),
            _ => return false,
        }
    }
}

fn same_file(first: &Path, second: &Path) -> bool {
    match (fs::metadata(first), fs::metadata(second)) {
        (Ok(first_meta), Ok(second_meta)) => {
            first_meta.dev() == second_meta.dev() && first_meta.ino() == second_meta.ino()
        }
        _ => false,
    }
}

fn normalize_lexical(path: &Path) -> PathBuf {
    let mut normalized = PathBuf::new();
    for component in path.components() {
        match component {
            Component::CurDir => {}
            Component::ParentDir => {
                normalized.pop();
            }
            other => normalized.push(other.as_os_str()),
        }
    }
    normalized
}

fn resolve_non_strict(path: &Path) -> PathBuf {
    if let Ok(canonical) = fs::canonicalize(path) {
        return canonical;
    }

    let mut missing: Vec<OsString> = Vec::new();
    let mut current = path.to_path_buf();
    loop {
        if let Ok(canonical) = fs::canonicalize(&current) {
            let mut resolved = canonical;
            for part in missing.into_iter().rev() {
                resolved.push(part);
            }
            return normalize_lexical(&resolved);
        }
        let Some(name) = current.file_name() else {
            return normalize_lexical(path);
        };
        missing.push(name.to_os_string());
        let Some(parent) = current.parent() else {
            return normalize_lexical(path);
        };
        if parent == current {
            return normalize_lexical(path);
        }
        current = parent.to_path_buf();
    }
}

fn aliases_protected(path: &Path, protected: &[PathBuf]) -> bool {
    let resolved = resolve_non_strict(path);
    protected
        .iter()
        .any(|candidate| same_file(path, candidate) || resolved == resolve_non_strict(candidate))
}

fn validate_derived_path(
    path: &Path,
    protected: &[PathBuf],
    create_parent: bool,
) -> Result<(), String> {
    if !path.is_absolute() {
        return Err(format!("{FTS_DB_ENV} must be absolute"));
    }
    if has_symlink_component(path) {
        return Err(SYMLINK_ERROR.to_string());
    }
    if let Ok(metadata) = fs::metadata(path) {
        if !metadata.is_file() {
            return Err("FTS index path must be a regular file".to_string());
        }
    }
    if aliases_protected(path, protected) {
        return Err(ALIAS_ERROR.to_string());
    }
    if fs::metadata(path)
        .map(|metadata| metadata.is_file() && metadata.nlink() > 1)
        .unwrap_or(false)
    {
        return Err("FTS index path must not be a hardlink".to_string());
    }
    if create_parent {
        let parent = path.parent().unwrap_or_else(|| Path::new("/"));
        ensure_private_parent(parent)?;
    }
    Ok(())
}

fn validate_private_parent(parent: &Path) -> Result<(), String> {
    let metadata = fs::symlink_metadata(parent)
        .map_err(|_| "FTS index parent must be a directory".to_string())?;
    if !metadata.file_type().is_dir() {
        return Err("FTS index parent must be a directory".to_string());
    }
    if metadata.permissions().mode() & 0o777 != 0o700 {
        return Err("FTS index parent must have private permissions".to_string());
    }
    Ok(())
}

fn validate_private_regular_file(path: &Path) -> Result<(), String> {
    let metadata = fs::symlink_metadata(path).map_err(|_| PRIVATE_FILE_ERROR.to_string())?;
    if metadata.file_type().is_symlink() {
        return Err(SYMLINK_ERROR.to_string());
    }
    if !metadata.file_type().is_file() {
        return Err(PRIVATE_FILE_ERROR.to_string());
    }
    if metadata.nlink() > 1 {
        return Err("FTS index path must not be a hardlink".to_string());
    }
    if metadata.permissions().mode() & 0o777 != 0o600 {
        return Err("FTS index file must have private permissions".to_string());
    }
    Ok(())
}

fn ensure_private_parent(parent: &Path) -> Result<(), String> {
    if fs::symlink_metadata(parent).is_ok() {
        return validate_private_parent(parent);
    }

    let mut missing: Vec<PathBuf> = Vec::new();
    let mut current = parent.to_path_buf();
    while fs::symlink_metadata(&current).is_err() {
        missing.push(current.clone());
        match current.parent() {
            Some(next) if next != current => current = next.to_path_buf(),
            _ => return Err("FTS index parent cannot be created".to_string()),
        }
    }
    if !fs::metadata(&current)
        .map(|metadata| metadata.is_dir())
        .unwrap_or(false)
    {
        return Err("FTS index parent must be a directory".to_string());
    }

    for directory in missing.into_iter().rev() {
        let mut builder = fs::DirBuilder::new();
        builder.mode(0o700);
        builder
            .create(&directory)
            .map_err(|_| "FTS index parent cannot be created".to_string())?;
        fs::set_permissions(&directory, fs::Permissions::from_mode(0o700))
            .map_err(|_| "FTS index parent cannot be created".to_string())?;
    }
    validate_private_parent(parent)
}

fn ensure_private_file(path: &Path) -> Result<(), String> {
    let open_flags = libc::O_NOFOLLOW | libc::O_CLOEXEC;
    let file = OpenOptions::new()
        .read(true)
        .write(true)
        .mode(0o600)
        .custom_flags(open_flags)
        .create_new(true)
        .open(path)
        .map_err(|_| PRIVATE_FILE_ERROR.to_string())?;

    let metadata = file
        .metadata()
        .map_err(|_| PRIVATE_FILE_ERROR.to_string())?;
    if !metadata.file_type().is_file() {
        return Err(PRIVATE_FILE_ERROR.to_string());
    }
    if metadata.nlink() > 1 {
        return Err("FTS index path must not be a hardlink".to_string());
    }
    file.set_permissions(fs::Permissions::from_mode(0o600))
        .map_err(|_| PRIVATE_FILE_ERROR.to_string())?;
    Ok(())
}

fn reject_existing_sidecars(path: &Path, protected: &[PathBuf]) -> Result<(), String> {
    for suffix in ["-wal", "-shm", "-journal"] {
        let sidecar = append_suffix(path, suffix);
        validate_derived_path(&sidecar, protected, false)?;
        if fs::symlink_metadata(&sidecar).is_ok() {
            return Err(SIDECAR_PRESENT.to_string());
        }
    }
    Ok(())
}

fn schema_columns(conn: &Connection, table: &str) -> Result<Vec<String>, String> {
    let sql = format!("PRAGMA table_info({table})");
    let mut stmt = conn.prepare(&sql).map_err(|_| INVALID_INDEX.to_string())?;
    let rows = stmt
        .query_map([], |row| row.get::<_, String>(1))
        .map_err(|_| INVALID_INDEX.to_string())?;
    let mut columns = Vec::new();
    for column in rows {
        columns.push(column.map_err(|_| INVALID_INDEX.to_string())?);
    }
    Ok(columns)
}

fn identify_existing_index(path: &Path) -> Result<(), String> {
    let mut file = File::open(path).map_err(|_| INVALID_INDEX.to_string())?;
    let mut header = [0u8; 16];
    if file.read_exact(&mut header).is_err() || &header != b"SQLite format 3\0" {
        return Err(INVALID_INDEX.to_string());
    }
    drop(file);
    let flags = OpenFlags::SQLITE_OPEN_READ_ONLY
        | OpenFlags::SQLITE_OPEN_NO_MUTEX
        | OpenFlags::SQLITE_OPEN_NOFOLLOW;
    let conn = Connection::open_with_flags(path, flags).map_err(|_| INVALID_INDEX.to_string())?;
    conn.execute_batch("PRAGMA query_only=ON;")
        .map_err(|_| INVALID_INDEX.to_string())?;

    let messages: Option<(String, Option<String>)> = conn
        .query_row(
            "SELECT type, sql FROM sqlite_master WHERE name = 'messages_fts'",
            [],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .optional()
        .map_err(|_| INVALID_INDEX.to_string())?;
    let Some((kind, Some(sql))) = messages else {
        return Err(INVALID_INDEX.to_string());
    };
    let normalized = sql.to_ascii_lowercase();
    if kind != "table"
        || !normalized.contains("create virtual table")
        || !normalized.contains("using fts5")
    {
        return Err(INVALID_INDEX.to_string());
    }
    for table in ["fts_documents", "fts_meta"] {
        let exists: Option<String> = conn
            .query_row(
                "SELECT type FROM sqlite_master WHERE type = 'table' AND name = ?",
                params![table],
                |row| row.get(0),
            )
            .optional()
            .map_err(|_| INVALID_INDEX.to_string())?;
        if exists.as_deref() != Some("table") {
            return Err(INVALID_INDEX.to_string());
        }
    }
    let documents = [
        "doc_key",
        "message_id",
        "chat_jid",
        "sender_name",
        "timestamp_key",
        "is_from_me",
        "media_type",
        "chat_name",
        "content",
        "fts_rowid",
        "seen",
    ];
    if schema_columns(&conn, "fts_documents")? != documents
        || schema_columns(&conn, "fts_meta")? != ["key", "value"]
        || schema_columns(&conn, "messages_fts")? != ["content"]
    {
        return Err(INVALID_INDEX.to_string());
    }
    let has_index: i64 = conn
        .query_row(
            "SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' \
             AND name = 'fts_documents_chat_time' AND tbl_name = 'fts_documents'",
            [],
            |row| row.get(0),
        )
        .map_err(|_| INVALID_INDEX.to_string())?;
    if has_index != 1 {
        return Err(INVALID_INDEX.to_string());
    }
    let version: Option<i64> = conn
        .query_row(
            "SELECT value FROM fts_meta WHERE key = 'schema_version'",
            [],
            |row| row.get(0),
        )
        .optional()
        .map_err(|_| INVALID_INDEX.to_string())?;
    match version {
        Some(value) if value == SCHEMA_VERSION => Ok(()),
        Some(_) => Err("Unsupported FTS index schema version".to_string()),
        None => Err(INVALID_INDEX.to_string()),
    }
}

fn validate_sync_target(path: &Path, protected: &[PathBuf]) -> Result<bool, String> {
    validate_derived_path(path, protected, false)?;
    reject_existing_sidecars(path, protected)?;
    let exists = match fs::symlink_metadata(path) {
        Ok(_) => true,
        Err(error) if error.kind() == ErrorKind::NotFound => false,
        Err(_) => return Err(INVALID_INDEX.to_string()),
    };
    let parent = path.parent().unwrap_or_else(|| Path::new("/"));
    if exists {
        validate_private_parent(parent)?;
        validate_private_regular_file(path)?;
        identify_existing_index(path)?;
        Ok(true)
    } else {
        if fs::symlink_metadata(parent).is_ok() {
            validate_private_parent(parent)?;
        }
        Ok(false)
    }
}

fn connect_read(path: &Path, protected: &[PathBuf]) -> Result<Connection, String> {
    validate_derived_path(path, protected, false)?;
    reject_existing_sidecars(path, protected)?;
    let flags = OpenFlags::SQLITE_OPEN_READ_ONLY
        | OpenFlags::SQLITE_OPEN_NO_MUTEX
        | OpenFlags::SQLITE_OPEN_NOFOLLOW;
    let conn = Connection::open_with_flags(path, flags).map_err(|_| SEARCH_FAILED.to_string())?;
    conn.busy_timeout(StdDuration::from_millis(5000))
        .map_err(|_| SEARCH_FAILED.to_string())?;
    conn.execute_batch("PRAGMA busy_timeout=5000; PRAGMA query_only=ON;")
        .map_err(|_| SEARCH_FAILED.to_string())?;
    Ok(conn)
}

fn connect_writable(path: &Path, protected: &[PathBuf]) -> Result<Connection, String> {
    validate_derived_path(path, protected, false)?;
    reject_existing_sidecars(path, protected)?;
    let flags = OpenFlags::SQLITE_OPEN_READ_WRITE
        | OpenFlags::SQLITE_OPEN_NO_MUTEX
        | OpenFlags::SQLITE_OPEN_NOFOLLOW;
    let conn = Connection::open_with_flags(path, flags).map_err(|_| SYNC_FAILED.to_string())?;
    conn.busy_timeout(StdDuration::from_millis(5000))
        .map_err(|_| SYNC_FAILED.to_string())?;
    let mode: String = conn
        .query_row("PRAGMA journal_mode=DELETE", [], |row| row.get(0))
        .map_err(|_| SYNC_FAILED.to_string())?;
    if mode.to_ascii_lowercase() != "delete" {
        return Err("FTS index could not use DELETE journal mode".to_string());
    }
    conn.execute_batch("PRAGMA synchronous=FULL")
        .map_err(|_| SYNC_FAILED.to_string())?;
    Ok(conn)
}

fn open_source(path: &Path) -> Result<Connection, rusqlite::Error> {
    let flags = OpenFlags::SQLITE_OPEN_READ_ONLY | OpenFlags::SQLITE_OPEN_NO_MUTEX;
    let conn = Connection::open_with_flags(path, flags)?;
    conn.busy_timeout(StdDuration::from_millis(5000))?;
    Ok(conn)
}

fn ensure_schema(conn: &Connection) -> Result<(), String> {
    conn.execute_batch(SCHEMA)
        .map_err(|_| SYNC_FAILED.to_string())?;
    let version: Option<i64> = conn
        .query_row(
            "SELECT value FROM fts_meta WHERE key = 'schema_version'",
            [],
            |row| row.get(0),
        )
        .optional()
        .map_err(|_| SYNC_FAILED.to_string())?;
    match version {
        None => {
            conn.execute(
                "INSERT INTO fts_meta (key, value) VALUES ('schema_version', ?)",
                params![SCHEMA_VERSION],
            )
            .map_err(|_| SYNC_FAILED.to_string())?;
        }
        Some(value) if value == SCHEMA_VERSION => {}
        Some(_) => return Err("Unsupported FTS index schema version".to_string()),
    }
    Ok(())
}

fn next_generation(conn: &Connection) -> Result<i64, String> {
    let current: Option<i64> = conn
        .query_row(
            "SELECT value FROM fts_meta WHERE key = 'generation'",
            [],
            |row| row.get(0),
        )
        .optional()
        .map_err(|_| SYNC_FAILED.to_string())?;
    let generation = current
        .unwrap_or(0)
        .checked_add(1)
        .ok_or_else(|| SYNC_FAILED.to_string())?;
    conn.execute(
        "INSERT INTO fts_meta (key, value) VALUES ('generation', ?) \
         ON CONFLICT(key) DO UPDATE SET value = excluded.value",
        params![generation],
    )
    .map_err(|_| SYNC_FAILED.to_string())?;
    Ok(generation)
}

fn read_change_counter(source_path: &Path) -> Result<i64, SourceStateError> {
    let mut file = File::open(source_path).map_err(|_| SourceStateError::Failed)?;
    let mut header = [0u8; 28];
    match file.read_exact(&mut header) {
        Ok(()) => {}
        Err(error) if error.kind() == ErrorKind::UnexpectedEof => {
            return Err(SourceStateError::HeaderUnavailable);
        }
        Err(_) => return Err(SourceStateError::Failed),
    }
    Ok(u32::from_be_bytes([header[24], header[25], header[26], header[27]]) as i64)
}

fn read_source_freshness(source_path: &Path) -> Result<SourceFreshness, SourceStateError> {
    let info = fs::metadata(source_path).map_err(|_| SourceStateError::Failed)?;
    let source_change_counter = read_change_counter(source_path)?;
    let source_mtime_ns = info
        .mtime()
        .checked_mul(1_000_000_000)
        .and_then(|value| value.checked_add(info.mtime_nsec()))
        .ok_or(SourceStateError::Failed)?;
    let source_size = i64::try_from(info.len()).map_err(|_| SourceStateError::Failed)?;
    Ok(SourceFreshness {
        source_mtime_ns,
        source_size,
        source_change_counter,
    })
}

fn source_state_from_snapshot(
    conn: &Connection,
    freshness: SourceFreshness,
) -> Result<SourceState, SourceStateError> {
    #[cfg(test)]
    FULL_SOURCE_STATE_SCANS.with(|count| count.set(count.get() + 1));
    let (source_rows, source_max_rowid): (i64, i64) = conn
        .query_row(
            "SELECT COUNT(*), COALESCE(MAX(rowid), 0) FROM messages",
            [],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .map_err(|_| SourceStateError::Failed)?;
    Ok(SourceState {
        source_mtime_ns: freshness.source_mtime_ns,
        source_size: freshness.source_size,
        source_rows,
        source_max_rowid,
        source_change_counter: freshness.source_change_counter,
    })
}

#[allow(dead_code)]
fn source_state(
    source_path: &Path,
    conn: Option<&Connection>,
) -> Result<SourceState, SourceStateError> {
    let freshness = read_source_freshness(source_path)?;
    let owned;
    let connection = match conn {
        Some(connection) => connection,
        None => {
            owned = open_source(source_path).map_err(|_| SourceStateError::Failed)?;
            &owned
        }
    };
    source_state_from_snapshot(connection, freshness)
}

fn stored_freshness_meta(conn: &Connection) -> Result<HashMap<String, i64>, String> {
    let mut stmt = conn
        .prepare(
            "SELECT key, value FROM fts_meta WHERE key IN \
             ('source_mtime_ns', 'source_size', 'source_change_counter')",
        )
        .map_err(|_| STALE_INDEX.to_string())?;
    let mut rows = stmt.query([]).map_err(|_| STALE_INDEX.to_string())?;
    let mut stored = HashMap::new();
    while let Some(row) = rows.next().map_err(|_| STALE_INDEX.to_string())? {
        let key: String = row.get(0).map_err(|_| STALE_INDEX.to_string())?;
        let value: i64 = row.get(1).map_err(|_| STALE_INDEX.to_string())?;
        stored.insert(key, value);
    }
    Ok(stored)
}

fn stored_legacy_source_meta(conn: &Connection) -> Result<HashMap<String, i64>, String> {
    let mut stmt = conn
        .prepare("SELECT key, value FROM fts_meta WHERE key LIKE 'source_%'")
        .map_err(|_| STALE_INDEX.to_string())?;
    let mut rows = stmt.query([]).map_err(|_| STALE_INDEX.to_string())?;
    let mut stored = HashMap::new();
    while let Some(row) = rows.next().map_err(|_| STALE_INDEX.to_string())? {
        let key: String = row.get(0).map_err(|_| STALE_INDEX.to_string())?;
        let value: i64 = row.get(1).map_err(|_| STALE_INDEX.to_string())?;
        stored.insert(key, value);
    }
    Ok(stored)
}

fn current_journal_head(source: &Connection) -> Result<(i64, i64), String> {
    if !source_journal_valid(source) {
        return Err(STALE_INDEX.to_string());
    }
    match read_latest_journal_cursor(source).map_err(|_| STALE_INDEX.to_string())? {
        Some((seq, Some(nonce))) => Ok((seq, nonce)),
        None => Ok((0, 0)),
        Some((_, None)) => Err(STALE_INDEX.to_string()),
    }
}

fn assert_source_fresh(
    path: &Path,
    source_path: &Path,
    protected: &[PathBuf],
) -> Result<(), String> {
    let conn = connect_read(path, protected).map_err(|_| STALE_INDEX.to_string())?;
    let cursor = read_cursor(&conn).map_err(|_| STALE_INDEX.to_string())?;
    if let Some((cursor_seq, cursor_nonce)) = cursor {
        let stored = stored_freshness_meta(&conn).map_err(|_| STALE_INDEX.to_string())?;
        let current = match read_source_freshness(source_path) {
            Ok(freshness) => freshness,
            Err(SourceStateError::HeaderUnavailable) => {
                return Err(HEADER_UNAVAILABLE.to_string());
            }
            Err(SourceStateError::Failed) => return Err(STALE_INDEX.to_string()),
        };
        if stored != current.as_meta() {
            return Err(STALE_INDEX.to_string());
        }
        let source = open_source(source_path).map_err(|_| STALE_INDEX.to_string())?;
        source
            .execute_batch("PRAGMA query_only=ON; BEGIN")
            .map_err(|_| STALE_INDEX.to_string())?;
        let freshness_result = (|| -> Result<(), String> {
            let (head_seq, head_nonce) = current_journal_head(&source)?;
            if head_seq != cursor_seq || head_nonce != cursor_nonce {
                return Err(STALE_INDEX.to_string());
            }
            Ok(())
        })();
        let _ = source.execute_batch("ROLLBACK");
        return freshness_result;
    }

    let stored = stored_legacy_source_meta(&conn).map_err(|_| STALE_INDEX.to_string())?;
    let current = match source_state(source_path, None) {
        Ok(state) => state,
        Err(SourceStateError::HeaderUnavailable) => {
            return Err(HEADER_UNAVAILABLE.to_string());
        }
        Err(SourceStateError::Failed) => return Err(STALE_INDEX.to_string()),
    };
    if stored != current.as_meta() {
        return Err(STALE_INDEX.to_string());
    }
    Ok(())
}

fn write_meta_i64(conn: &Connection, key: &str, value: i64) -> Result<(), String> {
    conn.execute(
        "INSERT INTO fts_meta (key, value) VALUES (?, ?) \
         ON CONFLICT(key) DO UPDATE SET value = excluded.value",
        params![key, value],
    )
    .map_err(|_| SYNC_FAILED.to_string())?;
    Ok(())
}

fn read_meta_i64(conn: &Connection, key: &str) -> Result<Option<i64>, String> {
    conn.query_row(
        "SELECT value FROM fts_meta WHERE key = ?",
        params![key],
        |row| row.get(0),
    )
    .optional()
    .map_err(|_| SYNC_FAILED.to_string())
}

fn delete_meta_key(conn: &Connection, key: &str) -> Result<(), String> {
    conn.execute("DELETE FROM fts_meta WHERE key = ?", params![key])
        .map_err(|_| SYNC_FAILED.to_string())?;
    Ok(())
}

fn store_source_state(conn: &Connection, state: &SourceState) -> Result<(), String> {
    for (key, value) in state.as_meta() {
        write_meta_i64(conn, &key, value)?;
    }
    Ok(())
}

fn store_freshness(conn: &Connection, freshness: &SourceFreshness) -> Result<(), String> {
    for (key, value) in freshness.as_meta() {
        write_meta_i64(conn, &key, value)?;
    }
    Ok(())
}

fn read_cursor(conn: &Connection) -> Result<Option<(i64, i64)>, String> {
    let Some(seq) = read_meta_i64(conn, CURSOR_SEQ_KEY)? else {
        return Ok(None);
    };
    let Some(nonce) = read_meta_i64(conn, CURSOR_NONCE_KEY)? else {
        return Ok(None);
    };
    Ok(Some((seq, nonce)))
}

fn store_cursor(conn: &Connection, seq: i64, nonce: i64) -> Result<(), String> {
    write_meta_i64(conn, CURSOR_SEQ_KEY, seq)?;
    write_meta_i64(conn, CURSOR_NONCE_KEY, nonce)
}

fn clear_cursor(conn: &Connection) -> Result<(), String> {
    delete_meta_key(conn, CURSOR_SEQ_KEY)?;
    delete_meta_key(conn, CURSOR_NONCE_KEY)
}

fn store_document_count(conn: &Connection, count: i64) -> Result<(), String> {
    write_meta_i64(conn, DOCUMENT_COUNT_KEY, count)
}

fn sql_text(value: ValueRef<'_>) -> Option<String> {
    match value {
        ValueRef::Text(bytes) => std::str::from_utf8(bytes).ok().map(str::to_owned),
        _ => None,
    }
}

fn python_str(value: ValueRef<'_>) -> String {
    match value {
        ValueRef::Null => "None".to_string(),
        ValueRef::Integer(value) => value.to_string(),
        ValueRef::Real(value) => {
            if value.is_finite() && value.fract() == 0.0 {
                format!("{value:.1}")
            } else {
                value.to_string()
            }
        }
        ValueRef::Text(bytes) => String::from_utf8_lossy(bytes).into_owned(),
        ValueRef::Blob(bytes) => String::from_utf8_lossy(bytes).into_owned(),
    }
}

fn sql_truthy(value: ValueRef<'_>) -> bool {
    match value {
        ValueRef::Null => false,
        ValueRef::Integer(value) => value != 0,
        ValueRef::Real(value) => value != 0.0,
        ValueRef::Text(bytes) | ValueRef::Blob(bytes) => !bytes.is_empty(),
    }
}

fn numeric_jid_regex() -> &'static Regex {
    static NUMERIC_JID: OnceLock<Regex> = OnceLock::new();
    NUMERIC_JID.get_or_init(|| {
        Regex::new(r"\A([0-9]+)(?:@([A-Za-z0-9.-]+))?\z").expect("valid numeric JID regex")
    })
}

fn parse_contact_identifier(value: &str) -> Option<(String, Option<String>)> {
    let trimmed = value.trim();
    let captures = numeric_jid_regex().captures(trimmed)?;
    let user = captures.get(1)?.as_str().to_string();
    let server = captures
        .get(2)
        .map(|capture| capture.as_str().to_ascii_lowercase());
    Some((user, server))
}

fn contact_identity(value: &str) -> Option<(String, String, String)> {
    let (user, server) = parse_contact_identifier(value)?;
    match server.as_deref() {
        None => {
            let qualified = format!("{user}@s.whatsapp.net");
            Some(("pn".to_string(), user, qualified))
        }
        Some("s.whatsapp.net") | Some("c.us") => {
            let server = server.unwrap_or_default();
            Some(("pn".to_string(), user.clone(), format!("{user}@{server}")))
        }
        Some("lid") => {
            let qualified = format!("{user}@lid");
            Some(("lid".to_string(), user, qualified))
        }
        _ => None,
    }
}

fn sender_lookup_jid(sender: &str, chat_jid: &str) -> Option<String> {
    let (user, server) = parse_contact_identifier(sender)?;
    if server.is_some() {
        return Some(sender.to_string());
    }
    if chat_jid.is_empty() {
        return None;
    }
    let (kind, chat_user, _) = contact_identity(chat_jid)?;
    if kind == "pn" && chat_user == user {
        Some(chat_jid.to_string())
    } else {
        None
    }
}

fn sender_name(
    sender: &str,
    chat_jid: &str,
    is_from_me: bool,
    chat_names: &HashMap<String, String>,
) -> String {
    if is_from_me {
        return "Me".to_string();
    }
    if let Some(lookup) = sender_lookup_jid(sender, chat_jid) {
        if let Some(name) = chat_names.get(&lookup) {
            if !name.is_empty() {
                return name.clone();
            }
        }
    }
    sender.to_string()
}

fn sender_name_incremental(
    sender: &str,
    chat_jid: &str,
    is_from_me: bool,
    chat_lookup: &mut rusqlite::Statement<'_>,
) -> Result<String, String> {
    if is_from_me {
        return Ok("Me".to_string());
    }
    if let Some(target) = sender_lookup_jid(sender, chat_jid) {
        let mut rows = chat_lookup
            .query(params![target])
            .map_err(|_| SYNC_FAILED.to_string())?;
        if let Some(row) = rows.next().map_err(|_| SYNC_FAILED.to_string())? {
            let name_ref = row.get_ref(0).map_err(|_| SYNC_FAILED.to_string())?;
            if sql_truthy(name_ref) {
                let name = python_str(name_ref);
                if !name.is_empty() {
                    return Ok(name);
                }
            }
        }
    }
    Ok(sender.to_string())
}

fn load_chat_names(source: &Connection) -> Result<HashMap<String, String>, String> {
    let mut stmt = source
        .prepare("SELECT jid, name FROM chats")
        .map_err(|_| SYNC_FAILED.to_string())?;
    let mut rows = stmt.query([]).map_err(|_| SYNC_FAILED.to_string())?;
    let mut names = HashMap::new();
    while let Some(row) = rows.next().map_err(|_| SYNC_FAILED.to_string())? {
        let jid_ref = row.get_ref(0).map_err(|_| SYNC_FAILED.to_string())?;
        let name_ref = row.get_ref(1).map_err(|_| SYNC_FAILED.to_string())?;
        if sql_truthy(name_ref) {
            names.insert(python_str(jid_ref), python_str(name_ref));
        }
    }
    Ok(names)
}

fn source_row_from(row: &rusqlite::Row<'_>) -> Result<Option<SourceRow>, String> {
    let id_ref = row.get_ref(0).map_err(|_| SYNC_FAILED.to_string())?;
    let chat_ref = row.get_ref(1).map_err(|_| SYNC_FAILED.to_string())?;
    let sender_ref = row.get_ref(2).map_err(|_| SYNC_FAILED.to_string())?;
    let content_ref = row.get_ref(3).map_err(|_| SYNC_FAILED.to_string())?;
    let timestamp_ref = row.get_ref(4).map_err(|_| SYNC_FAILED.to_string())?;
    let from_me_ref = row.get_ref(5).map_err(|_| SYNC_FAILED.to_string())?;
    let media_ref = row.get_ref(6).map_err(|_| SYNC_FAILED.to_string())?;
    let chat_name_ref = row.get_ref(7).map_err(|_| SYNC_FAILED.to_string())?;

    let Some(message_id) = sql_text(id_ref) else {
        return Ok(None);
    };
    if message_id.is_empty() {
        return Ok(None);
    }
    let Some(chat_jid) = sql_text(chat_ref) else {
        return Ok(None);
    };
    if chat_jid.is_empty() {
        return Ok(None);
    }
    let Some(timestamp) = sql_text(timestamp_ref) else {
        return Ok(None);
    };
    if crate::reads::utc_key(&timestamp).is_none() {
        return Ok(None);
    }

    Ok(Some(SourceRow {
        message_id,
        chat_jid,
        sender: sql_text(sender_ref).unwrap_or_default(),
        content: sql_text(content_ref).unwrap_or_default(),
        timestamp,
        is_from_me: sql_truthy(from_me_ref),
        media_type: sql_text(media_ref).unwrap_or_default(),
        chat_name: sql_text(chat_name_ref).unwrap_or_default(),
    }))
}

fn source_document_exists(
    lookup: &mut rusqlite::Statement<'_>,
    message_id: &str,
    chat_jid: &str,
) -> Result<bool, String> {
    if message_id.is_empty() || chat_jid.is_empty() {
        return Ok(false);
    }
    let timestamp: Option<Option<String>> = lookup
        .query_row(params![message_id, chat_jid], |row| {
            Ok(match row.get_ref(0)? {
                ValueRef::Text(bytes) => std::str::from_utf8(bytes).ok().map(str::to_owned),
                _ => None,
            })
        })
        .optional()
        .map_err(|_| SYNC_FAILED.to_string())?;
    Ok(matches!(timestamp, Some(Some(timestamp)) if crate::reads::utc_key(&timestamp).is_some()))
}

fn prune_stale_documents(
    source: &Connection,
    derived: &Connection,
    delete_fts: &mut rusqlite::Statement<'_>,
    delete_document: &mut rusqlite::Statement<'_>,
) -> Result<(), String> {
    const BATCH_SIZE: i64 = 512;
    let mut source_lookup = source
        .prepare("SELECT timestamp FROM messages WHERE id = ? AND chat_jid = ?")
        .map_err(|_| SYNC_FAILED.to_string())?;
    let mut first_page = derived
        .prepare(
            "SELECT doc_key, message_id, chat_jid, fts_rowid \
             FROM fts_documents ORDER BY doc_key LIMIT ?",
        )
        .map_err(|_| SYNC_FAILED.to_string())?;
    let mut next_page = derived
        .prepare(
            "SELECT doc_key, message_id, chat_jid, fts_rowid \
             FROM fts_documents WHERE doc_key > ? ORDER BY doc_key LIMIT ?",
        )
        .map_err(|_| SYNC_FAILED.to_string())?;
    let mut first = true;
    let mut after = String::new();
    loop {
        let mut batch = Vec::new();
        let mut count = 0usize;
        let mut last_key = String::new();
        {
            let mut rows = if first {
                first_page
                    .query(params![BATCH_SIZE])
                    .map_err(|_| SYNC_FAILED.to_string())?
            } else {
                next_page
                    .query(params![&after, BATCH_SIZE])
                    .map_err(|_| SYNC_FAILED.to_string())?
            };
            while let Some(row) = rows.next().map_err(|_| SYNC_FAILED.to_string())? {
                let doc_key: String = row.get(0).map_err(|_| SYNC_FAILED.to_string())?;
                let message_id: String = row.get(1).map_err(|_| SYNC_FAILED.to_string())?;
                let chat_jid: String = row.get(2).map_err(|_| SYNC_FAILED.to_string())?;
                let rowid: i64 = row.get(3).map_err(|_| SYNC_FAILED.to_string())?;
                count += 1;
                last_key = doc_key.clone();
                if !source_document_exists(&mut source_lookup, &message_id, &chat_jid)? {
                    batch.push((doc_key, rowid));
                }
            }
        }
        for (doc_key, rowid) in &batch {
            delete_fts
                .execute(params![rowid])
                .map_err(|_| SYNC_FAILED.to_string())?;
            delete_document
                .execute(params![doc_key])
                .map_err(|_| SYNC_FAILED.to_string())?;
        }
        if count < BATCH_SIZE as usize {
            break;
        }
        after = last_key;
        first = false;
    }
    Ok(())
}

fn reconcile_derived(
    source: &Connection,
    derived: &Connection,
    source_state: &SourceState,
) -> Result<usize, String> {
    let generation = next_generation(derived)?;
    let chat_names = load_chat_names(source)?;
    let existing_count: i64 = derived
        .query_row("SELECT COUNT(*) FROM fts_documents", [], |row| row.get(0))
        .map_err(|_| SYNC_FAILED.to_string())?;
    let mut matched_existing: i64 = 0;
    let mut indexed: usize = 0;
    let mut insert_fts = derived
        .prepare("INSERT INTO messages_fts(content) VALUES (?)")
        .map_err(|_| SYNC_FAILED.to_string())?;
    let mut delete_fts = derived
        .prepare("DELETE FROM messages_fts WHERE rowid = ?")
        .map_err(|_| SYNC_FAILED.to_string())?;
    let mut insert_document = derived
        .prepare(
            "INSERT INTO fts_documents \
             (doc_key, message_id, chat_jid, sender_name, timestamp_key, \
              is_from_me, media_type, chat_name, content, fts_rowid, seen) \
             VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
        )
        .map_err(|_| SYNC_FAILED.to_string())?;
    let mut update_document = derived
        .prepare(
            "UPDATE fts_documents SET sender_name = ?, timestamp_key = ?, \
             is_from_me = ?, media_type = ?, chat_name = ?, content = ?, \
             fts_rowid = ?, seen = ? WHERE doc_key = ?",
        )
        .map_err(|_| SYNC_FAILED.to_string())?;
    let mut delete_document = derived
        .prepare("DELETE FROM fts_documents WHERE doc_key = ?")
        .map_err(|_| SYNC_FAILED.to_string())?;
    let mut find_document = derived
        .prepare(
            "SELECT fts_rowid, content, sender_name, timestamp_key, \
             is_from_me, media_type, chat_name \
             FROM fts_documents WHERE doc_key = ?",
        )
        .map_err(|_| SYNC_FAILED.to_string())?;
    {
        let mut stmt = source
            .prepare(
                "SELECT m.id, m.chat_jid, m.sender, m.content, m.timestamp, \
                 m.is_from_me, m.media_type, c.name \
                 FROM messages m LEFT JOIN chats c ON c.jid = m.chat_jid",
            )
            .map_err(|_| SYNC_FAILED.to_string())?;
        let mut rows = stmt.query([]).map_err(|_| SYNC_FAILED.to_string())?;
        while let Some(row) = rows.next().map_err(|_| SYNC_FAILED.to_string())? {
            let Some(source_row) = source_row_from(row)? else {
                continue;
            };
            let timestamp_key = crate::reads::utc_key(&source_row.timestamp)
                .ok_or_else(|| SYNC_FAILED.to_string())?;
            let resolved_sender = sender_name(
                &source_row.sender,
                &source_row.chat_jid,
                source_row.is_from_me,
                &chat_names,
            );
            let is_from_me = i64::from(source_row.is_from_me);
            let doc_key = format!("{}\u{1f}{}", source_row.chat_jid, source_row.message_id);

            let existing: Option<(i64, bool, bool)> = find_document
                .query_row(params![&doc_key], |row| {
                    let rowid: i64 = row.get(0)?;
                    let content_matches = match row.get_ref(1)? {
                        ValueRef::Text(bytes) => bytes == source_row.content.as_bytes(),
                        _ => false,
                    };
                    let sender_matches = matches!(
                        row.get_ref(2)?,
                        ValueRef::Text(bytes) if bytes == resolved_sender.as_bytes()
                    );
                    let timestamp_matches = matches!(
                        row.get_ref(3)?,
                        ValueRef::Text(bytes) if bytes == timestamp_key.as_bytes()
                    );
                    let from_me_matches = matches!(
                        row.get_ref(4)?,
                        ValueRef::Integer(value) if value == is_from_me
                    );
                    let media_matches = matches!(
                        row.get_ref(5)?,
                        ValueRef::Text(bytes) if bytes == source_row.media_type.as_bytes()
                    );
                    let chat_name_matches = matches!(
                        row.get_ref(6)?,
                        ValueRef::Text(bytes) if bytes == source_row.chat_name.as_bytes()
                    );
                    let unchanged = content_matches
                        && sender_matches
                        && timestamp_matches
                        && from_me_matches
                        && media_matches
                        && chat_name_matches;
                    Ok((rowid, content_matches, unchanged))
                })
                .optional()
                .map_err(|_| SYNC_FAILED.to_string())?;

            match existing {
                None => {
                    insert_fts
                        .execute(params![&source_row.content])
                        .map_err(|_| SYNC_FAILED.to_string())?;
                    let rowid = derived.last_insert_rowid();
                    insert_document
                        .execute(params![
                            &doc_key,
                            &source_row.message_id,
                            &source_row.chat_jid,
                            &resolved_sender,
                            &timestamp_key,
                            is_from_me,
                            &source_row.media_type,
                            &source_row.chat_name,
                            &source_row.content,
                            rowid,
                            generation,
                        ])
                        .map_err(|_| SYNC_FAILED.to_string())?;
                }
                Some((_, _, true)) => {
                    matched_existing += 1;
                }
                Some((old_rowid, content_matches, false)) => {
                    matched_existing += 1;
                    let rowid = if content_matches {
                        old_rowid
                    } else {
                        delete_fts
                            .execute(params![old_rowid])
                            .map_err(|_| SYNC_FAILED.to_string())?;
                        insert_fts
                            .execute(params![&source_row.content])
                            .map_err(|_| SYNC_FAILED.to_string())?;
                        derived.last_insert_rowid()
                    };
                    update_document
                        .execute(params![
                            &resolved_sender,
                            &timestamp_key,
                            is_from_me,
                            &source_row.media_type,
                            &source_row.chat_name,
                            &source_row.content,
                            rowid,
                            generation,
                            &doc_key,
                        ])
                        .map_err(|_| SYNC_FAILED.to_string())?;
                }
            }
            indexed += 1;
        }
    }

    if matched_existing != existing_count {
        prune_stale_documents(source, derived, &mut delete_fts, &mut delete_document)?;
    }

    store_source_state(derived, source_state)?;
    Ok(indexed)
}

const EXPECTED_JOURNAL_TRIGGERS: [(&str, &str, &str); 7] = [
    (
        "mcp_msg_ai",
        "messages",
        r#"CREATE TRIGGER IF NOT EXISTS mcp_msg_ai AFTER INSERT ON messages
BEGIN
    INSERT INTO mcp_changes_v1(chat_jid, message_id) VALUES (NEW.chat_jid, NEW.id);
END"#,
    ),
    (
        "mcp_msg_au",
        "messages",
        r#"CREATE TRIGGER IF NOT EXISTS mcp_msg_au AFTER UPDATE ON messages
BEGIN
    INSERT INTO mcp_changes_v1(chat_jid, message_id) VALUES (OLD.chat_jid, OLD.id);
    INSERT INTO mcp_changes_v1(chat_jid, message_id) VALUES (NEW.chat_jid, NEW.id);
END"#,
    ),
    (
        "mcp_msg_ad",
        "messages",
        r#"CREATE TRIGGER IF NOT EXISTS mcp_msg_ad AFTER DELETE ON messages
BEGIN
    INSERT INTO mcp_changes_v1(chat_jid, message_id) VALUES (OLD.chat_jid, OLD.id);
END"#,
    ),
    (
        "mcp_chat_ai",
        "chats",
        r#"CREATE TRIGGER IF NOT EXISTS mcp_chat_ai AFTER INSERT ON chats
BEGIN
    INSERT INTO mcp_changes_v1(chat_jid, message_id) VALUES (NULL, NULL);
END"#,
    ),
    (
        "mcp_chat_au",
        "chats",
        r#"CREATE TRIGGER IF NOT EXISTS mcp_chat_au AFTER UPDATE ON chats
WHEN OLD.name IS NOT NEW.name OR OLD.jid IS NOT NEW.jid
BEGIN
    INSERT INTO mcp_changes_v1(chat_jid, message_id) VALUES (NULL, NULL);
END"#,
    ),
    (
        "mcp_chat_ad",
        "chats",
        r#"CREATE TRIGGER IF NOT EXISTS mcp_chat_ad AFTER DELETE ON chats
BEGIN
    INSERT INTO mcp_changes_v1(chat_jid, message_id) VALUES (NULL, NULL);
END"#,
    ),
    (
        "mcp_trim_ai",
        "mcp_changes_v1",
        r#"CREATE TRIGGER IF NOT EXISTS mcp_trim_ai AFTER INSERT ON mcp_changes_v1
WHEN NEW.seq % 256 = 0
BEGIN
    DELETE FROM mcp_changes_v1 WHERE seq <= NEW.seq - 4096;
END"#,
    ),
];

fn normalize_journal_sql(statement: &str) -> String {
    let upper = statement.to_uppercase();
    let replaced = upper.replace("IF NOT EXISTS", " ");
    replaced.split_whitespace().collect::<Vec<_>>().join(" ")
}

fn source_journal_valid(source: &Connection) -> bool {
    let Ok(columns) = schema_columns(source, "mcp_changes_v1") else {
        return false;
    };
    if columns
        != vec![
            "seq".to_string(),
            "chat_jid".to_string(),
            "message_id".to_string(),
            "nonce".to_string(),
        ]
    {
        return false;
    }
    let mut stmt = match source.prepare(
        "SELECT name, tbl_name, COALESCE(sql, '') FROM sqlite_master \
         WHERE type = 'trigger'",
    ) {
        Ok(stmt) => stmt,
        Err(_) => return false,
    };
    let mut rows = match stmt.query([]) {
        Ok(rows) => rows,
        Err(_) => return false,
    };
    let mut triggers: HashMap<String, (String, String)> = HashMap::new();
    loop {
        match rows.next() {
            Ok(Some(row)) => {
                let name: String = match row.get(0) {
                    Ok(value) => value,
                    Err(_) => return false,
                };
                let table: String = match row.get(1) {
                    Ok(value) => value,
                    Err(_) => return false,
                };
                let sql: String = match row.get(2) {
                    Ok(value) => value,
                    Err(_) => return false,
                };
                triggers.insert(name, (table, sql));
            }
            Ok(None) => break,
            Err(_) => return false,
        }
    }
    for (name, table, definition) in EXPECTED_JOURNAL_TRIGGERS {
        let Some((actual_table, sql)) = triggers.get(name) else {
            return false;
        };
        if actual_table != table || normalize_journal_sql(sql) != normalize_journal_sql(definition)
        {
            return false;
        }
    }
    true
}

fn read_latest_journal_cursor(source: &Connection) -> Result<Option<(i64, Option<i64>)>, String> {
    source
        .query_row(
            "SELECT seq, nonce FROM mcp_changes_v1 ORDER BY seq DESC LIMIT 1",
            [],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .optional()
        .map_err(|_| SYNC_FAILED.to_string())
}

fn try_incremental(
    source: &Connection,
    derived: &Connection,
    freshness: &SourceFreshness,
) -> Result<Option<usize>, String> {
    let stored_cursor = match read_cursor(derived) {
        Ok(value) => value,
        Err(_) => return Ok(None),
    };
    let Some((stored_seq, stored_nonce)) = stored_cursor else {
        return Ok(None);
    };
    let document_count = match read_meta_i64(derived, DOCUMENT_COUNT_KEY) {
        Ok(Some(value)) if value >= 0 => value,
        _ => return Ok(None),
    };
    let stored_freshness = match stored_freshness_meta(derived) {
        Ok(value) => value,
        Err(_) => return Ok(None),
    };
    if stored_seq < 0 {
        return Ok(None);
    }

    let latest = match read_latest_journal_cursor(source) {
        Ok(value) => value,
        Err(_) => return Ok(None),
    };
    let (source_seq, source_nonce, source_has_row) = match latest {
        Some((seq, Some(nonce))) => (seq, nonce, true),
        Some((_, None)) => return Ok(None),
        None => (0, 0, false),
    };
    if source_seq < 0 || source_seq < stored_seq {
        return Ok(None);
    }
    if stored_seq == 0 && (source_seq > 0 || source_has_row) {
        return Ok(None);
    }
    if stored_seq > 0 {
        let cursor_nonce = match source
            .query_row(
                "SELECT nonce FROM mcp_changes_v1 WHERE seq = ?",
                params![stored_seq],
                |row| row.get::<_, Option<i64>>(0),
            )
            .optional()
            .map_err(|_| SYNC_FAILED.to_string())
        {
            Ok(value) => value,
            Err(_) => return Ok(None),
        };
        match cursor_nonce {
            Some(Some(nonce)) if nonce == stored_nonce => {}
            _ => return Ok(None),
        }
    } else if stored_nonce != 0 {
        return Ok(None);
    }

    if source_seq == stored_seq {
        if source_has_row && source_nonce != stored_nonce {
            return Ok(None);
        }
        if stored_freshness != freshness.as_meta() {
            return Ok(None);
        }
        next_generation(derived)?;
        store_freshness(derived, freshness)?;
        store_cursor(derived, source_seq, source_nonce)?;
        store_document_count(derived, document_count)?;
        return Ok(Some(
            usize::try_from(document_count).map_err(|_| SYNC_FAILED.to_string())?,
        ));
    }

    let delta_span = source_seq
        .checked_sub(stored_seq)
        .ok_or_else(|| SYNC_FAILED.to_string())?;
    if delta_span <= 0 || delta_span > MAX_INCREMENTAL_DELTAS {
        return Ok(None);
    }
    let mut deltas: Vec<(String, String)> = Vec::new();
    let mut last_seq = stored_seq;
    let mut last_nonce = 0i64;
    {
        let mut stmt = match source.prepare(
            "SELECT seq, chat_jid, message_id, nonce FROM mcp_changes_v1 \
             WHERE seq > ? ORDER BY seq ASC LIMIT ?",
        ) {
            Ok(stmt) => stmt,
            Err(_) => return Ok(None),
        };
        let mut rows = match stmt.query(params![stored_seq, MAX_INCREMENTAL_DELTAS + 1]) {
            Ok(rows) => rows,
            Err(_) => return Ok(None),
        };
        let mut expected_seq = stored_seq
            .checked_add(1)
            .ok_or_else(|| SYNC_FAILED.to_string())?;
        loop {
            let row = match rows.next() {
                Ok(Some(row)) => row,
                Ok(None) => break,
                Err(_) => return Ok(None),
            };
            let seq: i64 = match row.get(0) {
                Ok(value) => value,
                Err(_) => return Ok(None),
            };
            let chat_jid: Option<String> = match row.get(1) {
                Ok(value) => value,
                Err(_) => return Ok(None),
            };
            let message_id: Option<String> = match row.get(2) {
                Ok(value) => value,
                Err(_) => return Ok(None),
            };
            let nonce: Option<i64> = match row.get(3) {
                Ok(value) => value,
                Err(_) => return Ok(None),
            };
            let (Some(chat_jid), Some(message_id), Some(nonce)) = (chat_jid, message_id, nonce)
            else {
                return Ok(None);
            };
            if seq != expected_seq {
                return Ok(None);
            }
            deltas.push((chat_jid, message_id));
            if deltas.len() as i64 > MAX_INCREMENTAL_DELTAS {
                return Ok(None);
            }
            last_seq = seq;
            last_nonce = nonce;
            expected_seq = seq.checked_add(1).ok_or_else(|| SYNC_FAILED.to_string())?;
        }
    }
    if deltas.len() as i64 != delta_span || last_seq != source_seq || last_nonce != source_nonce {
        return Ok(None);
    }

    let mut seen = HashSet::new();
    let mut keys = Vec::new();
    for key in deltas {
        if seen.insert(key.clone()) {
            keys.push(key);
        }
    }

    let generation = next_generation(derived)?;
    let mut insert_fts = derived
        .prepare("INSERT INTO messages_fts(content) VALUES (?)")
        .map_err(|_| SYNC_FAILED.to_string())?;
    let mut delete_fts = derived
        .prepare("DELETE FROM messages_fts WHERE rowid = ?")
        .map_err(|_| SYNC_FAILED.to_string())?;
    let mut insert_document = derived
        .prepare(
            "INSERT INTO fts_documents \
             (doc_key, message_id, chat_jid, sender_name, timestamp_key, \
              is_from_me, media_type, chat_name, content, fts_rowid, seen) \
             VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
        )
        .map_err(|_| SYNC_FAILED.to_string())?;
    let mut update_document = derived
        .prepare(
            "UPDATE fts_documents SET sender_name = ?, timestamp_key = ?, \
             is_from_me = ?, media_type = ?, chat_name = ?, content = ?, \
             fts_rowid = ?, seen = ? WHERE doc_key = ?",
        )
        .map_err(|_| SYNC_FAILED.to_string())?;
    let mut delete_document = derived
        .prepare("DELETE FROM fts_documents WHERE doc_key = ?")
        .map_err(|_| SYNC_FAILED.to_string())?;
    let mut find_document = derived
        .prepare(
            "SELECT fts_rowid, content, sender_name, timestamp_key, \
             is_from_me, media_type, chat_name \
             FROM fts_documents WHERE doc_key = ?",
        )
        .map_err(|_| SYNC_FAILED.to_string())?;
    let mut source_lookup = source
        .prepare(
            "SELECT m.id, m.chat_jid, m.sender, m.content, m.timestamp, \
             m.is_from_me, m.media_type, c.name \
             FROM messages m LEFT JOIN chats c ON c.jid = m.chat_jid \
             WHERE m.id = ? AND m.chat_jid = ?",
        )
        .map_err(|_| SYNC_FAILED.to_string())?;
    let mut chat_name_lookup = source
        .prepare("SELECT name FROM chats WHERE jid = ?")
        .map_err(|_| SYNC_FAILED.to_string())?;
    let mut document_count = document_count;

    for (chat_jid, message_id) in keys {
        let source_row: Option<SourceRow> = {
            let mut rows = source_lookup
                .query(params![&message_id, &chat_jid])
                .map_err(|_| SYNC_FAILED.to_string())?;
            match rows.next().map_err(|_| SYNC_FAILED.to_string())? {
                Some(row) => source_row_from(row)?,
                None => None,
            }
        };
        let doc_key = format!("{}\u{1f}{}", chat_jid, message_id);
        if let Some(source_row) = source_row {
            let timestamp_key = crate::reads::utc_key(&source_row.timestamp)
                .ok_or_else(|| SYNC_FAILED.to_string())?;
            let resolved_sender = sender_name_incremental(
                &source_row.sender,
                &source_row.chat_jid,
                source_row.is_from_me,
                &mut chat_name_lookup,
            )?;
            let is_from_me = i64::from(source_row.is_from_me);
            let existing: Option<(i64, bool, bool)> = find_document
                .query_row(params![&doc_key], |row| {
                    let rowid: i64 = row.get(0)?;
                    let content_matches = match row.get_ref(1)? {
                        ValueRef::Text(bytes) => bytes == source_row.content.as_bytes(),
                        _ => false,
                    };
                    let sender_matches = matches!(
                        row.get_ref(2)?,
                        ValueRef::Text(bytes) if bytes == resolved_sender.as_bytes()
                    );
                    let timestamp_matches = matches!(
                        row.get_ref(3)?,
                        ValueRef::Text(bytes) if bytes == timestamp_key.as_bytes()
                    );
                    let from_me_matches = matches!(
                        row.get_ref(4)?,
                        ValueRef::Integer(value) if value == is_from_me
                    );
                    let media_matches = matches!(
                        row.get_ref(5)?,
                        ValueRef::Text(bytes) if bytes == source_row.media_type.as_bytes()
                    );
                    let chat_name_matches = matches!(
                        row.get_ref(6)?,
                        ValueRef::Text(bytes) if bytes == source_row.chat_name.as_bytes()
                    );
                    let unchanged = content_matches
                        && sender_matches
                        && timestamp_matches
                        && from_me_matches
                        && media_matches
                        && chat_name_matches;
                    Ok((rowid, content_matches, unchanged))
                })
                .optional()
                .map_err(|_| SYNC_FAILED.to_string())?;

            match existing {
                None => {
                    insert_fts
                        .execute(params![&source_row.content])
                        .map_err(|_| SYNC_FAILED.to_string())?;
                    let rowid = derived.last_insert_rowid();
                    insert_document
                        .execute(params![
                            &doc_key,
                            &source_row.message_id,
                            &source_row.chat_jid,
                            &resolved_sender,
                            &timestamp_key,
                            is_from_me,
                            &source_row.media_type,
                            &source_row.chat_name,
                            &source_row.content,
                            rowid,
                            generation,
                        ])
                        .map_err(|_| SYNC_FAILED.to_string())?;
                    document_count = document_count
                        .checked_add(1)
                        .ok_or_else(|| SYNC_FAILED.to_string())?;
                }
                Some((_, _, true)) => {}
                Some((old_rowid, content_matches, false)) => {
                    let rowid = if content_matches {
                        old_rowid
                    } else {
                        delete_fts
                            .execute(params![old_rowid])
                            .map_err(|_| SYNC_FAILED.to_string())?;
                        insert_fts
                            .execute(params![&source_row.content])
                            .map_err(|_| SYNC_FAILED.to_string())?;
                        derived.last_insert_rowid()
                    };
                    update_document
                        .execute(params![
                            &resolved_sender,
                            &timestamp_key,
                            is_from_me,
                            &source_row.media_type,
                            &source_row.chat_name,
                            &source_row.content,
                            rowid,
                            generation,
                            &doc_key,
                        ])
                        .map_err(|_| SYNC_FAILED.to_string())?;
                }
            }
        } else {
            let old_rowid: Option<i64> = find_document
                .query_row(params![&doc_key], |row| row.get(0))
                .optional()
                .map_err(|_| SYNC_FAILED.to_string())?;
            if let Some(old_rowid) = old_rowid {
                delete_fts
                    .execute(params![old_rowid])
                    .map_err(|_| SYNC_FAILED.to_string())?;
                let removed = delete_document
                    .execute(params![&doc_key])
                    .map_err(|_| SYNC_FAILED.to_string())?;
                if removed > 0 {
                    document_count = document_count
                        .checked_sub(i64::try_from(removed).map_err(|_| SYNC_FAILED.to_string())?)
                        .ok_or_else(|| SYNC_FAILED.to_string())?;
                    if document_count < 0 {
                        return Err(SYNC_FAILED.to_string());
                    }
                }
            }
        }
    }

    store_freshness(derived, freshness)?;
    store_cursor(derived, source_seq, source_nonce)?;
    store_document_count(derived, document_count)?;
    Ok(Some(
        usize::try_from(document_count).map_err(|_| SYNC_FAILED.to_string())?,
    ))
}

fn sync_with_config(config: &Config) -> Result<usize, String> {
    let Some(derived_path) = config.fts_path.as_deref() else {
        return Err(FTS_DISABLED.to_string());
    };
    if !config.source_path.is_file() {
        return Err(SOURCE_UNAVAILABLE.to_string());
    }
    let protected = config.protected_paths();
    let existing_target = validate_sync_target(derived_path, &protected)?;
    let freshness = match read_source_freshness(&config.source_path) {
        Ok(value) => value,
        Err(SourceStateError::HeaderUnavailable) => {
            return Err(HEADER_UNAVAILABLE.to_string());
        }
        Err(SourceStateError::Failed) => return Err(SYNC_FAILED.to_string()),
    };

    let source = open_source(&config.source_path).map_err(|_| SYNC_FAILED.to_string())?;
    source
        .execute_batch("PRAGMA query_only=ON; BEGIN")
        .map_err(|_| SYNC_FAILED.to_string())?;

    let result = (|| -> Result<usize, String> {
        if !existing_target {
            let parent = derived_path.parent().unwrap_or_else(|| Path::new("/"));
            ensure_private_parent(parent)?;
            ensure_private_file(derived_path)?;
        }
        let derived = connect_writable(derived_path, &protected)?;
        ensure_schema(&derived)?;
        derived
            .execute_batch("BEGIN IMMEDIATE")
            .map_err(|_| SYNC_FAILED.to_string())?;
        let outcome = (|| -> Result<usize, String> {
            let journal_valid = source_journal_valid(&source);
            let incremental = if journal_valid {
                try_incremental(&source, &derived, &freshness)?
            } else {
                None
            };
            if let Some(count) = incremental {
                return Ok(count);
            }
            let state = match source_state_from_snapshot(&source, freshness.clone()) {
                Ok(state) => state,
                Err(SourceStateError::HeaderUnavailable) => {
                    return Err(HEADER_UNAVAILABLE.to_string());
                }
                Err(SourceStateError::Failed) => return Err(SYNC_FAILED.to_string()),
            };
            let indexed = reconcile_derived(&source, &derived, &state)?;
            store_document_count(
                &derived,
                i64::try_from(indexed).map_err(|_| SYNC_FAILED.to_string())?,
            )?;
            if journal_valid {
                match read_latest_journal_cursor(&source)? {
                    Some((seq, Some(nonce))) => store_cursor(&derived, seq, nonce)?,
                    None => store_cursor(&derived, 0, 0)?,
                    Some((_, None)) => return Err(SYNC_FAILED.to_string()),
                }
            } else {
                clear_cursor(&derived)?;
            }
            Ok(indexed)
        })();
        match outcome {
            Ok(indexed) => {
                derived
                    .execute_batch("COMMIT")
                    .map_err(|_| SYNC_FAILED.to_string())?;
                Ok(indexed)
            }
            Err(error) => {
                if !derived.is_autocommit() {
                    let _ = derived.execute_batch("ROLLBACK");
                }
                Err(error)
            }
        }
    })();
    let _ = source.execute_batch("ROLLBACK");
    result
}

/// Reconcile the derived FTS index with the read-only source store.
pub fn sync_fts_index() -> Result<usize, String> {
    let Some(config) = load_config()? else {
        return Err(FTS_DISABLED.to_string());
    };
    sync_with_config(&config)
}

/// Remove only the derived FTS database path and its SQLite sidecars.
pub fn purge_fts_index(path: &Path) -> Result<(), String> {
    let data_raw = std::env::var_os(DATA_DIR_ENV);
    let (source_path, session_path) = source_paths_from(data_raw.as_deref())?;
    purge_with_paths(path, &source_path, &session_path)
}

fn purge_with_paths(path: &Path, source_path: &Path, session_path: &Path) -> Result<(), String> {
    let protected = protected_paths_for(source_path, session_path);
    let candidates = [
        path.to_path_buf(),
        append_suffix(path, "-wal"),
        append_suffix(path, "-shm"),
        append_suffix(path, "-journal"),
    ];
    for candidate in &candidates {
        validate_derived_path(candidate, &protected, false)?;
    }
    let main_exists = fs::symlink_metadata(path).is_ok();
    let sidecar_exists = candidates[1..]
        .iter()
        .any(|candidate| fs::symlink_metadata(candidate).is_ok());
    if !main_exists {
        if sidecar_exists {
            return Err(ORPHAN_SIDECAR.to_string());
        }
        return Ok(());
    }

    let parent = path.parent().unwrap_or_else(|| Path::new("/"));
    validate_private_parent(parent)?;
    validate_private_regular_file(path)?;
    for candidate in &candidates[1..] {
        if fs::symlink_metadata(candidate).is_ok() {
            validate_private_regular_file(candidate)?;
        }
    }
    identify_existing_index(path)?;

    for candidate in &candidates {
        match fs::symlink_metadata(candidate) {
            Ok(_) => {
                fs::remove_file(candidate).map_err(|_| "FTS index purge failed".to_string())?;
            }
            Err(error) if error.kind() == ErrorKind::NotFound => {}
            Err(_) => return Err("FTS index purge failed".to_string()),
        }
    }
    Ok(())
}

fn validate_query(query: &str) -> Result<Vec<String>, String> {
    if query.chars().count() > MAX_SEARCH_QUERY {
        return Err(format!(
            "query must be a string of at most {MAX_SEARCH_QUERY} characters"
        ));
    }
    if query.chars().any(char::is_control) {
        return Err("query must not contain control characters".to_string());
    }
    let terms: Vec<String> = query.split_whitespace().map(str::to_owned).collect();
    if terms.is_empty() {
        return Err("query must contain at least one search term".to_string());
    }
    if terms.len() > MAX_TERMS {
        return Err(format!("query must contain at most {MAX_TERMS} terms"));
    }
    if !terms
        .iter()
        .any(|term| term.chars().any(char::is_alphanumeric))
    {
        return Err("query must contain a searchable term".to_string());
    }
    Ok(terms)
}

fn validate_int_range(name: &str, value: i64, minimum: i64, maximum: i64) -> Result<(), String> {
    if value < minimum || value > maximum {
        return Err(format!(
            "{name} must be an integer between {minimum} and {maximum}"
        ));
    }
    Ok(())
}

fn validate_identifier(name: &str, value: &str) -> Result<(), String> {
    let length = value.chars().count();
    if !(1..=128).contains(&length) || value.chars().any(char::is_control) {
        return Err(format!(
            "{name} must be 1-128 characters without control characters"
        ));
    }
    Ok(())
}

fn parse_date_bound(value: &str, field: &str) -> Result<String, String> {
    crate::reads::utc_key(value).ok_or_else(|| format!("Invalid ISO-8601 date for '{field}'"))
}

fn validate_search_inputs(
    query: &str,
    chat_jid: Option<&str>,
    after: Option<&str>,
    before: Option<&str>,
    limit: i64,
    page: i64,
    max_chars: i64,
    after_already_checked: bool,
    before_already_checked: bool,
) -> Result<SearchParams, String> {
    let terms = validate_query(query)?;
    validate_int_range("max_chars", max_chars, 1, MAX_MAX_CHARS)?;
    validate_int_range("limit", limit, 1, MAX_PAGE_SIZE)?;
    validate_int_range("page", page, 0, MAX_PAGE)?;
    if let Some(chat_jid) = chat_jid {
        validate_identifier("chat_jid", chat_jid)?;
    }

    let after_key = if after_already_checked {
        after.map(str::to_owned)
    } else {
        match after {
            Some(value) if !value.is_empty() => Some(parse_date_bound(value, "after")?),
            _ => None,
        }
    };
    let before_key = if before_already_checked {
        before.map(str::to_owned)
    } else {
        match before {
            Some(value) if !value.is_empty() => Some(parse_date_bound(value, "before")?),
            _ => None,
        }
    };

    Ok(SearchParams {
        terms,
        chat_jid: chat_jid.map(str::to_owned),
        after_key,
        before_key,
        limit,
        page,
        max_chars: usize::try_from(max_chars).map_err(|_| SYNC_FAILED.to_string())?,
    })
}

fn integer_argument(
    object: &serde_json::Map<String, Value>,
    field: &str,
    default: i64,
    minimum: i64,
    maximum: i64,
) -> Result<i64, String> {
    let Some(value) = object.get(field) else {
        return Ok(default);
    };
    let Some(integer) = value.as_i64() else {
        return Err(format!(
            "{field} must be an integer between {minimum} and {maximum}"
        ));
    };
    validate_int_range(field, integer, minimum, maximum)?;
    Ok(integer)
}

fn optional_identifier_argument(
    object: &serde_json::Map<String, Value>,
    field: &str,
) -> Result<Option<String>, String> {
    match object.get(field) {
        None | Some(Value::Null) => Ok(None),
        Some(Value::String(value)) => {
            validate_identifier(field, value)?;
            Ok(Some(value.clone()))
        }
        Some(_) => Err(format!(
            "{field} must be 1-128 characters without control characters"
        )),
    }
}

fn optional_date_argument(
    object: &serde_json::Map<String, Value>,
    field: &str,
) -> Result<Option<String>, String> {
    let value = match object.get(field) {
        None | Some(Value::Null) => return Ok(None),
        Some(Value::String(value)) => value,
        Some(_) => return Err(format!("Invalid ISO-8601 date for '{field}'")),
    };
    let length = value.chars().count();
    if !(1..=128).contains(&length) {
        return Err(format!("Invalid ISO-8601 date for '{field}'"));
    }
    Ok(Some(parse_date_bound(value, field)?))
}

fn parse_search_args(args: &Value) -> Result<SearchParams, String> {
    let Some(object) = args.as_object() else {
        return Err("Arguments must be an object".to_string());
    };
    let query = match object.get("query") {
        Some(Value::String(query)) => query.as_str(),
        _ => {
            return Err(format!(
                "query must be a string of at most {MAX_SEARCH_QUERY} characters"
            ));
        }
    };
    let max_chars = integer_argument(object, "max_chars", DEFAULT_MAX_CHARS, 1, MAX_MAX_CHARS)?;
    let limit = integer_argument(object, "limit", 20, 1, MAX_PAGE_SIZE)?;
    let page = integer_argument(object, "page", 0, 0, MAX_PAGE)?;
    let chat_jid = optional_identifier_argument(object, "chat_jid")?;
    let after_key = optional_date_argument(object, "after")?;
    let before_key = optional_date_argument(object, "before")?;
    let mut params = validate_search_inputs(
        query,
        chat_jid.as_deref(),
        after_key.as_deref(),
        before_key.as_deref(),
        limit,
        page,
        max_chars,
        true,
        true,
    )?;
    params.chat_jid = chat_jid;
    params.after_key = after_key;
    params.before_key = before_key;
    Ok(params)
}

fn match_expression(terms: &[String]) -> String {
    terms
        .iter()
        .map(|term| format!("\"{}\"", term.replace('"', "\"\"")))
        .collect::<Vec<_>>()
        .join(" AND ")
}

fn search_row_from(row: &rusqlite::Row<'_>) -> Result<SearchRow, String> {
    Ok(SearchRow {
        message_id: python_str(row.get_ref(0).map_err(|_| SEARCH_FAILED.to_string())?),
        chat_jid: python_str(row.get_ref(1).map_err(|_| SEARCH_FAILED.to_string())?),
        sender_name: python_str(row.get_ref(2).map_err(|_| SEARCH_FAILED.to_string())?),
        timestamp_key: python_str(row.get_ref(3).map_err(|_| SEARCH_FAILED.to_string())?),
        is_from_me: sql_truthy(row.get_ref(4).map_err(|_| SEARCH_FAILED.to_string())?),
        media_type: python_str(row.get_ref(5).map_err(|_| SEARCH_FAILED.to_string())?),
        chat_name: python_str(row.get_ref(6).map_err(|_| SEARCH_FAILED.to_string())?),
        content: python_str(row.get_ref(7).map_err(|_| SEARCH_FAILED.to_string())?),
    })
}

fn display_timestamp(timestamp_key: &str) -> String {
    let characters: Vec<char> = timestamp_key.chars().collect();
    if characters.len() >= 19 {
        let date: String = characters[..10].iter().collect();
        let time: String = characters[11..19].iter().collect();
        format!("{date} {time}Z")
    } else {
        timestamp_key.to_string()
    }
}

fn format_search_row(row: &SearchRow) -> String {
    let id_tag = if row.message_id.is_empty() {
        String::new()
    } else {
        format!("[id: {}] ", row.message_id)
    };
    let timestamp = display_timestamp(&row.timestamp_key);
    let mut prefix = format!("[{timestamp}] {id_tag}");
    if !row.chat_name.is_empty() {
        prefix.push_str(&format!("Chat: {} ", row.chat_name));
    }
    let sender = if row.is_from_me {
        "Me"
    } else {
        row.sender_name.as_str()
    };
    let media = if row.media_type.is_empty() {
        String::new()
    } else {
        format!(
            "[{} - Message ID: {} - Chat JID: {}] ",
            row.media_type, row.message_id, row.chat_jid
        )
    };
    format!("{prefix}From: {sender}: {media}{}\n", row.content)
}

fn truncate_chars(value: &str, maximum: usize) -> String {
    value.chars().take(maximum).collect()
}

fn search_with_config(
    config: &Config,
    params: &SearchParams,
    sync: bool,
) -> Result<String, String> {
    let Some(path) = config.fts_path.as_deref() else {
        return Err(FTS_DISABLED.to_string());
    };
    if !config.source_path.is_file() {
        return Err(SOURCE_UNAVAILABLE.to_string());
    }
    let protected = config.protected_paths();
    if sync {
        sync_with_config(config)?;
    } else if !path.exists() {
        return Ok(NO_RESULTS.to_string());
    } else {
        validate_derived_path(path, &protected, false)?;
        assert_source_fresh(path, &config.source_path, &protected)?;
    }
    validate_derived_path(path, &protected, false)?;

    let conn = connect_read(path, &protected)?;
    let expression = match_expression(&params.terms);
    let offset = params
        .page
        .checked_mul(params.limit)
        .ok_or_else(|| SEARCH_FAILED.to_string())?;
    let rows: Vec<SearchRow> = {
        let mut stmt = conn
            .prepare(
                "SELECT d.message_id, d.chat_jid, d.sender_name, d.timestamp_key, \
                 d.is_from_me, d.media_type, d.chat_name, d.content \
                 FROM messages_fts \
                 JOIN fts_documents d ON d.fts_rowid = messages_fts.rowid \
                 WHERE messages_fts MATCH ? \
                   AND (? IS NULL OR d.chat_jid = ?) \
                   AND (? IS NULL OR d.timestamp_key > ?) \
                   AND (? IS NULL OR d.timestamp_key < ?) \
                 ORDER BY bm25(messages_fts), d.timestamp_key DESC, \
                          d.chat_jid ASC, d.message_id ASC \
                 LIMIT ? OFFSET ?",
            )
            .map_err(|_| SEARCH_FAILED.to_string())?;
        let mut query_rows = stmt
            .query(params![
                expression,
                params.chat_jid,
                params.chat_jid,
                params.after_key,
                params.after_key,
                params.before_key,
                params.before_key,
                params.limit,
                offset,
            ])
            .map_err(|_| SEARCH_FAILED.to_string())?;
        let mut rows = Vec::new();
        while let Some(row) = query_rows.next().map_err(|_| SEARCH_FAILED.to_string())? {
            rows.push(search_row_from(row)?);
        }
        rows
    };

    let mut output = String::new();
    let mut output_chars: usize = 0;
    for row in &rows {
        let line = format_search_row(row);
        let line_chars = line.chars().count();
        if output_chars + line_chars > params.max_chars {
            if output.is_empty() {
                output = truncate_chars(&line, params.max_chars);
                output_chars = output.chars().count();
            }
            break;
        }
        output.push_str(&line);
        output_chars += line_chars;
    }
    let _ = output_chars;
    if output.is_empty() {
        Ok(NO_RESULTS.to_string())
    } else {
        Ok(output)
    }
}

/// Search the configured local FTS5 index with bounded, literal terms.
#[allow(clippy::too_many_arguments)]
pub fn search_messages_fts(
    query: &str,
    chat_jid: Option<&str>,
    after: Option<&str>,
    before: Option<&str>,
    limit: i64,
    page: i64,
    max_chars: i64,
    sync: bool,
) -> Result<String, String> {
    let params = validate_search_inputs(
        query, chat_jid, after, before, limit, page, max_chars, false, false,
    )?;
    let Some(config) = load_config()? else {
        return Err(FTS_DISABLED.to_string());
    };
    search_with_config(&config, &params, sync)
}

pub fn call(name: &str, args: &Value) -> Result<Value, String> {
    match name {
        "search_messages_fts" => {
            let params = parse_search_args(args)?;
            let Some(config) = load_config()? else {
                return Err(FTS_DISABLED.to_string());
            };
            let text = search_with_config(&config, &params, true)?;
            Ok(Value::String(text))
        }
        _ => Err("Unknown tool".to_string()),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use rusqlite::Connection;
    use serde_json::json;
    use std::os::unix::fs::{PermissionsExt, symlink};
    use tempfile::TempDir;

    const TEST_SCHEMA: &str = r#"
    CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
    CREATE TABLE messages (
        id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP,
        is_from_me BOOLEAN, media_type TEXT, filename TEXT, url TEXT, media_key BLOB,
        file_sha256 BLOB, file_enc_sha256 BLOB, file_length INTEGER,
        PRIMARY KEY (id, chat_jid), FOREIGN KEY (chat_jid) REFERENCES chats(jid)
    );
    "#;

    const TEST_JOURNAL_SCHEMA: &str = r#"
    CREATE TABLE mcp_changes_v1 (
        seq INTEGER PRIMARY KEY AUTOINCREMENT,
        chat_jid TEXT,
        message_id TEXT,
        nonce INTEGER NOT NULL DEFAULT(random())
    );
    CREATE TRIGGER mcp_msg_ai AFTER INSERT ON messages BEGIN
        INSERT INTO mcp_changes_v1(chat_jid, message_id)
        VALUES (NEW.chat_jid, NEW.id);
    END;
    CREATE TRIGGER mcp_msg_au AFTER UPDATE ON messages BEGIN
        INSERT INTO mcp_changes_v1(chat_jid, message_id)
        VALUES (OLD.chat_jid, OLD.id);
        INSERT INTO mcp_changes_v1(chat_jid, message_id)
        VALUES (NEW.chat_jid, NEW.id);
    END;
    CREATE TRIGGER mcp_msg_ad AFTER DELETE ON messages BEGIN
        INSERT INTO mcp_changes_v1(chat_jid, message_id)
        VALUES (OLD.chat_jid, OLD.id);
    END;
    CREATE TRIGGER mcp_chat_ai AFTER INSERT ON chats BEGIN
        INSERT INTO mcp_changes_v1(chat_jid, message_id) VALUES (NULL, NULL);
    END;
    CREATE TRIGGER mcp_chat_au AFTER UPDATE ON chats
    WHEN OLD.name IS NOT NEW.name OR OLD.jid IS NOT NEW.jid BEGIN
        INSERT INTO mcp_changes_v1(chat_jid, message_id) VALUES (NULL, NULL);
    END;
    CREATE TRIGGER mcp_chat_ad AFTER DELETE ON chats BEGIN
        INSERT INTO mcp_changes_v1(chat_jid, message_id) VALUES (NULL, NULL);
    END;
    CREATE TRIGGER mcp_trim_ai AFTER INSERT ON mcp_changes_v1
    WHEN NEW.seq % 256 = 0 BEGIN
        DELETE FROM mcp_changes_v1 WHERE seq <= NEW.seq - 4096;
    END;
    "#;

    struct Store {
        _tmp: TempDir,
        data_dir: PathBuf,
        db_path: PathBuf,
        session_path: PathBuf,
        fts_path: PathBuf,
    }

    impl Store {
        fn new() -> Self {
            let tmp = TempDir::new().unwrap();
            let data_dir = tmp.path().join("data");
            fs::create_dir(&data_dir).unwrap();
            let db_path = data_dir.join("messages.db");
            let session_path = data_dir.join("whatsapp.db");
            let fts_path = tmp.path().join("fts").join("index.db");
            Connection::open(&db_path)
                .unwrap()
                .execute_batch(TEST_SCHEMA)
                .unwrap();
            Self {
                _tmp: tmp,
                data_dir,
                db_path,
                session_path,
                fts_path,
            }
        }

        fn config(&self) -> Config {
            Config {
                fts_path: Some(self.fts_path.clone()),
                source_path: self.db_path.clone(),
                session_path: self.session_path.clone(),
            }
        }

        fn connection(&self) -> Connection {
            Connection::open(&self.db_path).unwrap()
        }

        fn install_journal(&self) {
            self.connection()
                .execute_batch(TEST_JOURNAL_SCHEMA)
                .unwrap();
        }

        fn chat(&self, jid: &str, name: &str, last_message_time: &str) {
            self.connection()
                .execute(
                    "INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)",
                    params![jid, name, last_message_time],
                )
                .unwrap();
        }

        #[allow(clippy::too_many_arguments)]
        fn message(
            &self,
            message_id: &str,
            chat_jid: &str,
            sender: &str,
            content: &str,
            timestamp: &str,
            is_from_me: i64,
            media_type: Option<&str>,
        ) {
            self.connection()
                .execute(
                    "INSERT INTO messages \
                     (id, chat_jid, sender, content, timestamp, is_from_me, media_type) \
                     VALUES (?, ?, ?, ?, ?, ?, ?)",
                    params![
                        message_id, chat_jid, sender, content, timestamp, is_from_me, media_type
                    ],
                )
                .unwrap();
        }

        fn update(&self, message_id: &str, chat_jid: &str, content: &str) {
            self.connection()
                .execute(
                    "UPDATE messages SET content = ? WHERE id = ? AND chat_jid = ?",
                    params![content, message_id, chat_jid],
                )
                .unwrap();
        }

        fn delete(&self, message_id: &str, chat_jid: &str) {
            self.connection()
                .execute(
                    "DELETE FROM messages WHERE id = ? AND chat_jid = ?",
                    params![message_id, chat_jid],
                )
                .unwrap();
        }
    }

    fn run_search(
        config: &Config,
        query: &str,
        chat_jid: Option<&str>,
        after: Option<&str>,
        before: Option<&str>,
        limit: i64,
        page: i64,
        max_chars: i64,
        sync: bool,
    ) -> Result<String, String> {
        let params = validate_search_inputs(
            query, chat_jid, after, before, limit, page, max_chars, false, false,
        )?;
        search_with_config(config, &params, sync)
    }

    fn default_search(config: &Config, query: &str) -> Result<String, String> {
        run_search(config, query, None, None, None, 20, 0, 12_000, true)
    }

    #[test]
    fn utc_keys_match_oracle_cases() {
        let cases = [
            (
                "2025-01-02T03:04:05",
                Some("2025-01-02T03:04:05.000000000Z"),
            ),
            (
                "2025-01-02 03:04:05",
                Some("2025-01-02T03:04:05.000000000Z"),
            ),
            (
                "2025-01-02T03:04:05.123456789Z",
                Some("2025-01-02T03:04:05.123456789Z"),
            ),
            (
                "2025-01-02T03:04:05+05:30",
                Some("2025-01-01T21:34:05.000000000Z"),
            ),
            (
                "2025-01-02T03:04:05.123456789+0530",
                Some("2025-01-01T21:34:05.123456789Z"),
            ),
            ("20250102T030405Z", Some("2025-01-02T03:04:05.000000000Z")),
            ("2025-01-02", Some("2025-01-02T00:00:00.000000000Z")),
            ("2025W011", Some("2024-12-30T00:00:00.000000000Z")),
            ("2025-W01-1", Some("2024-12-30T00:00:00.000000000Z")),
            (
                "2025-01-02T03:04:05.1234567890Z",
                Some("2025-01-02T03:04:05.123456789Z"),
            ),
            ("2025-01-02T03:04:05.1234567891Z", None),
            (
                "2025-01-02T03:04:05+00:00",
                Some("2025-01-02T03:04:05.000000000Z"),
            ),
            ("2025-01-02T24:00:00", None),
            ("2025-01-02T24:00:01", None),
            ("not-a-date", None),
            ("", None),
            ("2025-02-30T00:00:00Z", None),
            ("2025-01-02T25:00:00Z", None),
        ];
        for (input, expected) in cases {
            assert_eq!(
                crate::reads::utc_key(input).as_deref(),
                expected,
                "input {input:?}"
            );
        }
    }

    #[test]
    fn formats_orders_filters_and_paginates() {
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06");
        store.chat("200@s.whatsapp.net", "Direct chat", "2025-01-01 00:00:00");
        store.message(
            "m1",
            "100@g.us",
            "200",
            "alpha beta",
            "2025-01-02 03:04:05",
            1,
            None,
        );
        store.message(
            "m2",
            "100@g.us",
            "200",
            "gamma alpha",
            "2025-01-02 03:04:04",
            0,
            None,
        );
        store.message(
            "m3",
            "200@s.whatsapp.net",
            "200",
            "alpha direct",
            "2025-01-01 00:00:00",
            0,
            None,
        );
        store.message(
            "m4",
            "100@g.us",
            "200",
            "beta only",
            "2025-01-02 03:04:03",
            0,
            None,
        );
        let source_before = fs::read(&store.db_path).unwrap();
        let config = store.config();

        let text = default_search(&config, "alpha").unwrap();
        assert!(
            text.contains(
                "[2025-01-02 03:04:05Z] [id: m1] Chat: Fixture chat From: Me: alpha beta"
            )
        );
        assert!(text.contains("[id: m2] Chat: Fixture chat From: 200: gamma alpha"));
        assert!(text.find("[id: m1]").unwrap() < text.find("[id: m2]").unwrap());
        assert_eq!(fs::read(&store.db_path).unwrap(), source_before);

        let chat_text = run_search(
            &config,
            "alpha",
            Some("100@g.us"),
            None,
            None,
            20,
            0,
            12_000,
            true,
        )
        .unwrap();
        assert!(!chat_text.contains("m3"));
        let direct_text = run_search(
            &config,
            "alpha",
            Some("200@s.whatsapp.net"),
            None,
            None,
            20,
            0,
            12_000,
            true,
        )
        .unwrap();
        assert!(direct_text.contains("m3"));
        assert!(direct_text.contains("From: Direct chat: alpha direct"));

        let after_text = run_search(
            &config,
            "alpha",
            None,
            Some("2025-01-02T03:04:04Z"),
            None,
            20,
            0,
            12_000,
            true,
        )
        .unwrap();
        assert!(after_text.contains("m1"));
        assert!(!after_text.contains("m2"));
        let before_text = run_search(
            &config,
            "alpha",
            None,
            None,
            Some("2025-01-02T03:04:05Z"),
            20,
            0,
            12_000,
            true,
        )
        .unwrap();
        assert!(before_text.contains("m2"));
        assert!(!before_text.contains("m1"));

        let page0 = run_search(&config, "alpha", None, None, None, 1, 0, 12_000, true).unwrap();
        let page1 = run_search(&config, "alpha", None, None, None, 1, 1, 12_000, true).unwrap();
        assert!(page0.contains("m1"));
        assert!(page1.contains("m2"));
        assert_ne!(page0, page1);
    }

    #[test]
    fn reconciles_edits_revokes_inserts_and_deletes() {
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06");
        store.chat("200@s.whatsapp.net", "Direct chat", "2025-01-01 00:00:00");
        store.message(
            "m1",
            "100@g.us",
            "200",
            "alpha beta",
            "2025-01-02 03:04:05",
            1,
            None,
        );
        store.message(
            "m2",
            "100@g.us",
            "200",
            "gamma alpha",
            "2025-01-02 03:04:04",
            0,
            None,
        );
        store.message(
            "m3",
            "200@s.whatsapp.net",
            "200",
            "alpha direct",
            "2025-01-01 00:00:00",
            0,
            None,
        );
        store.message(
            "m4",
            "100@g.us",
            "200",
            "beta only",
            "2025-01-02 03:04:03",
            0,
            None,
        );
        let config = store.config();
        assert!(
            default_search(&config, "alpha")
                .unwrap()
                .contains("alpha beta")
        );

        store.update("m1", "100@g.us", "edited visible");
        assert!(
            default_search(&config, "visible")
                .unwrap()
                .contains("edited visible")
        );
        assert!(!default_search(&config, "alpha").unwrap().contains("m1"));

        store.update("m1", "100@g.us", "[Message deleted]");
        assert!(
            default_search(&config, "deleted")
                .unwrap()
                .contains("[Message deleted]")
        );
        assert!(!default_search(&config, "visible").unwrap().contains("m1"));

        store.message(
            "m5",
            "100@g.us",
            "200",
            "inserted needle",
            "2025-01-02 03:04:07",
            0,
            None,
        );
        assert!(default_search(&config, "needle").unwrap().contains("m5"));

        store.delete("m5", "100@g.us");
        assert!(!default_search(&config, "needle").unwrap().contains("m5"));
        assert_eq!(sync_with_config(&config).unwrap(), 4);
    }

    #[test]
    fn prune_stale_documents_handles_more_than_one_batch() {
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06");
        for i in 0..600 {
            store.message(
                &format!("m{i}"),
                "100@g.us",
                "200@s.whatsapp.net",
                &format!("keep{i} needle"),
                "2025-01-02 03:04:06",
                0,
                None,
            );
        }
        let config = store.config();
        assert_eq!(sync_with_config(&config).unwrap(), 600);
        for i in 0..550 {
            store.delete(&format!("m{i}"), "100@g.us");
        }

        assert_eq!(sync_with_config(&config).unwrap(), 50);

        let derived = Connection::open(&store.fts_path).unwrap();
        let documents: i64 = derived
            .query_row("SELECT COUNT(*) FROM fts_documents", [], |row| row.get(0))
            .unwrap();
        let indexed: i64 = derived
            .query_row("SELECT COUNT(*) FROM messages_fts", [], |row| row.get(0))
            .unwrap();
        assert_eq!(documents, 50);
        assert_eq!(indexed, 50);
        assert!(
            default_search(&config, "keep599")
                .unwrap()
                .contains("keep599")
        );
        assert!(!default_search(&config, "keep0").unwrap().contains("keep0"));
    }

    #[test]
    fn sync_false_refuses_stale_or_unmarked_index() {
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06");
        store.message(
            "m1",
            "100@g.us",
            "200",
            "alpha beta",
            "2025-01-02 03:04:05",
            1,
            None,
        );
        let config = store.config();
        assert!(
            default_search(&config, "alpha")
                .unwrap()
                .contains("alpha beta")
        );

        store.update("m1", "100@g.us", "stale replacement text");
        let error =
            run_search(&config, "stale", None, None, None, 20, 0, 12_000, false).unwrap_err();
        assert!(error.contains("stale; run sync"), "{error}");
        assert!(
            default_search(&config, "stale")
                .unwrap()
                .contains("stale replacement")
        );

        Connection::open(&store.fts_path)
            .unwrap()
            .execute("DELETE FROM fts_meta WHERE key LIKE 'source_%'", [])
            .unwrap();
        let error =
            run_search(&config, "stale", None, None, None, 20, 0, 12_000, false).unwrap_err();
        assert!(error.contains("stale; run sync"), "{error}");
    }

    #[test]
    fn sync_false_detects_same_size_same_mtime_change_counter() {
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06");
        store.message(
            "m1",
            "100@g.us",
            "200",
            "alpha beta",
            "2025-01-02 03:04:05",
            1,
            None,
        );
        let config = store.config();
        default_search(&config, "alpha").unwrap();
        let before_meta = fs::metadata(&store.db_path).unwrap();
        let before_modified = before_meta.modified().unwrap();
        let before_size = before_meta.len();
        store.update("m1", "100@g.us", "ALPHA BETA");
        let after_meta = fs::metadata(&store.db_path).unwrap();
        assert_eq!(after_meta.len(), before_size);
        let file = OpenOptions::new().write(true).open(&store.db_path).unwrap();
        let times = fs::FileTimes::new().set_modified(before_modified);
        file.set_times(times).unwrap();
        let error =
            run_search(&config, "ALPHA", None, None, None, 20, 0, 12_000, false).unwrap_err();
        assert!(error.contains("stale"), "{error}");
    }

    #[test]
    fn query_is_literal_bounded_and_validated() {
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06");
        store.message(
            "m1",
            "100@g.us",
            "200",
            "alpha beta",
            "2025-01-02 03:04:05",
            1,
            None,
        );
        store.message(
            "m4",
            "100@g.us",
            "200",
            "beta only",
            "2025-01-02 03:04:03",
            0,
            None,
        );
        let config = store.config();
        assert_eq!(
            default_search(&config, "nothing-here").unwrap(),
            "No messages to display."
        );
        for query in [
            "alpha\" OR \"beta",
            "NEAR(alpha beta)",
            "chat_jid:secret",
            "alpha OR beta",
        ] {
            let text = default_search(&config, query).unwrap();
            assert!(!text.contains("m4"), "query {query:?}");
        }
        for query in [
            "",
            "   ",
            "*",
            "***",
            "alpha\0beta",
            "x".repeat(513).as_str(),
            "term ".repeat(33).trim(),
        ] {
            assert!(
                run_search(&config, query, None, None, None, 20, 0, 12_000, true).is_err(),
                "query {query:?}"
            );
        }

        let valid = parse_search_args(&json!({
            "query": "alpha",
            "chat_jid": "100@g.us",
            "after": "2025-01-02T00:00:00Z",
            "limit": 50,
            "page": 1000,
            "max_chars": 20000
        }))
        .unwrap();
        assert_eq!(valid.limit, 50);
        assert_eq!(valid.page, 1000);
        assert_eq!(valid.max_chars, 20_000);
        for args in [
            json!({"query": "x", "max_chars": 0}),
            json!({"query": "x", "max_chars": 20_001}),
            json!({"query": "x", "limit": 0}),
            json!({"query": "x", "limit": 51}),
            json!({"query": "x", "page": -1}),
            json!({"query": "x", "page": 1001}),
            json!({"query": "x", "chat_jid": ""}),
            json!({"query": "x", "chat_jid": "bad\u{0}jid"}),
            json!({"query": "x", "after": ""}),
            json!({"query": "x", "after": "not-a-date"}),
            json!({"query": 1}),
        ] {
            assert!(parse_search_args(&args).is_err(), "args {args}");
        }
    }

    #[test]
    fn enforces_character_budget() {
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06");
        let content = format!("alpha {}", "x".repeat(200));
        store.message(
            "large",
            "100@g.us",
            "200",
            &content,
            "2025-01-02 03:04:08",
            0,
            None,
        );
        let config = store.config();
        let text = run_search(&config, "alpha", None, None, None, 1, 0, 40, true).unwrap();
        assert!(text.chars().count() <= 40);
        assert!(text.contains("[id: large]"));
    }

    #[test]
    fn path_safety_alias_symlink_hardlink_and_sidecars_fail_closed() {
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06");
        store.message(
            "m1",
            "100@g.us",
            "200",
            "alpha",
            "2025-01-02 03:04:05",
            1,
            None,
        );

        assert_eq!(
            fts_path_from(Some(OsStr::new("relative/index.db"))).unwrap_err(),
            "WHATSAPP_MCP_FTS_DB_PATH must be absolute"
        );
        assert_eq!(
            source_paths_from(Some(OsStr::new("relative"))).unwrap_err(),
            "WHATSAPP_MCP_DATA_DIR must be absolute"
        );
        let disabled = Config {
            fts_path: None,
            source_path: store.db_path.clone(),
            session_path: store.session_path.clone(),
        };
        assert_eq!(
            default_search(&disabled, "alpha").unwrap_err(),
            "FTS search is disabled"
        );
        assert!(!store.db_path.parent().unwrap().join("fts").exists());

        let mut missing_config = store.config();
        missing_config.source_path = store.data_dir.join("missing.db");
        assert_eq!(
            default_search(&missing_config, "alpha").unwrap_err(),
            "Message database is unavailable"
        );

        for protected in [
            store.db_path.clone(),
            store.data_dir.join("whatsapp.db"),
            append_suffix(&store.db_path, "-wal"),
            append_suffix(&store.db_path, "-journal"),
        ] {
            if protected != store.db_path {
                fs::write(&protected, b"sentinel").unwrap();
            }
            let before = if protected.exists() {
                Some(fs::read(&protected).unwrap())
            } else {
                None
            };
            let mut config = store.config();
            config.fts_path = Some(protected.clone());
            let error = default_search(&config, "alpha").unwrap_err();
            assert!(error.contains("alias"), "path {protected:?}: {error}");
            if let Some(before) = before {
                assert_eq!(fs::read(&protected).unwrap(), before);
            }
            assert!(!store.fts_path.exists());
        }

        let source_link = store._tmp.path().join("source-link.db");
        symlink(&store.db_path, &source_link).unwrap();
        let mut config = store.config();
        config.fts_path = Some(source_link);
        let error = default_search(&config, "alpha").unwrap_err();
        assert!(error.contains("symlink"), "{error}");

        let parent_link = store._tmp.path().join("linked-parent");
        symlink(&store.data_dir, &parent_link).unwrap();
        let mut config = store.config();
        config.fts_path = Some(parent_link.join("index.db"));
        let error = default_search(&config, "alpha").unwrap_err();
        assert!(error.contains("symlink"), "{error}");

        let source_hardlink = store._tmp.path().join("source-hardlink.db");
        fs::hard_link(&store.db_path, &source_hardlink).unwrap();
        let mut config = store.config();
        config.fts_path = Some(source_hardlink);
        let error = default_search(&config, "alpha").unwrap_err();
        assert!(error.contains("alias"), "{error}");
    }

    #[test]
    fn private_permissions_delete_journal_and_private_file_safety() {
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06");
        store.message(
            "m1",
            "100@g.us",
            "200",
            "alpha",
            "2025-01-02 03:04:05",
            1,
            None,
        );
        let source_mode = fs::metadata(&store.db_path).unwrap().permissions().mode() & 0o777;
        let config = store.config();
        default_search(&config, "alpha").unwrap();
        assert_eq!(
            fs::metadata(store.fts_path.parent().unwrap())
                .unwrap()
                .permissions()
                .mode()
                & 0o777,
            0o700
        );
        assert_eq!(
            fs::metadata(&store.fts_path).unwrap().permissions().mode() & 0o777,
            0o600
        );
        assert_eq!(
            fs::metadata(&store.db_path).unwrap().permissions().mode() & 0o777,
            source_mode
        );
        assert!(!append_suffix(&store.fts_path, "-wal").exists());
        assert!(!append_suffix(&store.fts_path, "-shm").exists());
        let journal: String = Connection::open(&store.fts_path)
            .unwrap()
            .query_row("PRAGMA journal_mode", [], |row| row.get(0))
            .unwrap();
        assert_eq!(journal.to_ascii_lowercase(), "delete");

        let read_conn = connect_read(&store.fts_path, &config.protected_paths()).unwrap();
        let busy: i64 = read_conn
            .query_row("PRAGMA busy_timeout", [], |row| row.get(0))
            .unwrap();
        assert_eq!(busy, 5000);

        let target = store._tmp.path().join("private-target");
        fs::write(&target, b"keep this").unwrap();
        fs::set_permissions(&target, fs::Permissions::from_mode(0o644)).unwrap();
        let link = store._tmp.path().join("private-link");
        symlink(&target, &link).unwrap();
        let error = ensure_private_file(&link).unwrap_err();
        assert!(
            error.contains("regular") || error.contains("symlink"),
            "{error}"
        );
        assert_eq!(
            fs::metadata(&target).unwrap().permissions().mode() & 0o777,
            0o644
        );
        assert_eq!(fs::read(&target).unwrap(), b"keep this");

        let created = store._tmp.path().join("private-created");
        ensure_private_file(&created).unwrap();
        assert_eq!(
            fs::metadata(&created).unwrap().permissions().mode() & 0o777,
            0o600
        );
    }

    #[test]
    fn purge_removes_only_derived_files_and_refuses_source_alias() {
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06");
        store.message(
            "m1",
            "100@g.us",
            "200",
            "alpha",
            "2025-01-02 03:04:05",
            1,
            None,
        );
        let config = store.config();
        default_search(&config, "alpha").unwrap();
        let source_before = fs::read(&store.db_path).unwrap();
        fs::write(append_suffix(&store.fts_path, "-wal"), b"").unwrap();
        fs::write(append_suffix(&store.fts_path, "-shm"), b"").unwrap();
        set_mode(&append_suffix(&store.fts_path, "-wal"), 0o600);
        set_mode(&append_suffix(&store.fts_path, "-shm"), 0o600);

        let error =
            purge_with_paths(&store.db_path, &store.db_path, &store.session_path).unwrap_err();
        assert!(error.contains("alias"), "{error}");
        assert!(store.db_path.exists());

        purge_with_paths(&store.fts_path, &store.db_path, &store.session_path).unwrap();
        assert!(!store.fts_path.exists());
        for suffix in ["-wal", "-shm", "-journal"] {
            assert!(!append_suffix(&store.fts_path, suffix).exists());
        }
        assert_eq!(fs::read(&store.db_path).unwrap(), source_before);
    }

    #[test]
    fn rejects_source_and_session_sidecar_aliases_for_all_operations() {
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06");
        store.message(
            "m1",
            "100@g.us",
            "200",
            "alpha",
            "2025-01-02 03:04:05",
            1,
            None,
        );
        for base in [store.db_path.clone(), store.data_dir.join("whatsapp.db")] {
            if !base.exists() {
                fs::write(&base, b"").unwrap();
            }
            for suffix in ["-wal", "-shm", "-journal"] {
                let alias = append_suffix(&base, suffix);
                fs::write(&alias, b"sidecar sentinel").unwrap();
                let before = fs::read(&alias).unwrap();
                let mut config = store.config();
                config.fts_path = Some(alias.clone());
                let error = sync_with_config(&config).unwrap_err();
                assert!(error.contains("alias"), "{error}");
                let error = default_search(&config, "alpha").unwrap_err();
                assert!(error.contains("alias"), "{error}");
                let error =
                    purge_with_paths(&alias, &store.db_path, &store.session_path).unwrap_err();
                assert!(error.contains("alias"), "{error}");
                assert_eq!(fs::read(&alias).unwrap(), before);
                assert!(!store.fts_path.exists());
            }
        }
    }

    fn set_mode(path: &Path, mode: u32) {
        fs::set_permissions(path, fs::Permissions::from_mode(mode)).unwrap();
    }

    fn private_parent(store: &Store) {
        let parent = store.fts_path.parent().unwrap();
        fs::create_dir_all(parent).unwrap();
        set_mode(parent, 0o700);
    }

    fn has_message(store: &Store) {
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06");
        store.message(
            "m1",
            "100@g.us",
            "200",
            "alpha",
            "2025-01-02 03:04:05",
            1,
            None,
        );
    }

    #[test]
    fn rejects_unrelated_regular_file_and_arbitrary_sqlite_without_modification() {
        for mode in [0o600, 0o644] {
            let store = Store::new();
            has_message(&store);
            private_parent(&store);
            fs::write(&store.fts_path, b"not an index").unwrap();
            set_mode(&store.fts_path, mode);
            let before = fs::read(&store.fts_path).unwrap();
            let config = store.config();

            assert!(sync_with_config(&config).is_err());
            assert_eq!(fs::read(&store.fts_path).unwrap(), before);
            assert_eq!(
                fs::metadata(&store.fts_path).unwrap().permissions().mode() & 0o777,
                mode
            );
            assert!(
                purge_with_paths(&store.fts_path, &store.db_path, &store.session_path).is_err()
            );
            assert!(store.fts_path.exists());
            assert_eq!(fs::read(&store.fts_path).unwrap(), before);
            assert_eq!(
                fs::metadata(&store.fts_path).unwrap().permissions().mode() & 0o777,
                mode
            );
        }

        let store = Store::new();
        has_message(&store);
        private_parent(&store);
        {
            let conn = Connection::open(&store.fts_path).unwrap();
            conn.execute_batch(
                "CREATE TABLE arbitrary (value TEXT); INSERT INTO arbitrary VALUES ('keep');",
            )
            .unwrap();
        }
        set_mode(&store.fts_path, 0o600);
        let before = fs::read(&store.fts_path).unwrap();
        let config = store.config();
        assert!(sync_with_config(&config).is_err());
        assert_eq!(fs::read(&store.fts_path).unwrap(), before);
        assert!(purge_with_paths(&store.fts_path, &store.db_path, &store.session_path).is_err());
        assert!(store.fts_path.exists());
        assert_eq!(fs::read(&store.fts_path).unwrap(), before);
    }

    #[test]
    fn rejects_orphan_and_invalid_sidecars_before_any_deletion() {
        let store = Store::new();
        has_message(&store);
        private_parent(&store);
        let sidecar = append_suffix(&store.fts_path, "-wal");
        fs::write(&sidecar, b"orphan").unwrap();
        set_mode(&sidecar, 0o600);
        let before = fs::read(&sidecar).unwrap();
        assert!(sync_with_config(&store.config()).is_err());
        assert!(!store.fts_path.exists());
        assert_eq!(fs::read(&sidecar).unwrap(), before);
        assert!(purge_with_paths(&store.fts_path, &store.db_path, &store.session_path).is_err());
        assert!(!store.fts_path.exists());
        assert_eq!(fs::read(&sidecar).unwrap(), before);

        let store = Store::new();
        has_message(&store);
        default_search(&store.config(), "alpha").unwrap();
        let sidecar = append_suffix(&store.fts_path, "-shm");
        fs::create_dir(&sidecar).unwrap();
        assert!(purge_with_paths(&store.fts_path, &store.db_path, &store.session_path).is_err());
        assert!(store.fts_path.exists());
    }

    #[test]
    fn rejects_nonprivate_and_symlink_indexes_without_chmod_deletion() {
        let store = Store::new();
        has_message(&store);
        default_search(&store.config(), "alpha").unwrap();
        set_mode(&store.fts_path, 0o644);
        assert!(sync_with_config(&store.config()).is_err());
        assert_eq!(
            fs::metadata(&store.fts_path).unwrap().permissions().mode() & 0o777,
            0o644
        );
        assert!(purge_with_paths(&store.fts_path, &store.db_path, &store.session_path).is_err());
        assert!(store.fts_path.exists());
        assert_eq!(
            fs::metadata(&store.fts_path).unwrap().permissions().mode() & 0o777,
            0o644
        );

        let store = Store::new();
        has_message(&store);
        default_search(&store.config(), "alpha").unwrap();
        let victim = store._tmp.path().join("victim");
        fs::write(&victim, b"keep").unwrap();
        set_mode(&victim, 0o600);
        let sidecar = append_suffix(&store.fts_path, "-wal");
        symlink(&victim, &sidecar).unwrap();
        assert!(purge_with_paths(&store.fts_path, &store.db_path, &store.session_path).is_err());
        assert!(store.fts_path.exists());
        assert!(sidecar.exists());
        assert_eq!(fs::read(&victim).unwrap(), b"keep");
    }

    #[test]
    fn accepts_existing_python_format_private_index() {
        let store = Store::new();
        has_message(&store);
        private_parent(&store);
        {
            let conn = Connection::open(&store.fts_path).unwrap();
            conn.execute_batch(SCHEMA).unwrap();
            conn.execute(
                "INSERT INTO fts_meta (key, value) VALUES ('schema_version', ?)",
                params![SCHEMA_VERSION],
            )
            .unwrap();
        }
        set_mode(&store.fts_path, 0o600);
        assert_eq!(sync_with_config(&store.config()).unwrap(), 1);
        purge_with_paths(&store.fts_path, &store.db_path, &store.session_path).unwrap();
        assert!(!store.fts_path.exists());
    }

    #[test]
    fn reconcile_prepares_statements_once_not_per_row() {
        use rusqlite::hooks::{AuthContext, Authorization};
        use std::sync::Arc;
        use std::sync::atomic::{AtomicUsize, Ordering};

        fn run(rows: usize) -> (usize, usize) {
            let store = Store::new();
            store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06");
            for i in 0..rows {
                store.message(
                    &format!("m{i}"),
                    "100@g.us",
                    "200@s.whatsapp.net",
                    &format!("content {i} needle"),
                    &format!("2025-01-02 03:04:{i:02}"),
                    0,
                    None,
                );
            }
            let source = open_source(&store.db_path).unwrap();
            source.execute_batch("PRAGMA query_only=ON; BEGIN").unwrap();
            let state = source_state(&store.db_path, Some(&source)).unwrap();
            let mut derived = Connection::open_in_memory().unwrap();
            ensure_schema(&derived).unwrap();
            derived.execute_batch("BEGIN IMMEDIATE").unwrap();
            let preparations = Arc::new(AtomicUsize::new(0));
            let counter = Arc::clone(&preparations);
            derived
                .authorizer(Some(move |_: AuthContext<'_>| {
                    counter.fetch_add(1, Ordering::Relaxed);
                    Authorization::Allow
                }))
                .unwrap();
            let indexed = reconcile_derived(&source, &derived, &state).unwrap();
            let count = preparations.load(Ordering::Relaxed);
            derived.execute_batch("COMMIT").unwrap();
            source.execute_batch("ROLLBACK").unwrap();
            (indexed, count)
        }

        let (indexed_one, count_one) = run(1);
        let (indexed_ten, count_ten) = run(10);
        assert_eq!(indexed_one, 1);
        assert_eq!(indexed_ten, 10);
        assert_eq!(
            count_one, count_ten,
            "statement preparation count grew with source rows: {count_one} -> {count_ten}"
        );
    }

    #[test]
    fn unchanged_resync_does_not_rewrite_documents() {
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06");
        for i in 0..10 {
            store.message(
                &format!("m{i}"),
                "100@g.us",
                "200@s.whatsapp.net",
                &format!("content {i} needle"),
                &format!("2025-01-02 03:04:{i:02}"),
                0,
                None,
            );
        }
        let config = store.config();
        assert_eq!(sync_with_config(&config).unwrap(), 10);
        {
            let derived = Connection::open(&store.fts_path).unwrap();
            derived
                .execute_batch(
                    "CREATE TABLE rewrite_audit (updates INTEGER NOT NULL); \
                     INSERT INTO rewrite_audit VALUES (0); \
                     CREATE TRIGGER audit_document_updates AFTER UPDATE ON fts_documents \
                     BEGIN UPDATE rewrite_audit SET updates = updates + 1; END;",
                )
                .unwrap();
        }

        assert_eq!(sync_with_config(&config).unwrap(), 10);

        let derived = Connection::open(&store.fts_path).unwrap();
        let updates: i64 = derived
            .query_row("SELECT updates FROM rewrite_audit", [], |row| row.get(0))
            .unwrap();
        assert_eq!(
            updates, 0,
            "unchanged resync rewrote {updates} document rows"
        );
    }

    #[test]
    fn failed_partial_sync_rolls_back_index_and_source_state() {
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06");
        store.message(
            "m1",
            "100@g.us",
            "200@s.whatsapp.net",
            "alpha",
            "2025-01-02 03:04:05",
            0,
            None,
        );
        store.message(
            "m2",
            "100@g.us",
            "200@s.whatsapp.net",
            "beta",
            "2025-01-02 03:04:06",
            0,
            None,
        );
        let config = store.config();
        assert_eq!(sync_with_config(&config).unwrap(), 2);
        let generation_before: i64 = Connection::open(&store.fts_path)
            .unwrap()
            .query_row(
                "SELECT value FROM fts_meta WHERE key = 'generation'",
                [],
                |row| row.get(0),
            )
            .unwrap();
        store.update("m1", "100@g.us", "changed alpha");
        store.update("m2", "100@g.us", "changed beta");
        {
            let derived = Connection::open(&store.fts_path).unwrap();
            derived
                .execute_batch(
                    "CREATE TRIGGER fail_sync BEFORE UPDATE ON fts_documents \
                     WHEN NEW.message_id = 'm2' \
                     BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END;",
                )
                .unwrap();
        }

        assert!(sync_with_config(&config).is_err());

        {
            let derived = Connection::open(&store.fts_path).unwrap();
            let generation: i64 = derived
                .query_row(
                    "SELECT value FROM fts_meta WHERE key = 'generation'",
                    [],
                    |row| row.get(0),
                )
                .unwrap();
            assert_eq!(generation, generation_before);
            let old_hits: i64 = derived
                .query_row(
                    "SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH '\"alpha\"'",
                    [],
                    |row| row.get(0),
                )
                .unwrap();
            assert_eq!(old_hits, 1);
            let new_hits: i64 = derived
                .query_row(
                    "SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH '\"changed\"'",
                    [],
                    |row| row.get(0),
                )
                .unwrap();
            assert_eq!(new_hits, 0);
            let contents: Vec<(String, String)> = {
                let mut stmt = derived
                    .prepare("SELECT message_id, content FROM fts_documents ORDER BY message_id")
                    .unwrap();
                stmt.query_map([], |row| Ok((row.get(0)?, row.get(1)?)))
                    .unwrap()
                    .map(Result::unwrap)
                    .collect()
            };
            assert_eq!(
                contents,
                vec![
                    ("m1".to_string(), "alpha".to_string()),
                    ("m2".to_string(), "beta".to_string()),
                ]
            );
            derived.execute_batch("DROP TRIGGER fail_sync;").unwrap();
        }

        assert_eq!(sync_with_config(&config).unwrap(), 2);
        assert!(
            default_search(&config, "changed")
                .unwrap()
                .contains("changed alpha")
        );
    }

    fn second_config(store: &Store, name: &str) -> Config {
        Config {
            fts_path: Some(store.fts_path.parent().unwrap().join(name)),
            source_path: store.db_path.clone(),
            session_path: store.session_path.clone(),
        }
    }

    fn index_snapshot(
        config: &Config,
    ) -> (
        Vec<(
            String,
            String,
            String,
            String,
            String,
            i64,
            String,
            String,
            String,
        )>,
        Vec<String>,
        i64,
    ) {
        let conn = Connection::open(config.fts_path.as_ref().unwrap()).unwrap();
        let docs = {
            let mut stmt = conn
                .prepare(
                    "SELECT doc_key, message_id, chat_jid, sender_name, timestamp_key, \
                     is_from_me, media_type, chat_name, content \
                     FROM fts_documents ORDER BY doc_key",
                )
                .unwrap();
            stmt.query_map([], |row| {
                Ok((
                    row.get(0)?,
                    row.get(1)?,
                    row.get(2)?,
                    row.get(3)?,
                    row.get(4)?,
                    row.get(5)?,
                    row.get(6)?,
                    row.get(7)?,
                    row.get(8)?,
                ))
            })
            .unwrap()
            .map(Result::unwrap)
            .collect()
        };
        let fts = {
            let mut stmt = conn
                .prepare("SELECT content FROM messages_fts ORDER BY content, rowid")
                .unwrap();
            stmt.query_map([], |row| row.get(0))
                .unwrap()
                .map(Result::unwrap)
                .collect()
        };
        let count = conn
            .query_row("SELECT COUNT(*) FROM fts_documents", [], |row| row.get(0))
            .unwrap();
        (docs, fts, count)
    }

    fn meta_value(config: &Config, key: &str) -> Option<i64> {
        Connection::open(config.fts_path.as_ref().unwrap())
            .unwrap()
            .query_row(
                "SELECT value FROM fts_meta WHERE key = ?",
                params![key],
                |row| row.get(0),
            )
            .optional()
            .unwrap()
    }

    #[test]
    fn full_sync_stores_cursor_for_empty_journal_then_advances_incrementally() {
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06");
        store.message(
            "m1",
            "100@g.us",
            "200",
            "alpha beta",
            "2025-01-02 03:04:05",
            1,
            None,
        );
        store.install_journal();
        let config = store.config();
        assert_eq!(sync_with_config(&config).unwrap(), 1);
        assert_eq!(meta_value(&config, "change_cursor_seq"), Some(0));
        assert_eq!(meta_value(&config, "change_cursor_nonce"), Some(0));
        assert_eq!(meta_value(&config, "document_count"), Some(1));

        store.update("m1", "100@g.us", "first change");
        reset_full_source_state_scans();
        assert_eq!(sync_with_config(&config).unwrap(), 1);
        assert!(
            full_source_state_scans() > 0,
            "zero cursor first delta must force full reconciliation"
        );
        let cursor_seq = meta_value(&config, "change_cursor_seq").unwrap();
        assert!(cursor_seq > 0, "first delta did not establish cursor");
        assert!(meta_value(&config, "change_cursor_nonce").is_some());

        store.update("m1", "100@g.us", "changed alpha");
        reset_full_source_state_scans();
        assert_eq!(sync_with_config(&config).unwrap(), 1);
        assert_eq!(
            full_source_state_scans(),
            0,
            "incremental sync scanned the full source state"
        );
        assert!(meta_value(&config, "change_cursor_seq").unwrap() > cursor_seq);
        let cursor_seq = meta_value(&config, "change_cursor_seq").unwrap();
        assert_eq!(sync_with_config(&config).unwrap(), 1);
        assert_eq!(
            full_source_state_scans(),
            0,
            "untouched incremental sync scanned the full source state"
        );
        assert_eq!(meta_value(&config, "change_cursor_seq"), Some(cursor_seq));
        assert!(
            default_search(&config, "changed")
                .unwrap()
                .contains("changed alpha")
        );
        assert!(
            !default_search(&config, "beta")
                .unwrap()
                .contains("alpha beta")
        );
        assert_eq!(meta_value(&config, "document_count"), Some(1));
    }

    #[test]
    fn incremental_delta_path_matches_full_reconciliation() {
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:10");
        store.chat("200@s.whatsapp.net", "Alice", "2025-01-02 03:04:10");
        store.message(
            "m0",
            "100@g.us",
            "200@s.whatsapp.net",
            "seed alpha",
            "2025-01-02 03:04:05",
            0,
            None,
        );
        store.message(
            "to-delete",
            "100@g.us",
            "200@s.whatsapp.net",
            "to delete",
            "2025-01-02 03:04:06",
            0,
            None,
        );
        store.install_journal();
        let config = store.config();
        assert_eq!(sync_with_config(&config).unwrap(), 2);
        assert_eq!(meta_value(&config, "change_cursor_seq"), Some(0));
        store.update("m0", "100@g.us", "warm cursor");
        assert_eq!(sync_with_config(&config).unwrap(), 2);
        assert!(meta_value(&config, "change_cursor_seq").unwrap() > 0);

        store.update("m0", "100@g.us", "edited once");
        store.update("m0", "100@g.us", "edited needle one");
        store.message(
            "m1",
            "100@g.us",
            "200@s.whatsapp.net",
            "insert needle two",
            "2025-01-02 03:04:07",
            0,
            Some("image"),
        );
        store.message(
            "m2",
            "100@g.us",
            "200@s.whatsapp.net",
            "valid to invalid",
            "2025-01-02 03:04:08",
            0,
            None,
        );
        store
            .connection()
            .execute(
                "UPDATE messages SET timestamp = 'not-a-date' WHERE id = 'm2' AND chat_jid = '100@g.us'",
                [],
            )
            .unwrap();
        store.delete("to-delete", "100@g.us");
        {
            let conn = store.connection();
            conn.execute(
                "INSERT INTO messages \
                 (id, chat_jid, sender, content, timestamp, is_from_me, media_type) \
                 VALUES ('m4', '100@g.us', '200@s.whatsapp.net', 'invalid to valid needle', \
                         'not-a-date', 0, NULL)",
                [],
            )
            .unwrap();
            conn.execute(
                "UPDATE messages SET timestamp = '2025-01-02 03:04:09' \
                 WHERE id = 'm4' AND chat_jid = '100@g.us'",
                [],
            )
            .unwrap();
        }

        reset_full_source_state_scans();
        assert_eq!(sync_with_config(&config).unwrap(), 3);
        assert_eq!(
            full_source_state_scans(),
            0,
            "established nonzero journal should take delta path"
        );
        assert_eq!(meta_value(&config, "document_count"), Some(3));
        assert!(meta_value(&config, "change_cursor_seq").unwrap() > 0);
        let (docs, fts, count) = index_snapshot(&config);
        assert_eq!(count, 3);
        let m1 = docs
            .iter()
            .find(|doc| doc.0 == "100@g.us\u{1f}m1")
            .expect("inserted message missing");
        assert_eq!(m1.3, "Alice");
        assert_eq!(m1.6, "image");
        assert_eq!(m1.7, "Fixture chat");
        assert!(!docs.iter().any(|doc| doc.0.contains("m2")));
        assert!(!docs.iter().any(|doc| doc.0.contains("to-delete")));
        assert!(
            default_search(&config, "needle")
                .unwrap()
                .contains("invalid to valid needle")
        );
        assert_eq!(fts.len(), 3);

        // A fresh index starts with an empty journal at seq 0, so forcing full
        // reconciliation here exercises the complete legacy/full path.
        let full_config = second_config(&store, "full-index.db");
        Connection::open(&store.db_path)
            .unwrap()
            .execute("UPDATE mcp_changes_v1 SET nonce = nonce", [])
            .unwrap();
        assert_eq!(sync_with_config(&full_config).unwrap(), 3);
        assert_eq!(index_snapshot(&full_config), index_snapshot(&config));

        let before = index_snapshot(&config);
        assert_eq!(sync_with_config(&config).unwrap(), 3);
        assert_eq!(index_snapshot(&config), before);
    }

    #[test]
    fn legacy_journalless_source_falls_back_without_cursor() {
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06");
        store.message(
            "m1",
            "100@g.us",
            "200",
            "legacy alpha",
            "2025-01-02 03:04:05",
            0,
            None,
        );
        let config = store.config();
        assert_eq!(sync_with_config(&config).unwrap(), 1);
        assert_eq!(meta_value(&config, "change_cursor_seq"), None);
        store.update("m1", "100@g.us", "legacy changed");
        assert_eq!(sync_with_config(&config).unwrap(), 1);
        assert!(
            default_search(&config, "changed")
                .unwrap()
                .contains("legacy changed")
        );
    }

    #[test]
    fn journal_global_invalidation_and_missing_trigger_fall_back_safely() {
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06");
        store.message(
            "m1",
            "100@g.us",
            "200",
            "alpha beta",
            "2025-01-02 03:04:05",
            0,
            None,
        );
        store.install_journal();
        let config = store.config();
        assert_eq!(sync_with_config(&config).unwrap(), 1);
        store.update("m1", "100@g.us", "warm alpha");
        assert_eq!(sync_with_config(&config).unwrap(), 1);
        assert!(meta_value(&config, "change_cursor_seq").unwrap() > 0);

        store
            .connection()
            .execute(
                "UPDATE chats SET name = 'Renamed chat' WHERE jid = '100@g.us'",
                [],
            )
            .unwrap();
        reset_full_source_state_scans();
        assert_eq!(sync_with_config(&config).unwrap(), 1);
        assert!(
            full_source_state_scans() > 0,
            "global invalidation must force full reconciliation"
        );
        let (docs, _, _) = index_snapshot(&config);
        assert_eq!(docs[0].7, "Renamed chat");

        store
            .connection()
            .execute("DROP TRIGGER mcp_msg_ai", [])
            .unwrap();
        store.update("m1", "100@g.us", "untracked edit");
        assert_eq!(sync_with_config(&config).unwrap(), 1);
        assert_eq!(meta_value(&config, "change_cursor_seq"), None);
        assert_eq!(meta_value(&config, "change_cursor_nonce"), None);
        assert!(
            default_search(&config, "untracked")
                .unwrap()
                .contains("untracked edit")
        );
    }

    #[test]
    fn journal_gap_and_nonce_mismatch_fall_back_to_full_reconcile() {
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:20");
        store.message(
            "m0",
            "100@g.us",
            "200",
            "base",
            "2025-01-02 03:04:05",
            0,
            None,
        );
        store.install_journal();
        let config = store.config();
        assert_eq!(sync_with_config(&config).unwrap(), 1);
        store.update("m0", "100@g.us", "warm cursor");
        assert_eq!(sync_with_config(&config).unwrap(), 1);
        assert!(meta_value(&config, "change_cursor_seq").unwrap() > 0);
        store.message(
            "m1",
            "100@g.us",
            "200",
            "one",
            "2025-01-02 03:04:06",
            0,
            None,
        );
        store.message(
            "m2",
            "100@g.us",
            "200",
            "two",
            "2025-01-02 03:04:07",
            0,
            None,
        );
        store.message(
            "m3",
            "100@g.us",
            "200",
            "three",
            "2025-01-02 03:04:08",
            0,
            None,
        );
        {
            let conn = store.connection();
            let seq_two: i64 = conn
                .query_row(
                    "SELECT seq FROM mcp_changes_v1 WHERE message_id = 'm2'",
                    [],
                    |row| row.get(0),
                )
                .unwrap();
            conn.execute("DELETE FROM mcp_changes_v1 WHERE seq = ?", params![seq_two])
                .unwrap();
        }
        reset_full_source_state_scans();
        assert_eq!(sync_with_config(&config).unwrap(), 4);
        assert!(
            full_source_state_scans() > 0,
            "journal gap must force full reconciliation"
        );
        assert_eq!(meta_value(&config, "document_count"), Some(4));
        let cursor_seq = meta_value(&config, "change_cursor_seq").unwrap();
        assert!(cursor_seq >= 3);

        store.update("m0", "100@g.us", "after nonce reset");
        {
            let conn = store.connection();
            conn.execute(
                "UPDATE mcp_changes_v1 SET nonce = nonce + 1 WHERE seq = ?",
                params![cursor_seq],
            )
            .unwrap();
        }
        assert_eq!(sync_with_config(&config).unwrap(), 4);
        assert!(
            default_search(&config, "after")
                .unwrap()
                .contains("after nonce reset")
        );
        assert!(default_search(&config, "three").unwrap().contains("three"));
    }

    #[test]
    fn journal_more_than_1024_deltas_falls_back_to_full_reconcile() {
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:00");
        store.message(
            "m0",
            "100@g.us",
            "200",
            "base",
            "2025-01-02 03:04:05",
            0,
            None,
        );
        store.install_journal();
        let config = store.config();
        assert_eq!(sync_with_config(&config).unwrap(), 1);
        store.update("m0", "100@g.us", "warm cursor");
        assert_eq!(sync_with_config(&config).unwrap(), 1);
        assert!(meta_value(&config, "change_cursor_seq").unwrap() > 0);
        {
            let conn = store.connection();
            conn.execute_batch("BEGIN").unwrap();
            for i in 0..1025 {
                conn.execute(
                    "INSERT INTO messages \
                     (id, chat_jid, sender, content, timestamp, is_from_me, media_type) \
                     VALUES (?, '100@g.us', '200', ?, '2025-01-02 03:04:06', 0, NULL)",
                    params![format!("bulk{i}"), format!("bulk content {i}")],
                )
                .unwrap();
            }
            conn.execute_batch("COMMIT").unwrap();
        }
        reset_full_source_state_scans();
        assert_eq!(sync_with_config(&config).unwrap(), 1026);
        assert!(
            full_source_state_scans() > 0,
            "more than 1024 deltas must force full reconciliation"
        );
        assert_eq!(meta_value(&config, "document_count"), Some(1026));
        assert!(meta_value(&config, "change_cursor_seq").unwrap() >= 1025);
        assert!(
            default_search(&config, "1024")
                .unwrap()
                .contains("bulk content 1024")
        );
    }

    #[test]
    fn zero_cursor_forces_full_reconcile_on_replacement_source() {
        let store_a = Store::new();
        store_a.chat("100@g.us", "A chat", "2025-01-02 03:04:06");
        store_a.message(
            "old",
            "100@g.us",
            "200",
            "old only",
            "2025-01-02 03:04:05",
            0,
            None,
        );
        store_a.install_journal();
        let config = store_a.config();
        assert_eq!(sync_with_config(&config).unwrap(), 1);
        assert_eq!(meta_value(&config, "change_cursor_seq"), Some(0));

        let store_b = Store::new();
        store_b.chat("100@g.us", "B chat", "2025-01-02 03:04:06");
        store_b.message(
            "kept",
            "100@g.us",
            "200",
            "replacement kept",
            "2025-01-02 03:04:05",
            0,
            None,
        );
        store_b.install_journal();
        store_b.message(
            "delta",
            "100@g.us",
            "200",
            "replacement delta",
            "2025-01-02 03:04:07",
            0,
            None,
        );
        fs::copy(&store_b.db_path, &store_a.db_path).unwrap();

        reset_full_source_state_scans();
        assert_eq!(sync_with_config(&config).unwrap(), 2);
        assert!(
            full_source_state_scans() > 0,
            "zero cursor replacement must force full reconciliation"
        );
        let (docs, _, count) = index_snapshot(&config);
        assert_eq!(count, 2);
        let kept = docs
            .iter()
            .find(|doc| doc.0 == "100@g.us\u{1f}kept")
            .expect("replacement baseline message missing");
        assert_eq!(kept.7, "B chat");
        assert!(docs.iter().any(|doc| doc.0 == "100@g.us\u{1f}delta"));
        assert!(!docs.iter().any(|doc| doc.0 == "100@g.us\u{1f}old"));
        assert!(meta_value(&config, "change_cursor_seq").unwrap() > 0);
    }

    #[test]
    fn canonical_trigger_validation_rejects_lookalike_trigger() {
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06");
        store.message(
            "m1",
            "100@g.us",
            "200",
            "base alpha",
            "2025-01-02 03:04:05",
            0,
            None,
        );
        store.install_journal();
        let config = store.config();
        assert_eq!(sync_with_config(&config).unwrap(), 1);
        store.update("m1", "100@g.us", "warm alpha");
        assert_eq!(sync_with_config(&config).unwrap(), 1);
        assert!(meta_value(&config, "change_cursor_seq").unwrap() > 0);

        store
            .connection()
            .execute_batch(
                "DROP TRIGGER mcp_msg_ai; \
                 CREATE TRIGGER mcp_msg_ai AFTER INSERT ON messages BEGIN \
                     INSERT INTO mcp_changes_v1(chat_jid, message_id) \
                     VALUES ('wrong', NEW.id); \
                 END;",
            )
            .unwrap();
        store.message(
            "m2",
            "100@g.us",
            "200",
            "canonical new message",
            "2025-01-02 03:04:07",
            0,
            None,
        );
        assert_eq!(sync_with_config(&config).unwrap(), 2);
        assert_eq!(meta_value(&config, "change_cursor_seq"), None);
        assert_eq!(meta_value(&config, "change_cursor_nonce"), None);
        assert!(
            default_search(&config, "canonical")
                .unwrap()
                .contains("canonical new message")
        );
    }

    #[test]
    fn legacy_search_guard_retains_row_and_max_validation() {
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06");
        store.message(
            "m1",
            "100@g.us",
            "200",
            "legacy searchable",
            "2025-01-02 03:04:05",
            0,
            None,
        );
        let config = store.config();
        assert_eq!(sync_with_config(&config).unwrap(), 1);
        {
            let derived = Connection::open(&store.fts_path).unwrap();
            derived
                .execute(
                    "UPDATE fts_meta SET value = value + 1 WHERE key = 'source_rows'",
                    [],
                )
                .unwrap();
        }
        let error =
            run_search(&config, "legacy", None, None, None, 20, 0, 12_000, false).unwrap_err();
        assert!(error.contains("stale; run sync"), "{error}");
        {
            let derived = Connection::open(&store.fts_path).unwrap();
            derived
                .execute(
                    "UPDATE fts_meta SET value = value - 1 WHERE key = 'source_rows'",
                    [],
                )
                .unwrap();
            derived
                .execute(
                    "UPDATE fts_meta SET value = value + 1 WHERE key = 'source_max_rowid'",
                    [],
                )
                .unwrap();
        }
        let error =
            run_search(&config, "legacy", None, None, None, 20, 0, 12_000, false).unwrap_err();
        assert!(error.contains("stale; run sync"), "{error}");
    }

    #[test]
    fn journal_search_detects_wal_only_changes_with_same_main_file() {
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06");
        store.message(
            "m0",
            "100@g.us",
            "200",
            "base alpha",
            "2025-01-02 03:04:05",
            0,
            None,
        );
        store.install_journal();
        let config = store.config();
        let writer = store.connection();
        let mode: String = writer
            .query_row("PRAGMA journal_mode=WAL", [], |row| row.get(0))
            .unwrap();
        assert_eq!(mode.to_ascii_lowercase(), "wal");
        assert_eq!(sync_with_config(&config).unwrap(), 1);
        assert_eq!(meta_value(&config, "change_cursor_seq"), Some(0));

        writer
            .execute(
                "UPDATE messages SET content = 'warm alpha' \
                 WHERE id = 'm0' AND chat_jid = '100@g.us'",
                [],
            )
            .unwrap();
        assert_eq!(sync_with_config(&config).unwrap(), 1);
        assert!(meta_value(&config, "change_cursor_seq").unwrap() > 0);

        let before = fs::metadata(&store.db_path).unwrap();
        let before_modified = before.modified().unwrap();
        let before_counter = read_change_counter(&store.db_path).unwrap();
        writer
            .execute(
                "UPDATE messages SET content = 'wal changed beta' \
                 WHERE id = 'm0' AND chat_jid = '100@g.us'",
                [],
            )
            .unwrap();
        let after = fs::metadata(&store.db_path).unwrap();
        assert_eq!(before.len(), after.len());
        assert_eq!(before_modified, after.modified().unwrap());
        assert_eq!(before_counter, read_change_counter(&store.db_path).unwrap());

        let error = run_search(
            &config,
            "wal changed",
            None,
            None,
            None,
            20,
            0,
            12_000,
            false,
        )
        .unwrap_err();
        assert!(error.contains("stale; run sync"), "{error}");
        assert_eq!(sync_with_config(&config).unwrap(), 1);
        assert!(
            default_search(&config, "wal changed")
                .unwrap()
                .contains("wal changed beta")
        );
        drop(writer);
    }

    #[test]
    fn synthetic_10k_benchmark_full_incremental_and_unchanged() {
        use std::time::Instant;
        const ROWS: usize = 10_000;
        let store = Store::new();
        store.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06");
        store.install_journal();
        {
            let conn = store.connection();
            conn.execute_batch("BEGIN").unwrap();
            let mut insert = conn
                .prepare(
                    "INSERT INTO messages \
                     (id, chat_jid, sender, content, timestamp, is_from_me, media_type) \
                     VALUES (?, '100@g.us', '200', ?, '2025-01-02 03:04:05', 0, NULL)",
                )
                .unwrap();
            for i in 0..ROWS {
                insert
                    .execute(params![
                        format!("message-{i}"),
                        format!("content needle {i}")
                    ])
                    .unwrap();
            }
            drop(insert);
            conn.execute_batch("COMMIT").unwrap();
        }
        let config = store.config();
        let baseline_start = Instant::now();
        assert_eq!(sync_with_config(&config).unwrap(), ROWS);
        let baseline = baseline_start.elapsed();
        let cursor_before = meta_value(&config, "change_cursor_seq").unwrap();
        assert!(cursor_before > 0);

        reset_full_source_state_scans();
        let unchanged_start = Instant::now();
        assert_eq!(sync_with_config(&config).unwrap(), ROWS);
        let unchanged = unchanged_start.elapsed();
        assert_eq!(
            full_source_state_scans(),
            0,
            "unchanged sync must use delta path"
        );

        store.update("message-0", "100@g.us", "changed needle zero");
        reset_full_source_state_scans();
        let changed_start = Instant::now();
        assert_eq!(sync_with_config(&config).unwrap(), ROWS);
        let changed = changed_start.elapsed();
        assert_eq!(
            full_source_state_scans(),
            0,
            "changed sync must use delta path"
        );
        assert_eq!(
            meta_value(&config, "change_cursor_seq").unwrap(),
            cursor_before + 2
        );
        assert!(
            default_search(&config, "changed")
                .unwrap()
                .contains("changed needle zero")
        );

        let full_config = second_config(&store, "full-bench.db");
        reset_full_source_state_scans();
        let full_start = Instant::now();
        assert_eq!(sync_with_config(&full_config).unwrap(), ROWS);
        let full = full_start.elapsed();
        assert!(
            full_source_state_scans() > 0,
            "full sync must scan source state"
        );
        println!(
            "fts benchmark rows={ROWS} baseline_full={baseline:?} full={full:?} \
             incremental_changed={changed:?} incremental_unchanged={unchanged:?}"
        );
        assert!(
            changed < full,
            "changed incremental was not faster than full"
        );
        assert!(
            unchanged < full,
            "unchanged incremental was not faster than full"
        );
    }
}
