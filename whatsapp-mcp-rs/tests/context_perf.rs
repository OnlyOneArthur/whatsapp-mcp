use rusqlite::Connection;
use serde_json::json;
use std::path::Path;
use std::time::{Duration, Instant};
use tempfile::TempDir;
use whatsapp_mcp_server::reads;

const SCHEMA: &str = r#"
CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
CREATE TABLE messages (
    id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP,
    is_from_me BOOLEAN, media_type TEXT, filename TEXT, url TEXT, media_key BLOB,
    file_sha256 BLOB, file_enc_sha256 BLOB, file_length INTEGER, direct_path TEXT,
    PRIMARY KEY (id, chat_jid), FOREIGN KEY (chat_jid) REFERENCES chats(jid)
);
"#;

fn open_db(dir: &Path) -> Connection {
    let path = dir.join("messages.db");
    let conn = Connection::open(path).expect("create synthetic store");
    conn.execute_batch(SCHEMA).expect("schema");
    conn
}

fn create_context_edge_fixture(dir: &Path) -> Connection {
    let conn = open_db(dir);
    conn.execute_batch(
        r#"
        INSERT INTO chats (jid, name, last_message_time) VALUES
          ('chat-a', 'Alpha', '2025-01-01T00:00:02Z'),
          ('chat-b', 'Beta', '2025-01-01T00:00:01Z'),
          ('chat-c', 'Gamma', '2025-01-01T00:00:04Z'),
          ('chat-d', 'Delta', '2025-01-01T00:00:06Z');

        INSERT INTO messages
          (id, chat_jid, sender, content, timestamp, is_from_me, media_type) VALUES
          ('a-old', 'chat-a', 'sa', '<neighbor-a-old>', '2024-12-31T23:59:59Z', 0, NULL),
          (NULL, 'chat-a', 'sa', '<neighbor-a-null-older>', '2024-12-31T23:58:00Z', 0, NULL),
          ('a-01', 'chat-a', 'sa', '<neighbor-a-01>', '2025-01-01T00:00:00Z', 0, NULL),
          ('a-02', 'chat-a', 'sa', '<neighbor-a-02>', '2025-01-01T00:00:00Z', 0, NULL),
          ('dup', 'chat-a', 'sa', '<target-dup-a>', '2025-01-01T00:00:00Z', 0, NULL),
          ('e-99', 'chat-a', 'sa', '<neighbor-a-99>', '2025-01-01T00:00:00Z', 0, NULL),
          (NULL, 'chat-a', 'sa', '<neighbor-a-null-same-key>', '2025-01-01T00:00:00Z', 0, NULL),
          ('a-invalid', 'chat-a', 'sa', '<neighbor-a-invalid>', 'not-a-date', 0, NULL),
          ('a-null-ts', 'chat-a', 'sa', '<neighbor-a-null-ts>', NULL, 0, NULL),
          ('a-new', 'chat-a', 'sa', '<neighbor-a-new>', '2025-01-01T00:00:01Z', 0, NULL),
          ('a-z', 'chat-a', 'sa', '<neighbor-a-z>', '2025-01-01T00:00:01Z', 0, NULL),
          ('a-later', 'chat-a', 'sa', '<neighbor-a-later>', '2025-01-01T00:00:02Z', 0, NULL),
          ('b-old', 'chat-b', 'sb', '<neighbor-b-old>', '2024-12-31T23:59:00Z', 0, NULL),
          ('dup', 'chat-b', 'sb', '<target-dup-b>', '2025-01-01T00:00:00Z', 0, NULL),
          ('b-invalid', 'chat-b', 'sb', '<neighbor-b-invalid>', 'bad', 0, NULL),
          ('b-new', 'chat-b', 'sb', '<neighbor-b-new>', '2025-01-01T00:00:01Z', 0, NULL),
          ('ov0', 'chat-c', 'sc', '<neighbor-ov0>', '2025-01-01T00:00:00Z', 0, NULL),
          ('ov1', 'chat-c', 'sc', '<target-overlap-1>', '2025-01-01T00:00:01Z', 0, NULL),
          ('ov2', 'chat-c', 'sc', '<neighbor-ov2>', '2025-01-01T00:00:02Z', 0, NULL),
          ('ov3', 'chat-c', 'sc', '<target-overlap-3>', '2025-01-01T00:00:03Z', 0, NULL),
          ('ov4', 'chat-c', 'sc', '<neighbor-ov4>', '2025-01-01T00:00:04Z', 0, NULL),
          ('d-before', 'chat-d', 'sd', '<neighbor-d-before>', '2025-01-01T00:00:04Z', 0, NULL),
          (NULL, 'chat-d', 'sd', '<target-empty>', '2025-01-01T00:00:05Z', 0, NULL),
          ('d-after', 'chat-d', 'sd', '<neighbor-d-after>', '2025-01-01T00:00:06Z', 0, NULL);
        "#,
    )
    .expect("context edge fixture data");
    conn
}

