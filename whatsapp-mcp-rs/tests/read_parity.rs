use rusqlite::Connection;
use serde_json::{Value, json};
use std::path::{Path, PathBuf};
use std::process::Command;
use tempfile::TempDir;
use whatsapp_mcp_server::reads;

const SCHEMA: &str = r#"
CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
CREATE TABLE messages (
    id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP,
    is_from_me BOOLEAN, media_type TEXT, filename TEXT, url TEXT, media_key BLOB,
    file_sha256 BLOB, file_enc_sha256 BLOB, file_length INTEGER,
    PRIMARY KEY (id, chat_jid), FOREIGN KEY (chat_jid) REFERENCES chats(jid)
);
"#;

const SYNTHETIC_DATA: &str = r#"
INSERT INTO chats (jid, name, last_message_time) VALUES
 ('111@s.whatsapp.net', 'Alice', '2024-01-01T00:00:00Z'),
 ('222@c.us', 'Bob %_\', NULL),
 ('333@lid', 'Lid Named', 'not-a-timestamp'),
 ('444@lid', 'No Messages', 'not-a-timestamp'),
 ('555@s.whatsapp.net', NULL, '2025-01-01T00:00:00Z'),
 ('999@s.whatsapp.net', NULL, NULL),
 ('group1@g.us', 'Team', NULL),
 ('group2@g.us', 'Empty Group', '2025-01-03T00:00:00.500Z');

INSERT INTO messages
 (id, chat_jid, sender, content, timestamp, is_from_me, media_type) VALUES
 ('m1', '111@s.whatsapp.net', '111', 'Hello 100%_x\path', '2025-01-02T03:04:05.123456789Z', 0, NULL),
 ('m2', '111@s.whatsapp.net', '111@s.whatsapp.net', 'photo', '2025-01-01T00:00:00Z', 1, 'image'),
 ('m3', '111@s.whatsapp.net', '111', 'text media empty', '2025-01-01T00:00:00Z', 0, ''),
 ('mnull', '111@s.whatsapp.net', '111', 'null flag', '2024-01-02', NULL, NULL),
 ('mweek', '999@s.whatsapp.net', '999@s.whatsapp.net', 'week timestamp', '2024-W01-2T12:34:56.789+0530', 0, NULL),
 ('m999', '999@s.whatsapp.net', '999', 'a\b', '2025-01-02T03:04:08Z', 0, NULL),
 ('dup', '222@c.us', '222@c.us', 'dup direct', '2025-01-02T03:04:06+00:00', 0, 'video'),
 ('dup', 'group1@g.us', '222@c.us', 'dup group', '2025-01-02T03:04:06Z', 0, 'audio'),
 ('g1', 'group1@g.us', '111', 'bare ambiguous group', '2025-01-02T03:04:07Z', 0, 'document'),
 ('g2', 'group1@g.us', '222@s.whatsapp.net', 'older group sticker', '2024-12-30T12:00:00Z', 0, 'sticker'),
 ('l1', '333@lid', '111', 'bare in lid', '2025-01-01T12:00:00Z', 0, NULL),
 ('l2', '333@lid', '333@lid', 'lid exact', '2025-01-01T11:00:00Z', 0, NULL),
 ('l3', '333@lid', '333@lid', 'comma fraction', '2025-01-02T03:04:09,123Z', 0, NULL),
 ('b1', '222@c.us', '222', 'bare c.us incoming', '2025-01-01T10:00:00Z', 0, NULL);
"#;

const EXPECTED_FIXTURE: &str = include_str!("fixtures/read_parity.json");

fn create_fixture(dir: &Path) -> PathBuf {
    let path = dir.join("messages.db");
    let conn = Connection::open(&path).expect("create synthetic store");
    conn.execute_batch(SCHEMA).expect("schema");
    conn.execute_batch(SYNTHETIC_DATA).expect("synthetic data");
    path
}

fn expected_fixture() -> Value {
    serde_json::from_str(EXPECTED_FIXTURE).expect("parse frozen parity fixture")
}

fn calls() -> Vec<Value> {
    let mut calls = Vec::new();
    let mut add = |name: &str, args: Value| {
        calls.push(json!({"name": name, "args": args}));
    };

    add("search_contacts", json!({"query": "Alice"}));
    add("search_contacts", json!({"query": "123"}));
    add("search_contacts", json!({"query": "%_\\"}));
    add("search_contacts", json!({"query": ""}));

    add("list_messages", json!({}));
    add("list_messages", json!({"include_context": false}));
    add(
        "list_messages",
        json!({"limit": 3, "page": 1, "include_context": false}),
    );
    add(
        "list_messages",
        json!({"chat_jid": "111@s.whatsapp.net", "include_context": false}),
    );
    add(
        "list_messages",
        json!({"chat_jid": "group1@g.us", "include_context": true, "context_before": 2, "context_after": 2}),
    );
    add(
        "list_messages",
        json!({"sender_phone_number": "111", "include_context": false}),
    );
    add(
        "list_messages",
        json!({"sender_phone_number": "111@s.whatsapp.net", "include_context": false}),
    );
    add(
        "list_messages",
        json!({"sender_phone_number": "222", "include_context": false}),
    );
    add(
        "list_messages",
        json!({"sender_phone_number": "222@c.us", "include_context": false}),
    );
    add(
        "list_messages",
        json!({"sender_phone_number": "333@lid", "include_context": false}),
    );
    add(
        "list_messages",
        json!({"query": "100%_", "include_context": false}),
    );
    add(
        "list_messages",
        json!({"query": "a\\b", "include_context": false}),
    );
    add(
        "list_messages",
        json!({"query": "nomatch", "include_context": false}),
    );
    add(
        "list_messages",
        json!({"query": "", "include_context": false}),
    );
    add(
        "list_messages",
        json!({"message_type": "text", "include_context": false}),
    );
    add(
        "list_messages",
        json!({"message_type": "image", "include_context": false}),
    );
    add(
        "list_messages",
        json!({"message_type": "video", "include_context": false}),
    );
    add(
        "list_messages",
        json!({"message_type": "audio", "include_context": false}),
    );
    add(
        "list_messages",
        json!({"message_type": "document", "include_context": false}),
    );
    add(
        "list_messages",
        json!({"message_type": "sticker", "include_context": false}),
    );
    add(
        "list_messages",
        json!({"after": "2025-01-01T00:00:00Z", "include_context": false}),
    );
    add(
        "list_messages",
        json!({"after": "2025-01-01T00:00:00Z", "before": "2025-01-02T03:04:07Z", "include_context": false}),
    );
    add(
        "list_messages",
        json!({"after": "2025-01-01T00:00:00", "include_context": false}),
    );
    add(
        "list_messages",
        json!({"before": "2025-01-02", "include_context": false}),
    );
    add(
        "list_messages",
        json!({"after": "2025-01-02T05:00:00+02:00", "include_context": false}),
    );
    add(
        "list_messages",
        json!({"after": "2025-W01-2T00:00:00Z", "before": "2025-01-03T00:00:00Z", "include_context": false}),
    );
    add(
        "list_messages",
        json!({"chat_jid": "group1@g.us", "include_context": true, "context_before": 1, "context_after": 1, "limit": 3}),
    );
    add(
        "list_messages",
        json!({"chat_jid": "111@s.whatsapp.net", "include_context": true, "context_before": 5, "context_after": 5}),
    );
    add(
        "list_messages",
        json!({"chat_jid": "111@s.whatsapp.net", "include_context": true, "context_before": 0, "context_after": 0}),
    );
    add(
        "list_messages",
        json!({"chat_jid": "111@s.whatsapp.net", "include_context": true, "context_before": 2, "context_after": 0}),
    );
    add(
        "list_messages",
        json!({"after": null, "before": null, "sender_phone_number": null, "chat_jid": null, "query": null, "message_type": null, "include_context": false}),
    );
    add("list_messages", json!({"after": "not-a-date"}));
    add(
        "list_messages",
        json!({"after": "2025-01-01T00:00:00.1234567891Z"}),
    );
    add("list_messages", json!({"message_type": "bogus"}));
    add("list_messages", json!({"limit": 0}));
    add("list_messages", json!({"limit": 51}));
    add("list_messages", json!({"page": 1001}));
    add("list_messages", json!({"context_before": 6}));
    add("list_messages", json!({"query": "x".repeat(513)}));

    add("list_chats", json!({}));
    add("list_chats", json!({"include_last_message": false}));
    add("list_chats", json!({"query": "%_\\"}));
    add("list_chats", json!({"query": "group"}));
    add("list_chats", json!({"query": "nomatch"}));
    add("list_chats", json!({"limit": 2, "page": 1}));
    add("list_chats", json!({"sort_by": "name"}));
    add(
        "list_chats",
        json!({"sort_by": "last_active", "include_last_message": false}),
    );
    add(
        "list_chats",
        json!({"query": null, "include_last_message": false}),
    );
    add("list_chats", json!({"query": ""}));
    add("list_chats", json!({"limit": 0}));
    add("list_chats", json!({"page": 1001}));

    add("get_chat", json!({"chat_jid": "111@s.whatsapp.net"}));
    add(
        "get_chat",
        json!({"chat_jid": "111@s.whatsapp.net", "include_last_message": false}),
    );
    add("get_chat", json!({"chat_jid": "444@lid"}));
    add("get_chat", json!({"chat_jid": "group2@g.us"}));
    add("get_chat", json!({"chat_jid": "555@s.whatsapp.net"}));
    add("get_chat", json!({"chat_jid": "999@s.whatsapp.net"}));
    add("get_chat", json!({"chat_jid": "missing@x"}));

    add(
        "get_direct_chat_by_contact",
        json!({"sender_phone_number": "111"}),
    );
    add(
        "get_direct_chat_by_contact",
        json!({"sender_phone_number": " 111 "}),
    );
    add(
        "get_direct_chat_by_contact",
        json!({"sender_phone_number": "222"}),
    );
    add(
        "get_direct_chat_by_contact",
        json!({"sender_phone_number": "222@c.us"}),
    );
    add(
        "get_direct_chat_by_contact",
        json!({"sender_phone_number": "333@lid"}),
    );
    add(
        "get_direct_chat_by_contact",
        json!({"sender_phone_number": "444@lid"}),
    );
    add(
        "get_direct_chat_by_contact",
        json!({"sender_phone_number": "bad"}),
    );

    add("get_contact_chats", json!({"jid": "111"}));
    add("get_contact_chats", json!({"jid": "111@s.whatsapp.net"}));
    add("get_contact_chats", json!({"jid": "222@c.us"}));
    add("get_contact_chats", json!({"jid": "333@lid"}));
    add("get_contact_chats", json!({"jid": "999"}));
    add("get_contact_chats", json!({"jid": "bad"}));
    add(
        "get_contact_chats",
        json!({"jid": "111", "limit": 1, "page": 0}),
    );
    add(
        "get_contact_chats",
        json!({"jid": "111", "limit": 1, "page": 1}),
    );
    add("get_contact_chats", json!({"jid": "111", "limit": 51}));

    add("get_last_interaction", json!({"jid": "111"}));
    add("get_last_interaction", json!({"jid": "111@s.whatsapp.net"}));
    add("get_last_interaction", json!({"jid": "222@c.us"}));
    add("get_last_interaction", json!({"jid": "333@lid"}));
    add("get_last_interaction", json!({"jid": "999"}));
    add("get_last_interaction", json!({"jid": "bad"}));
    add("get_last_interaction", json!({"jid": "555"}));

    add("get_message_context", json!({"message_id": "m1"}));
    add(
        "get_message_context",
        json!({"message_id": "m1", "before": 0, "after": 0}),
    );
    add(
        "get_message_context",
        json!({"message_id": "m1", "before": 1, "after": 1}),
    );
    add(
        "get_message_context",
        json!({"message_id": "m2", "chat_jid": "111@s.whatsapp.net"}),
    );
    add("get_message_context", json!({"message_id": "dup"}));
    add(
        "get_message_context",
        json!({"message_id": "dup", "chat_jid": "222@c.us"}),
    );
    add(
        "get_message_context",
        json!({"message_id": "dup", "chat_jid": "group1@g.us"}),
    );
    add("get_message_context", json!({"message_id": "missing"}));
    add(
        "get_message_context",
        json!({"message_id": "missing", "chat_jid": "222@c.us"}),
    );
    add(
        "get_message_context",
        json!({"message_id": "m1", "chat_jid": "222@c.us"}),
    );
    add(
        "get_message_context",
        json!({"message_id": "m1", "chat_jid": null}),
    );
    add(
        "get_message_context",
        json!({"message_id": "m1", "before": 6}),
    );
    add(
        "get_message_context",
        json!({"message_id": "m1", "after": -1}),
    );

    calls
}

fn invalid_calls() -> Vec<Value> {
    vec![
        json!({"name": "list_messages", "args": {"include_context": false}}),
        json!({"name": "list_messages", "args": {"chat_jid": "bad@s.whatsapp.net", "include_context": false}}),
        json!({"name": "get_chat", "args": {"chat_jid": "bad@s.whatsapp.net"}}),
        json!({"name": "list_chats", "args": {}}),
        json!({"name": "get_message_context", "args": {"message_id": "broken"}}),
        json!({"name": "get_message_context", "args": {"message_id": "ok"}}),
        json!({"name": "get_last_interaction", "args": {"jid": "bad"}}),
    ]
}

fn create_invalid_fixture(dir: &Path) -> PathBuf {
    let db_path = dir.join("messages.db");
    let conn = Connection::open(&db_path).expect("create store");
    conn.execute_batch(SCHEMA).expect("schema");
    conn.execute_batch(
        r#"
        INSERT INTO chats VALUES ('bad@s.whatsapp.net', 'Bad Time', 'not-a-timestamp');
        INSERT INTO chats VALUES ('empty@s.whatsapp.net', NULL, NULL);
        INSERT INTO chats VALUES ('badgroup@g.us', 'Bad Group', NULL);
        INSERT INTO messages
          (id, chat_jid, sender, content, timestamp, is_from_me, media_type)
        VALUES
          ('ok', 'bad@s.whatsapp.net', 'bad', 'valid row', '2025-01-01T00:00:00Z', 0, NULL),
          ('broken', 'badgroup@g.us', 'bad', 'broken row', 'not-a-timestamp', 0, NULL);
        "#,
    )
    .expect("data");
    db_path
}

#[test]
fn read_parity_matches_frozen_reference_for_all_eight_reads() {
    let dir = TempDir::new().expect("tempdir");
    let db_path = create_fixture(dir.path());
    assert!(db_path.exists());
    let calls = calls();
    let expected = expected_fixture();
    let references = expected["main"]
        .as_array()
        .expect("frozen main expectations");
    assert_eq!(calls.len(), 98);
    assert_eq!(references.len(), calls.len());

    let conn = Connection::open(dir.path().join("messages.db")).expect("open fixture");
    let mut mismatches = Vec::new();
    for (index, (call, reference)) in calls.iter().zip(references.iter()).enumerate() {
        let name = call["name"].as_str().unwrap_or_default();
        let args = &call["args"];
        let actual = reads::call_with_db(&conn, name, args);
        match (actual, reference.get("ok"), reference.get("err")) {
            (Ok(value), Some(expected), None) => {
                if &value != expected {
                    mismatches.push(format!(
                        "[{index}] {name} {args}\n  rust: {value}\n  expected: {expected}"
                    ));
                }
            }
            (Err(error), None, Some(expected)) => {
                if &Value::String(error.clone()) != expected {
                    mismatches.push(format!(
                        "[{index}] {name} {args}\n  rust error: {error}\n  expected error: {expected}"
                    ));
                }
            }
            (other, _, _) => mismatches.push(format!(
                "[{index}] {name} {args}\n  rust: {other:?}\n  expected: {reference}"
            )),
        }
    }
    assert!(
        mismatches.is_empty(),
        "{} parity mismatches:\n{}",
        mismatches.len(),
        mismatches.join("\n\n")
    );
}

#[test]
fn read_parity_invalid_stored_timestamp_and_null_rows_match_reference() {
    let dir = TempDir::new().expect("tempdir");
    let db_path = create_invalid_fixture(dir.path());
    let calls = invalid_calls();
    let expected = expected_fixture();
    let references = expected["invalid_timestamp"]
        .as_array()
        .expect("frozen invalid-timestamp expectations");
    assert_eq!(calls.len(), 7);
    assert_eq!(references.len(), calls.len());
    let conn = Connection::open(&db_path).expect("open fixture");
    for (call, reference) in calls.iter().zip(references.iter()) {
        let name = call["name"].as_str().unwrap();
        let actual = reads::call_with_db(&conn, name, &call["args"]);
        match (actual, reference.get("ok"), reference.get("err")) {
            (Ok(value), Some(expected), None) => assert_eq!(&value, expected, "{call}"),
            (Err(error), None, Some(expected)) => {
                assert_eq!(&Value::String(error), expected, "{call}")
            }
            (other, _, _) => panic!("{call}: rust={other:?} expected={reference}"),
        }
    }
}

const CHILD_ENV: &str = "READ_PARITY_OPEN_DB_CHILD";
const CHILD_MODE: &str = "READ_PARITY_OPEN_DB_MODE";

#[test]
#[ignore]
fn open_db_child_probe() {
    if std::env::var(CHILD_ENV).as_deref() != Ok("1") {
        return;
    }
    match std::env::var(CHILD_MODE).as_deref() {
        Ok("ok") => {
            let conn = reads::open_db().expect("open_db succeeds in isolated process");
            let value = conn
                .query_row("PRAGMA query_only", [], |row| row.get::<_, i64>(0))
                .expect("query_only pragma");
            assert_eq!(value, 1);
            assert!(
                conn.execute_batch("CREATE TABLE should_fail (id INTEGER)")
                    .is_err(),
                "read-only connection unexpectedly wrote"
            );
            let result =
                reads::call_with_db(&conn, "list_messages", &json!({"include_context": false}))
                    .expect("list_messages through open_db connection");
            let text = result.as_str().expect("formatted message text");
            assert!(
                text.contains("Hello 100%_x\\path"),
                "unexpected output: {text}"
            );
            println!("OPEN_DB_CHILD_OK {}", text.len());
        }
        Ok("missing") => {
            let err = reads::open_db().err().expect("missing env must fail");
            assert!(
                err.contains("WHATSAPP_MCP_DATA_DIR must be absolute"),
                "{err}"
            );
            println!("OPEN_DB_CHILD_MISSING_OK");
        }
        Ok("relative") => {
            let err = reads::open_db().err().expect("relative env must fail");
            assert!(
                err.contains("WHATSAPP_MCP_DATA_DIR must be absolute"),
                "{err}"
            );
            assert!(!Path::new("relative-synthetic-store").exists());
            println!("OPEN_DB_CHILD_RELATIVE_OK");
        }
        Ok("absent") => {
            let err = reads::open_db().err().expect("absent store must fail");
            assert_eq!(err, "Message database read failed");
            let path = std::env::var("WHATSAPP_MCP_DATA_DIR").unwrap();
            assert!(!Path::new(&path).join("messages.db").exists());
            println!("OPEN_DB_CHILD_ABSENT_OK");
        }
        other => panic!("unexpected child mode: {other:?}"),
    }
}

fn run_child(env_dir: Option<&Path>, mode: &str) -> std::process::Output {
    let exe = std::env::current_exe().expect("current test executable");
    let mut command = Command::new(exe);
    command
        .args(["open_db_child_probe", "--exact", "--ignored", "--nocapture"])
        .env(CHILD_ENV, "1")
        .env(CHILD_MODE, mode);
    match env_dir {
        Some(dir) => {
            command.env("WHATSAPP_MCP_DATA_DIR", dir);
        }
        None => {
            command.env_remove("WHATSAPP_MCP_DATA_DIR");
        }
    }
    let output = command.output().expect("spawn isolated child");
    assert!(
        output.status.success(),
        "child mode {mode} failed:\nstdout: {}\nstderr: {}",
        String::from_utf8_lossy(&output.stdout),
        String::from_utf8_lossy(&output.stderr)
    );
    output
}

#[test]
fn open_db_is_tested_through_process_environment_isolation() {
    let dir = TempDir::new().expect("tempdir");
    create_fixture(dir.path());

    let ok = run_child(Some(dir.path()), "ok");
    assert!(String::from_utf8_lossy(&ok.stdout).contains("OPEN_DB_CHILD_OK"));
    let missing = run_child(None, "missing");
    assert!(String::from_utf8_lossy(&missing.stdout).contains("OPEN_DB_CHILD_MISSING_OK"));
    let relative = run_child(Some(Path::new("relative-synthetic-store")), "relative");
    assert!(String::from_utf8_lossy(&relative.stdout).contains("OPEN_DB_CHILD_RELATIVE_OK"));
    let absent_dir = dir.path().join("absent-store");
    let absent = run_child(Some(&absent_dir), "absent");
    assert!(String::from_utf8_lossy(&absent.stdout).contains("OPEN_DB_CHILD_ABSENT_OK"));
    assert!(!absent_dir.exists());
}
