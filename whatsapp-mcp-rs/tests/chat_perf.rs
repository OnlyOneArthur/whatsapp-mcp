use rusqlite::Connection;
use serde_json::{Value, json};
use std::collections::BTreeMap;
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

fn create_edge_fixture(dir: &Path) -> Connection {
    let conn = open_db(dir);
    conn.execute_batch(
        r#"
        INSERT INTO chats (jid, name, last_message_time) VALUES
          ('a@s', 'Alpha', '2020-01-01T00:00:00Z'),
          ('b@s', 'Beta', '2021-01-01T00:00:00Z'),
          ('c@s', 'Gamma', '2022-01-01T00:00:00Z'),
          ('d@s', 'Delta', '2023-01-01T00:00:00Z'),
          ('e@s', 'Epsilon', '2024-06-01T00:00:00Z'),
          ('f@s', 'Zeta', NULL),
          ('g@s', 'Eta', '2025-01-01T00:00:00.123456Z'),
          ('h@s', 'Theta', '2025-01-04T00:00:00Z'),
          ('i@s', 'Iota', NULL),
          ('l@s', NULL, '2025-01-07T00:00:00Z'),
          ('m@s', 'Mu', '2025-01-08T00:00:00Z');

        INSERT INTO messages
          (id, chat_jid, sender, content, timestamp, is_from_me, media_type) VALUES
          ('m1', 'a@s', 's1', 'a1', '2025-01-01T00:00:00Z', 0, NULL),
          ('m2', 'a@s', 's2', 'a2', '2025-01-01T00:00:00Z', 1, 'image'),
          ('m9', 'a@s', 's9', 'bad-newer-id', 'not-a-date', 0, NULL),
          ('b1', 'b@s', 'sb1', 'bad1', 'not-a-date', 0, NULL),
          ('b2', 'b@s', 'sb2', 'bad2', 'also-bad', 1, NULL),
          ('c1', 'c@s', 'sc1', 'c1', '2025-01-02T00:00:00+00:00', 0, NULL),
          ('c2', 'c@s', 'sc2', 'c2', '2025-01-02T00:00:00Z', 1, NULL),
          (NULL, 'd@s', 'sd0', 'null-id-valid', '2025-01-03T00:00:00Z', 1, NULL),
          ('d1', 'd@s', 'sd1', 'older', '2024-01-01T00:00:00Z', 0, NULL),
          ('zz', 'd@s', 'sdzz', 'invalid-high-id', 'bad', 0, NULL),
          (NULL, 'e@s', 'se1', 'null-id-bad1', 'not-a-date', 0, NULL),
          (NULL, 'e@s', 'se2', 'null-id-bad2', 'also-bad', 1, NULL),
          ('g1', 'g@s', 'sg1', 'g1', '2025-01-01T00:00:00Z', 0, NULL),
          ('g2', 'g@s', 'sg2', 'g2', '2024-12-31T23:00:00-01:00', 1, NULL),
          ('h1', 'h@s', 'sh1', 'year-invalid-offset', '0001-01-01T00:00:00+01:00', 0, NULL),
          ('z', 'i@s', 'sz', 'invalid-high-id', 'not-a-date', 0, NULL),
          ('i1', 'i@s', 'si', 'year-1-valid', '0001-01-01T00:00:00Z', 1, NULL),
          ('m-null-ts', 'm@s', 'sm', 'null-ts', NULL, 0, NULL);
        "#,
    )
    .expect("edge fixture data");
    conn
}

fn chat(
    jid: &str,
    name: Option<&str>,
    last_message_time: Option<&str>,
    last_message: Option<&str>,
    last_sender: Option<&str>,
    last_is_from_me: Option<i64>,
) -> Value {
    json!({
        "jid": jid,
        "name": name,
        "last_message_time": last_message_time,
        "last_message": last_message,
        "last_sender": last_sender,
        "last_is_from_me": last_is_from_me,
    })
}

fn by_jid(value: &Value) -> BTreeMap<String, Value> {
    value
        .as_array()
        .expect("list_chats array")
        .iter()
        .map(|row| (row["jid"].as_str().expect("jid").to_string(), row.clone()))
        .collect()
}

fn jids(value: &Value) -> Vec<String> {
    value
        .as_array()
        .expect("list_chats array")
        .iter()
        .map(|row| row["jid"].as_str().expect("jid").to_string())
        .collect()
}

