package main

import (
	"context"
	"database/sql"
	"errors"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
)

var (
	errReadStateStorage = errors.New("read state storage failed")
	errReadStateSetup   = errors.New("read state schema setup failed")
)

func initReadState(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return errReadStateSetup
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return readStateError(ctx, err)
	}
	defer tx.Rollback()

	var existingType string
	err = tx.QueryRowContext(ctx, `SELECT type FROM sqlite_schema WHERE name = 'chat_read_state_v1'`).Scan(&existingType)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err := tx.ExecContext(ctx, `
			CREATE TABLE chat_read_state_v1 (
				chat_jid TEXT PRIMARY KEY,
				unread_count INTEGER NULL,
				marked_unread INTEGER NULL,
				conversation_ts INTEGER NOT NULL,
				observed_at INTEGER NOT NULL
			)
		`); err != nil {
			return readStateError(ctx, err)
		}
	case err != nil:
		return readStateError(ctx, err)
	case existingType != "table":
		return errReadStateSetup
	}
	if err := tx.Commit(); err != nil {
		return readStateError(ctx, err)
	}
	return nil
}

func readStateError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return errReadStateStorage
}

func (store *MessageStore) storeReadStateSnapshot(ctx context.Context, chatJID string, conversation *waProto.Conversation) error {
	if store == nil || store.db == nil || chatJID == "" || conversation == nil {
		return nil
	}
	rawTS := conversation.GetConversationTimestamp()
	if rawTS == 0 || rawTS > uint64(maxStoreTimestampUnix) {
		return nil
	}
	unreadPresent := conversation.UnreadCount != nil
	markedPresent := conversation.MarkedAsUnread != nil
	if !unreadPresent && !markedPresent {
		return nil
	}

	var unread sql.NullInt64
	if unreadPresent {
		unread = sql.NullInt64{Int64: int64(*conversation.UnreadCount), Valid: true}
	}
	var marked sql.NullInt64
	if markedPresent {
		value := int64(0)
		if *conversation.MarkedAsUnread {
			value = 1
		}
		marked = sql.NullInt64{Int64: value, Valid: true}
	}

	_, err := store.db.ExecContext(ctx, `
		INSERT INTO chat_read_state_v1 (chat_jid, unread_count, marked_unread, conversation_ts, observed_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(chat_jid) DO UPDATE SET
			unread_count = excluded.unread_count,
			marked_unread = excluded.marked_unread,
			conversation_ts = excluded.conversation_ts,
			observed_at = excluded.observed_at
		WHERE excluded.conversation_ts > chat_read_state_v1.conversation_ts
	`, chatJID, unread, marked, int64(rawTS), time.Now().Unix())
	if err != nil {
		return readStateError(ctx, err)
	}
	return nil
}
