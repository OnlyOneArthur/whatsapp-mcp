package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

func TestMessageStoreMigration(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WHATSAPP_MCP_DATA_DIR", dir)
	dsn, err := storeDSN("messages.db")
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	if _, err := legacy.Exec(`
		CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
		CREATE TABLE messages (
			id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP, is_from_me BOOLEAN,
			media_type TEXT, filename TEXT, url TEXT, media_key BLOB, file_sha256 BLOB,
			file_enc_sha256 BLOB, file_length INTEGER, PRIMARY KEY (id, chat_jid),
			FOREIGN KEY (chat_jid) REFERENCES chats(jid)
		);
		INSERT INTO chats VALUES ('legacy', 'Legacy', '2025-01-01 12:00:00-05:00');
		INSERT INTO messages VALUES ('abc', 'legacy', 'sender', 'fixture', '2025-01-01 12:00:00-05:00',
			0, 'image', 'fixture.jpg', 'fixture-url', x'AABB', x'CCDD', x'EEFF', 2);
	`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		store, err := NewMessageStore(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var version, chats, messages int
		err = store.db.QueryRow("PRAGMA user_version").Scan(&version)
		if closeErr := store.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if err != nil || version != 2 {
			t.Fatalf("schema version = %d, err = %v", version, err)
		}
		// The old connection still reads the same rows after upgrade and reopen.
		if err := legacy.QueryRow(`SELECT (SELECT count(*) FROM chats), (SELECT count(*) FROM messages)`).Scan(&chats, &messages); err != nil || chats != 1 || messages != 1 {
			t.Fatalf("legacy row counts = %d/%d, err = %v", chats, messages, err)
		}
		var id, jid, name, text, key, checksum, encryptedChecksum string
		var directPath sql.NullString
		if err := legacy.QueryRow(`SELECT m.id, c.jid, c.name, m.content, hex(m.media_key), hex(m.file_sha256), hex(m.file_enc_sha256), m.direct_path
			FROM messages m JOIN chats c ON c.jid = m.chat_jid`).Scan(&id, &jid, &name, &text, &key, &checksum, &encryptedChecksum, &directPath); err != nil ||
			id != "abc" || jid != "legacy" || name != "Legacy" || text != "fixture" || key != "AABB" || checksum != "CCDD" || encryptedChecksum != "EEFF" || directPath.Valid {
			t.Fatalf("legacy fixture changed: %v", err)
		}
	}
	if _, err := legacy.Exec("PRAGMA user_version=99"); err != nil {
		t.Fatal(err)
	}
	if store, err := NewMessageStore(t.Context()); err == nil {
		store.Close()
		t.Fatal("accepted a future schema version")
	}
	var version int
	if err := legacy.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 99 {
		t.Fatalf("future version changed to %d: %v", version, err)
	}
	if _, err := legacy.Exec("PRAGMA user_version=1"); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	snapshot, err := os.ReadFile(filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	restoreDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(restoreDir, "messages.db"), snapshot, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WHATSAPP_MCP_DATA_DIR", restoreDir)
	restored, err := NewMessageStore(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	var id, jid, text string
	if err := restored.db.QueryRow("SELECT id, chat_jid, content FROM messages").Scan(&id, &jid, &text); err != nil ||
		id != "abc" || jid != "legacy" || text != "fixture" {
		t.Fatalf("restored fixture changed: %v", err)
	}
}

func TestMessageStoreMigrationRollback(t *testing.T) {
	t.Setenv("WHATSAPP_MCP_DATA_DIR", t.TempDir())
	dsn, err := storeDSN("messages.db")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// This index name conflicts with CREATE TABLE messages after CREATE TABLE chats.
	if _, err := db.Exec("CREATE TABLE fixture (x); CREATE INDEX messages ON fixture(x)"); err != nil {
		t.Fatal(err)
	}
	if store, err := NewMessageStore(t.Context()); err == nil {
		store.Close()
		t.Fatal("expected incompatible schema to fail")
	}
	var tables, version int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name='chats'").Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("partial migration created chats: tables=%d err=%v", tables, err)
	}
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 0 {
		t.Fatalf("partial migration changed version to %d: %v", version, err)
	}
}

func TestMessageIngestionReplayAndAtomicity(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WHATSAPP_MCP_DATA_DIR", dir)
	store, err := NewMessageStore(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	observer, err := sql.Open("sqlite3", filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	latest := time.Date(2025, 1, 1, 12, 0, 0, 0, time.FixedZone("fixture", -5*3600))
	older := latest.UTC().Add(-time.Hour)
	write := func(id, chat, text string, ts time.Time) error {
		return store.StoreMessage(t.Context(), id, chat, "Fixture", "sender", text, ts, false, "", "", "", nil, nil, nil, 0)
	}
	// Simulate a legacy local-offset summary and a replay with (wrong) newer metadata.
	if _, err := store.db.Exec("INSERT INTO chats VALUES (?, ?, ?)", "chat", "Legacy", latest); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		id, chat, text string
		ts             time.Time
	}{
		{"shared", "chat", "first", latest},
		{"old", "chat", "old", older},
		{"shared", "chat", "changed", latest.Add(time.Hour)},
		{"shared", "other", "another chat", older},
		{"", "missing-id", "ignored", latest},
		{"empty", "empty-content", "", latest},
	} {
		if err := write(row.id, row.chat, row.text, row.ts); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.Exec(`CREATE TRIGGER fail_message BEFORE INSERT ON messages
		WHEN NEW.id = 'interrupted' BEGIN SELECT RAISE(ABORT, 'fixture rollback'); END;`); err != nil {
		t.Fatal(err)
	}
	if err := write("interrupted", "new-chat", "uncommitted", latest); err == nil {
		t.Fatal("expected injected write failure")
	}
	if _, err := store.db.Exec(`CREATE TRIGGER fail_summary BEFORE UPDATE ON chats
		WHEN NEW.jid = 'chat' BEGIN SELECT RAISE(ABORT, 'fixture summary rollback'); END;`); err != nil {
		t.Fatal(err)
	}
	if err := write("incomplete-summary", "chat", "uncommitted", latest.Add(time.Hour)); err == nil {
		t.Fatal("expected injected failure after message insert")
	}
	var text, name string
	var timestamp time.Time
	if err := observer.QueryRow("SELECT name, last_message_time FROM chats WHERE jid='chat'").Scan(&name, &timestamp); err != nil || name != "Legacy" || !timestamp.Equal(latest) {
		t.Fatalf("chat summary regressed: %q %v %v", name, timestamp, err)
	}
	if err := observer.QueryRow("SELECT content FROM messages WHERE id='shared' AND chat_jid='chat'").Scan(&text); err != nil || text != "first" {
		t.Fatalf("duplicate changed stored message: %q %v", text, err)
	}
	var chats, messages int
	if err := observer.QueryRow(`SELECT (SELECT count(*) FROM chats), (SELECT count(*) FROM messages)`).Scan(&chats, &messages); err != nil || chats != 2 || messages != 3 {
		t.Fatalf("partial write or missing rows: %d/%d: %v", chats, messages, err)
	}
}

func TestHistoryIngestionSkipsInvalidEntries(t *testing.T) {
	t.Setenv("WHATSAPP_MCP_DATA_DIR", t.TempDir())
	store, err := NewMessageStore(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	jid := types.NewJID("100", types.DefaultUserServer)
	if _, err := store.db.Exec("INSERT INTO chats VALUES (?, ?, ?)", jid.String(), "fixture", time.Unix(10, 0)); err != nil {
		t.Fatal(err)
	}
	entry := func(id string, seconds uint64) *waProto.HistorySyncMsg {
		return &waProto.HistorySyncMsg{Message: &waProto.WebMessageInfo{
			Key: &waProto.MessageKey{ID: proto.String(id)}, MessageTimestamp: proto.Uint64(seconds),
			Message: &waProto.Message{Conversation: proto.String("history fixture")},
		}}
	}
	handleHistorySync(t.Context(), nil, store, ownAccount(types.JID{}), &events.HistorySync{Data: &waProto.HistorySync{Conversations: []*waProto.Conversation{{
		ID: proto.String(jid.String()), Messages: []*waProto.HistorySyncMsg{nil, entry("", 200), entry("latest", 30), entry("older", 20)},
	}}}}, waLog.Stdout("test", "INFO", false))
	var count int
	var latest time.Time
	if err := store.db.QueryRow("SELECT count(*) FROM messages").Scan(&count); err != nil || count != 2 {
		t.Fatalf("history count = %d, err = %v", count, err)
	}
	if err := store.db.QueryRow("SELECT last_message_time FROM chats WHERE jid=?", jid.String()).Scan(&latest); err != nil || latest.Unix() != 30 {
		t.Fatalf("history summary = %v, err = %v", latest, err)
	}
}