#[test]
fn list_chats_last_completes_under_deadline_without_per_chat_rescan() {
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
        WITH RECURSIVE seq(n) AS (SELECT 0 UNION ALL SELECT n + 1 FROM seq WHERE n < 99999)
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
    .expect("100k synthetic fixture");

    let started = Instant::now();
    let _ = conn.progress_handler(
        1000,
        Some(move || started.elapsed() >= Duration::from_secs(3)),
    );
    let result = reads::call_with_db(
        &conn,
        "list_chats",
        &json!({"limit": 20, "include_last_message": true}),
    );
    assert!(
        result.is_ok(),
        "list_chats include_last_message did not complete within the 3s deadline: {result:?}"
    );
    let chats = result.expect("list_chats succeeds");
    let rows = chats.as_array().expect("array");
    assert_eq!(rows.len(), 20);
    assert_eq!(rows[0]["jid"], "1000@s.whatsapp.net");
    assert_eq!(
        rows[0]["last_message"],
        "Synthetic message 000099999 payload for read benchmark"
    );
    assert_eq!(rows[0]["last_sender"], "sender-5000");
    assert_eq!(rows[0]["last_is_from_me"], 1);
    assert_eq!(rows[19]["jid"], "981@s.whatsapp.net");
    assert_eq!(
        rows[19]["last_message"],
        "Synthetic message 000099980 payload for read benchmark"
    );
}

#[test]
fn list_chats_last_preserves_edge_ties_nulls_filters_and_pagination() {
    let dir = TempDir::new().expect("tempdir");
    let conn = create_edge_fixture(dir.path());

    let all = reads::call_with_db(
        &conn,
        "list_chats",
        &json!({"limit": 20, "include_last_message": true}),
    )
    .expect("unfiltered list_chats");
    assert_eq!(
        jids(&all),
        vec![
            "m@s", "l@s", "c@s", "a@s", "g@s", "e@s", "d@s", "i@s", "b@s", "f@s", "h@s"
        ]
    );
    let map = by_jid(&all);
    assert_eq!(
        map["a@s"],
        chat(
            "a@s",
            Some("Alpha"),
            Some("2025-01-01T00:00:00Z"),
            Some("a2"),
            Some("s2"),
            Some(1)
        )
    );
    assert_eq!(
        map["b@s"],
        chat(
            "b@s",
            Some("Beta"),
            None,
            Some("bad2"),
            Some("sb2"),
            Some(1)
        )
    );
    assert_eq!(
        map["c@s"],
        chat(
            "c@s",
            Some("Gamma"),
            Some("2025-01-02T00:00:00Z"),
            Some("c2"),
            Some("sc2"),
            Some(1)
        )
    );
    assert_eq!(
        map["d@s"],
        chat(
            "d@s",
            Some("Delta"),
            Some("2023-01-01T00:00:00Z"),
            None,
            None,
            None
        )
    );
    assert_eq!(
        map["e@s"],
        chat(
            "e@s",
            Some("Epsilon"),
            Some("2024-06-01T00:00:00Z"),
            None,
            None,
            None
        )
    );
    assert_eq!(
        map["f@s"],
        chat("f@s", Some("Zeta"), None, None, None, None)
    );
    assert_eq!(
        map["g@s"],
        chat(
            "g@s",
            Some("Eta"),
            Some("2025-01-01T00:00:00Z"),
            Some("g2"),
            Some("sg2"),
            Some(1)
        )
    );
    assert_eq!(
        map["h@s"],
        chat(
            "h@s",
            Some("Theta"),
            None,
            Some("year-invalid-offset"),
            Some("sh1"),
            Some(0)
        )
    );
    assert_eq!(
        map["i@s"],
        chat(
            "i@s",
            Some("Iota"),
            Some("0001-01-01T00:00:00Z"),
            Some("year-1-valid"),
            Some("si"),
            Some(1)
        )
    );
    assert_eq!(
        map["l@s"],
        chat("l@s", None, Some("2025-01-07T00:00:00Z"), None, None, None)
    );
    assert_eq!(
        map["m@s"],
        chat(
            "m@s",
            Some("Mu"),
            Some("2025-01-08T00:00:00Z"),
            Some("null-ts"),
            Some("sm"),
            Some(0)
        )
    );

    let without_last = reads::call_with_db(
        &conn,
        "list_chats",
        &json!({"limit": 20, "include_last_message": false}),
    )
    .expect("include_last_message=false");
    assert_eq!(
        jids(&without_last),
        vec![
            "m@s", "l@s", "h@s", "g@s", "e@s", "d@s", "c@s", "b@s", "a@s", "f@s", "i@s"
        ]
    );

    let by_name = reads::call_with_db(
        &conn,
        "list_chats",
        &json!({"limit": 20, "sort_by": "name"}),
    )
    .expect("sort_by name");
    assert_eq!(
        jids(&by_name),
        vec![
            "l@s", "a@s", "b@s", "d@s", "e@s", "g@s", "c@s", "i@s", "m@s", "h@s", "f@s"
        ]
    );

    let filtered =
        reads::call_with_db(&conn, "list_chats", &json!({"query": "gamma", "limit": 20}))
            .expect("filtered query");
    assert_eq!(jids(&filtered), vec!["c@s"]);
    assert_eq!(filtered[0], map["c@s"]);

    let none = reads::call_with_db(
        &conn,
        "list_chats",
        &json!({"query": "no-such-chat", "limit": 20}),
    )
    .expect("empty filter");
    assert_eq!(none, json!([]));

    let page1 = reads::call_with_db(
        &conn,
        "list_chats",
        &json!({"limit": 3, "page": 1, "include_last_message": true}),
    )
    .expect("page 1");
    assert_eq!(jids(&page1), vec!["a@s", "g@s", "e@s"]);
    let page2 = reads::call_with_db(
        &conn,
        "list_chats",
        &json!({"limit": 3, "page": 2, "include_last_message": true}),
    )
    .expect("page 2");
    assert_eq!(jids(&page2), vec!["d@s", "i@s", "b@s"]);
    let page3 = reads::call_with_db(
        &conn,
        "list_chats",
        &json!({"limit": 3, "page": 3, "include_last_message": true}),
    )
    .expect("page 3");
    assert_eq!(jids(&page3), vec!["f@s", "h@s"]);
}