const EDGE_CONTENTS: &[&str] = &[
    "<neighbor-a-old>",
    "<neighbor-a-null-older>",
    "<neighbor-a-01>",
    "<neighbor-a-02>",
    "<target-dup-a>",
    "<neighbor-a-99>",
    "<neighbor-a-null-same-key>",
    "<neighbor-a-invalid>",
    "<neighbor-a-null-ts>",
    "<neighbor-a-new>",
    "<neighbor-a-z>",
    "<neighbor-a-later>",
    "<neighbor-b-old>",
    "<target-dup-b>",
    "<neighbor-b-invalid>",
    "<neighbor-b-new>",
    "<neighbor-ov0>",
    "<target-overlap-1>",
    "<neighbor-ov2>",
    "<target-overlap-3>",
    "<neighbor-ov4>",
    "<neighbor-d-before>",
    "<target-empty>",
    "<neighbor-d-after>",
];

fn parsed_contents<'a>(text: &str, all: &[&'a str]) -> Vec<&'a str> {
    text.lines()
        .map(|line| {
            let matches: Vec<&str> = all
                .iter()
                .copied()
                .filter(|token| line.contains(token))
                .collect();
            assert_eq!(matches.len(), 1, "line {line:?} matched {matches:?}");
            matches[0]
        })
        .collect()
}

fn list_messages_with_query(
    conn: &Connection,
    query: &str,
    before: i64,
    after: i64,
) -> Result<String, String> {
    reads::call_with_db(
        conn,
        "list_messages",
        &json!({
            "query": query,
            "limit": 20,
            "include_context": true,
            "context_before": before,
            "context_after": after
        }),
    )
    .map(|value| value.as_str().expect("formatted message list").to_string())
}

#[test]
fn list_messages_context_completes_under_deadline_for_batched_context() {
    let dir = TempDir::new().expect("tempdir");
    let mut conn = open_db(dir.path());
    conn.execute_batch(
        r#"
        BEGIN;
        WITH RECURSIVE seq(n) AS (SELECT 0 UNION ALL SELECT n + 1 FROM seq WHERE n < 999)
        INSERT INTO chats (jid, name, last_message_time)
        SELECT
          printf('%d@s.whatsapp.net', n + 1),
          printf('Synthetic Chat %d', n + 1),
          strftime('%Y-%m-%dT%H:%M:%fZ', '2025-01-01T00:00:00Z', '+' || (99900 + n) || ' seconds')
        FROM seq;
        WITH RECURSIVE seq(n) AS (SELECT 0 UNION ALL SELECT n + 1 FROM seq WHERE n < 149999)
        INSERT INTO messages
          (id, chat_jid, sender, content, timestamp, is_from_me, media_type)
        SELECT
          printf('synthetic-%09d', n),
          printf('%d@s.whatsapp.net', (n % 1000) + 1),
          printf('sender-%d', (n % 5000) + 1),
          printf('Synthetic message %09d payload for read benchmark', n),
          strftime('%Y-%m-%dT%H:%M:%fZ', '2025-01-01T00:00:00Z', '+' || n || ' seconds'),
          n % 2,
          CASE WHEN n % 100 = 0 THEN 'image' ELSE NULL END
        FROM seq;
        COMMIT;
        "#,
    )
    .expect("150k synthetic fixture");

    let started = Instant::now();
    let _ = conn.progress_handler(
        1000,
        Some(move || started.elapsed() >= Duration::from_secs(3)),
    );
    let result = reads::call_with_db(
        &conn,
        "list_messages",
        &json!({
            "limit": 50,
            "include_context": true,
            "context_before": 5,
            "context_after": 5
        }),
    );
    assert!(
        result.is_ok(),
        "list_messages include_context did not complete within the 3s deadline: {result:?}"
    );
    let text = result
        .expect("list_messages succeeds")
        .as_str()
        .expect("formatted message list")
        .to_string();
    assert!(text.contains("Synthetic message 000149999 payload for read benchmark"));
    assert!(text.contains("Synthetic message 000148999 payload for read benchmark"));
    assert_eq!(text.lines().count(), 300);
}

