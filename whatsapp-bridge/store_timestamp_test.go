package main

import (
	"database/sql"
	"strings"
	"testing"
	"time"
)

// newTimestampStore opens a synthetic store in a temporary data directory.
func newTimestampStore(t *testing.T) *MessageStore {
	t.Helper()
	t.Setenv("WHATSAPP_MCP_DATA_DIR", t.TempDir())
	store, err := NewMessageStore(t.Context())
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func storedTimestamp(t *testing.T, store *MessageStore, query string, args ...any) time.Time {
	t.Helper()
	var ts time.Time
	if err := store.db.QueryRow(query, args...).Scan(&ts); err != nil {
		t.Fatalf("read timestamp: %v", err)
	}
	return ts
}

func storedText(t *testing.T, db *sql.DB, query string, args ...any) string {
	t.Helper()
	var text string
	if err := db.QueryRow(query, args...).Scan(&text); err != nil {
		t.Fatalf("read timestamp text: %v", err)
	}
	return text
}

// TestStoreMessageStoresCanonicalUTCTimestamps pins the storage contract the
// read side depends on: a caller's zone must not leak into SQLite text, because
// the server formats the stored value and filters on it independently.
func TestStoreMessageStoresCanonicalUTCTimestamps(t *testing.T) {
	store := newTimestampStore(t)
	local := time.FixedZone("UTC+8", 8*3600)
	ts := time.Date(2026, 12, 15, 1, 22, 40, 0, local)
	if err := store.StoreMessage(t.Context(), "msg", "100@s.whatsapp.net", "Fixture", "100", "hello", ts, false,
		"", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage: %v", err)
	}

	for _, tc := range []struct {
		name string
		read string
		text string
	}{
		{
			name: "message",
			read: "SELECT timestamp FROM messages WHERE id='msg'",
			text: "SELECT CAST((SELECT timestamp FROM messages WHERE id='msg') AS TEXT)",
		},
		{
			name: "chat summary",
			read: "SELECT last_message_time FROM chats WHERE jid='100@s.whatsapp.net'",
			text: "SELECT CAST((SELECT last_message_time FROM chats WHERE jid='100@s.whatsapp.net') AS TEXT)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parsed := storedTimestamp(t, store, tc.read)
			if !parsed.Equal(ts) {
				t.Errorf("stored instant = %v, want %v", parsed.UTC(), ts.UTC())
			}
			if _, offset := parsed.Zone(); offset != 0 {
				t.Errorf("stored zone offset = %d minutes, want 0", offset/60)
			}
			if text := storedText(t, store.db, tc.text); strings.Contains(text, "+08:00") {
				t.Errorf("stored text = %q, want no host-local offset", text)
			}
		})
	}
}

// TestStoreMessageComparesLegacySummaryByInstant covers stores written before
// timestamps were normalized: a legacy +08:00 summary must still advance for a
// newer UTC message and stay put for an older one.
func TestStoreMessageComparesLegacySummaryByInstant(t *testing.T) {
	store := newTimestampStore(t)
	chat := "100@s.whatsapp.net"
	// Legacy row: 2026-12-14 23:00+08:00 is 2026-12-14 15:00Z.
	if _, err := store.db.Exec("INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)",
		chat, "Fixture", "2026-12-14 23:00:00+08:00"); err != nil {
		t.Fatalf("seed legacy summary: %v", err)
	}

	newer := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)
	if err := store.StoreMessage(t.Context(), "newer", chat, "Fixture", "100", "newer", newer, false,
		"", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage(newer): %v", err)
	}
	if got := storedTimestamp(t, store, "SELECT last_message_time FROM chats WHERE jid=?", chat); !got.Equal(newer) {
		t.Errorf("summary after newer = %v, want %v", got.UTC(), newer)
	}

	older := time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC)
	if err := store.StoreMessage(t.Context(), "older", chat, "Fixture", "100", "older", older, false,
		"", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage(older): %v", err)
	}
	if got := storedTimestamp(t, store, "SELECT last_message_time FROM chats WHERE jid=?", chat); !got.Equal(newer) {
		t.Errorf("summary after older = %v, want %v (must not regress)", got.UTC(), newer)
	}
}

// TestStoreMessageDuplicateReplayKeepsOriginalTimestamp pins that a replay
// cannot rewrite the instant of an already stored message.
func TestStoreMessageDuplicateReplayKeepsOriginalTimestamp(t *testing.T) {
	store := newTimestampStore(t)
	chat := "100@s.whatsapp.net"
	original := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	if err := store.StoreMessage(t.Context(), "msg", chat, "Fixture", "100", "original", original, false,
		"", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage: %v", err)
	}
	replay := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	if err := store.StoreMessage(t.Context(), "msg", chat, "Fixture", "100", "changed", replay, false,
		"", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage(replay): %v", err)
	}
	if got := storedTimestamp(t, store, "SELECT timestamp FROM messages WHERE id='msg'"); !got.Equal(original) {
		t.Errorf("replay moved the instant to %v, want %v", got.UTC(), original)
	}
}