#[test]
fn list_chats_last_preserves_large_payloads_ties_nulls_and_filters() {
    let dir = TempDir::new().expect("tempdir");
    let conn = open_db(dir.path());
    let large_a = format!("chat-a-{}", "a".repeat(4096));
    let large_b = format!("chat-b-{}", "b".repeat(4096));
    let large_c = format!("chat-c-{}", "c".repeat(4096));
    conn.execute_batch(
        r#"
        INSERT INTO chats (jid, name, last_message_time) VALUES
          ('a@s', 'Alpha Large', '2020-01-01T00:00:00Z'),
          ('b@s', 'Beta Large', '2021-01-01T00:00:00Z'),
          ('c@s', 'Gamma Large', '2022-01-01T00:00:00Z'),
          ('d@s', 'Delta Large', NULL);
        "#,
    )
    .expect("large chats");
    for (id, chat_jid, sender, content, timestamp, is_from_me) in [
        (
            "a-old",
            "a@s",
            "sender-a-old",
            "a-old-content",
            "2025-01-01T00:00:00Z",
            0,
        ),
        (
            "a-tie-1",
            "a@s",
            "sender-a-tie-1",
            "a-tie-1-content",
            "2025-01-02T00:00:00Z",
            0,
        ),
        (
            "a-tie-2",
            "a@s",
            "sender-a-tie-2",
            large_a.as_str(),
            "2025-01-02T00:00:00Z",
            1,
        ),
        (
            "b-old",
            "b@s",
            "sender-b-old",
            "b-old-content",
            "2025-01-01T00:00:00Z",
            0,
        ),
        (
            "c-1",
            "c@s",
            "sender-c-1",
            large_c.as_str(),
            "2025-01-04T00:00:00Z",
            1,
        ),
    ] {
        conn.execute(
            "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type) VALUES (?1, ?2, ?3, ?4, ?5, ?6, NULL)",
            rusqlite::params![id, chat_jid, sender, content, timestamp, is_from_me],
        )
        .expect("large message");
    }
    // Exercise the NULL-id path separately without using a NULL literal in the loop.
    conn.execute(
        "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type) VALUES (NULL, 'b@s', 'sender-b-null-real', ?1, '2025-01-05T00:00:00Z', 1, NULL)",
        rusqlite::params![large_b.as_str()],
    )
    .expect("null id large message");

    let all = reads::call_with_db(
        &conn,
        "list_chats",
        &json!({"limit": 20, "include_last_message": true}),
    )
    .expect("large unfiltered list_chats");
    let map = by_jid(&all);
    assert_eq!(map["a@s"]["last_message"], large_a);
    assert_eq!(map["a@s"]["last_sender"], "sender-a-tie-2");
    assert_eq!(map["a@s"]["last_is_from_me"], 1);
    assert_eq!(map["b@s"]["last_message"], Value::Null);
    assert_eq!(map["b@s"]["last_sender"], Value::Null);
    assert_eq!(map["b@s"]["last_is_from_me"], Value::Null);
    assert_eq!(map["b@s"]["last_message_time"], "2021-01-01T00:00:00Z");
    assert_eq!(map["c@s"]["last_message"], large_c);
    assert_eq!(map["d@s"]["last_message"], Value::Null);

    let filtered = reads::call_with_db(
        &conn,
        "list_chats",
        &json!({"query": "Gamma Large", "limit": 20, "include_last_message": true}),
    )
    .expect("large filtered list_chats");
    assert_eq!(jids(&filtered), vec!["c@s"]);
    assert_eq!(filtered[0]["last_message"], large_c);
}