#[test]
fn list_messages_context_preserves_duplicate_ids_ties_invalid_rows_and_zero_context() {
    let dir = TempDir::new().expect("tempdir");
    let conn = create_context_edge_fixture(dir.path());

    let text = list_messages_with_query(&conn, "<target-dup", 4, 3)
        .expect("batched contexts for duplicate IDs across chats");
    assert_eq!(
        parsed_contents(&text, EDGE_CONTENTS),
        vec![
            "<neighbor-b-old>",
            "<target-dup-b>",
            "<neighbor-b-new>",
            "<neighbor-a-02>",
            "<neighbor-a-01>",
            "<neighbor-a-old>",
            "<neighbor-a-null-older>",
            "<target-dup-a>",
            "<neighbor-a-99>",
            "<neighbor-a-new>",
            "<neighbor-a-z>",
        ]
    );

    let bare_text = list_messages_with_query(&conn, "<target-dup", 0, 0)
        .expect("targets without neighborhoods still validate");
    assert_eq!(
        parsed_contents(&bare_text, EDGE_CONTENTS),
        vec!["<target-dup-b>", "<target-dup-a>"]
    );
}

#[test]
fn list_messages_context_preserves_overlaps_in_selected_order() {
    let dir = TempDir::new().expect("tempdir");
    let conn = create_context_edge_fixture(dir.path());

    let text = list_messages_with_query(&conn, "<target-overlap", 1, 1)
        .expect("overlapping neighborhoods");
    assert_eq!(
        parsed_contents(&text, EDGE_CONTENTS),
        vec![
            "<neighbor-ov2>",
            "<target-overlap-3>",
            "<neighbor-ov4>",
            "<neighbor-ov0>",
            "<target-overlap-1>",
            "<neighbor-ov2>",
        ]
    );
}

#[test]
fn list_messages_context_preserves_empty_id_and_target_lookup_error() {
    let dir = TempDir::new().expect("tempdir");
    let conn = create_context_edge_fixture(dir.path());

    let empty_text = list_messages_with_query(&conn, "<target-empty", 1, 1)
        .expect("empty id target bypasses neighborhood lookup");
    assert_eq!(
        parsed_contents(&empty_text, EDGE_CONTENTS),
        vec!["<target-empty>"]
    );

    let duplicate_conn = Connection::open(dir.path().join("duplicate.db")).expect("dup db");
    duplicate_conn
        .execute_batch(
            r#"
            CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
            CREATE TABLE messages (
                id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP,
                is_from_me BOOLEAN, media_type TEXT
            );
            INSERT INTO chats VALUES ('dup@s', 'Duplicate', '2025-01-01T00:00:00Z');
            INSERT INTO messages VALUES
              ('twice', 'dup@s', 's', '<target-error>', '2025-01-01T00:00:00Z', 0, NULL),
              ('twice', 'dup@s', 's', '<target-error>', '2025-01-01T00:00:00Z', 0, NULL);
            "#,
        )
        .expect("duplicate fixture");
    let error = list_messages_with_query(&duplicate_conn, "<target-error", 1, 1)
        .expect_err("duplicate rows in one chat must error");
    assert_eq!(
        error,
        "Message ID twice exists in multiple chats; provide chat_jid"
    );
}
