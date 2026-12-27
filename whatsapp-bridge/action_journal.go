package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

const (
	actionJournalTable           = "action_journal_v1"
	actionJournalDBTimeout       = time.Second
	actionJournalStateReserved   = "reserved"
	actionJournalStateConfirmed  = "confirmed"
	actionJournalStateUnresolved = "unresolved"
)

var (
	errActionJournalUpdate = errors.New("action journal update failed")
	errActionJournalSchema = errors.New("action journal schema is incompatible")
	errActionJournalSetup  = errors.New("action journal setup failed")
)

const actionJournalSchema = `
CREATE TABLE IF NOT EXISTS action_journal_v1 (
	key_hash BLOB PRIMARY KEY,
	payload_digest BLOB NOT NULL,
	state TEXT NOT NULL,
	status_code INTEGER NOT NULL,
	message_id TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL
)`

// initActionJournal creates the additive action journal table without touching
// migrations or PRAGMA user_version. It is safe to call repeatedly, but fails
// closed if an existing object with the journal name is not exactly compatible.
func initActionJournal(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return errActionJournalSetup
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dbCtx, cancel := context.WithTimeout(ctx, actionJournalDBTimeout)
	defer cancel()
	var objectType string
	err := db.QueryRowContext(dbCtx, `SELECT type FROM sqlite_master WHERE name = ?`, actionJournalTable).Scan(&objectType)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err := db.ExecContext(dbCtx, actionJournalSchema); err != nil {
			return errActionJournalSetup
		}
	case err != nil:
		return errActionJournalSetup
	default:
		if objectType != "table" {
			return errActionJournalSchema
		}
	}
	return validateActionJournalSchema(dbCtx, db)
}

func validateActionJournalSchema(ctx context.Context, db *sql.DB) error {
	var objectType string
	err := db.QueryRowContext(ctx, `SELECT type FROM sqlite_master WHERE name = ?`, actionJournalTable).Scan(&objectType)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errActionJournalSchema
		}
		return errActionJournalSetup
	}
	if objectType != "table" {
		return errActionJournalSchema
	}
	var triggerCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND tbl_name = ?`, actionJournalTable).Scan(&triggerCount); err != nil {
		return errActionJournalSetup
	}
	if triggerCount != 0 {
		return errActionJournalSchema
	}

	expected := map[string]struct {
		typ       string
		allowNull bool
	}{
		"key_hash":       {typ: "BLOB", allowNull: true},
		"payload_digest": {typ: "BLOB"},
		"state":          {typ: "TEXT"},
		"status_code":    {typ: "INTEGER"},
		"message_id":     {typ: "TEXT"},
		"created_at":     {typ: "INTEGER"},
		"expires_at":     {typ: "INTEGER"},
	}
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(action_journal_v1)`)
	if err != nil {
		return errActionJournalSetup
	}
	seen := make(map[string]bool, len(expected))
	for rows.Next() {
		var cid, notNull, pk int
		var name, columnType string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &pk); err != nil {
			_ = rows.Close()
			return errActionJournalSetup
		}
		want, ok := expected[name]
		if !ok || seen[name] {
			_ = rows.Close()
			return errActionJournalSchema
		}
		if strings.ToUpper(strings.TrimSpace(columnType)) != want.typ {
			_ = rows.Close()
			return errActionJournalSchema
		}
		if name == "key_hash" {
			if notNull != 0 && notNull != 1 {
				_ = rows.Close()
				return errActionJournalSchema
			}
		} else if notNull != 1 || pk != 0 {
			_ = rows.Close()
			return errActionJournalSchema
		}
		seen[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return errActionJournalSetup
	}
	if err := rows.Close(); err != nil {
		return errActionJournalSetup
	}
	if len(seen) != len(expected) {
		return errActionJournalSchema
	}
	return validateActionJournalKeyHashUnique(ctx, db)
}

func validateActionJournalKeyHashUnique(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `PRAGMA index_list(action_journal_v1)`)
	if err != nil {
		return errActionJournalSetup
	}
	var candidates []string
	for rows.Next() {
		var seq, unique, partial int
		var name, origin string
		if err := rows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
			_ = rows.Close()
			return errActionJournalSetup
		}
		if unique == 1 && partial == 0 {
			candidates = append(candidates, name)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return errActionJournalSetup
	}
	if err := rows.Close(); err != nil {
		return errActionJournalSetup
	}
	for _, name := range candidates {
		quoted := `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
		infoRows, err := db.QueryContext(ctx, `PRAGMA index_info(`+quoted+`)`)
		if err != nil {
			return errActionJournalSetup
		}
		validColumns := true
		var columns []string
		for infoRows.Next() {
			var seqno, cid int
			var columnName sql.NullString
			if err := infoRows.Scan(&seqno, &cid, &columnName); err != nil {
				_ = infoRows.Close()
				return errActionJournalSetup
			}
			if !columnName.Valid || cid < 0 {
				validColumns = false
				continue
			}
			columns = append(columns, columnName.String)
		}
		if err := infoRows.Err(); err != nil {
			_ = infoRows.Close()
			return errActionJournalSetup
		}
		if err := infoRows.Close(); err != nil {
			return errActionJournalSetup
		}
		if validColumns && len(columns) == 1 && columns[0] == "key_hash" {
			return nil
		}
	}
	return errActionJournalSchema
}

type actionJournalReservation struct {
	state    idempotencyState
	response idempotentResponse
}

func hashIdempotencyKey(key string) [32]byte {
	return sha256.Sum256([]byte(key))
}

func journalMessageID(raw string) (string, bool) {
	if raw == "" || raw != strings.TrimSpace(raw) || len(raw) > maxActionMessageIDBytes || strings.ContainsRune(raw, 0) {
		return "", false
	}
	return raw, true
}

func journalConfirmedMessageID(response idempotentResponse) (string, bool) {
	if response.status != http.StatusOK {
		return "", false
	}
	var payload struct {
		Success   bool   `json:"success"`
		MessageID string `json:"message_id"`
	}
	if err := json.Unmarshal(response.body, &payload); err != nil || !payload.Success {
		return "", false
	}
	return journalMessageID(payload.MessageID)
}

func sanitizeJournalStatus(status int) int {
	if status < 100 || status > 599 {
		return 0
	}
	return status
}

func replayJournalResponse(messageID string) idempotentResponse {
	payload, err := json.Marshal(SendMessageResponse{
		Success:   true,
		Message:   "Message sent",
		MessageID: messageID,
	})
	if err != nil {
		payload = []byte(`{"success":true,"message":"Message sent"}`)
	}
	return idempotentResponse{
		status: http.StatusOK,
		header: http.Header{"Content-Type": {"application/json"}},
		body:   append([]byte(nil), payload...),
	}
}

func (s *idempotencyStore) reserveActionJournal(ctx context.Context, keyHash [32]byte, digest [32]byte) (actionJournalReservation, error) {
	if s.db == nil {
		return actionJournalReservation{state: idempotencyProceed}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dbCtx, cancel := context.WithTimeout(ctx, actionJournalDBTimeout)
	defer cancel()

	nowTime := s.now().UTC()
	now := nowTime.Unix()
	expires := nowTime.Add(s.retention).Unix()
	if _, err := s.db.ExecContext(dbCtx, `DELETE FROM action_journal_v1 WHERE expires_at <= ?`, now); err != nil {
		return actionJournalReservation{}, err
	}
	result, err := s.db.ExecContext(dbCtx, `
		INSERT OR IGNORE INTO action_journal_v1
			(key_hash, payload_digest, state, status_code, message_id, created_at, expires_at)
		SELECT ?, ?, ?, 0, '', ?, ?
		WHERE (SELECT COUNT(*) FROM action_journal_v1 WHERE expires_at > ?) < ?
	`, keyHash[:], digest[:], actionJournalStateReserved, now, expires, now, s.max)
	if err != nil {
		return actionJournalReservation{}, err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return actionJournalReservation{}, err
	}
	if inserted == 1 {
		return actionJournalReservation{state: idempotencyProceed}, nil
	}

	var storedDigest []byte
	var state, messageID string
	var statusCode int
	var expiresAt int64
	err = s.db.QueryRowContext(dbCtx, `
		SELECT payload_digest, state, status_code, message_id, expires_at
		FROM action_journal_v1 WHERE key_hash = ?
	`, keyHash[:]).Scan(&storedDigest, &state, &statusCode, &messageID, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return actionJournalReservation{state: idempotencyFull}, nil
	}
	if err != nil {
		return actionJournalReservation{}, err
	}
	if expiresAt <= now {
		return actionJournalReservation{state: idempotencyUnknownDelivery}, nil
	}
	if !bytes.Equal(storedDigest, digest[:]) {
		return actionJournalReservation{state: idempotencyConflict}, nil
	}
	if state == actionJournalStateConfirmed && statusCode == http.StatusOK {
		if id, ok := journalMessageID(messageID); ok {
			return actionJournalReservation{state: idempotencyReplay, response: replayJournalResponse(id)}, nil
		}
	}
	return actionJournalReservation{state: idempotencyUnknownDelivery}, nil
}

func (s *idempotencyStore) completeActionJournal(ctx context.Context, keyHash [32]byte, digest [32]byte, response idempotentResponse) error {
	if s.db == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dbCtx, cancel := context.WithTimeout(ctx, actionJournalDBTimeout)
	defer cancel()

	nowTime := s.now().UTC()
	expires := nowTime.Add(s.retention).Unix()
	state := actionJournalStateUnresolved
	statusCode := sanitizeJournalStatus(response.status)
	messageID := ""
	if id, ok := journalConfirmedMessageID(response); ok {
		state = actionJournalStateConfirmed
		statusCode = http.StatusOK
		messageID = id
	}
	result, err := s.db.ExecContext(dbCtx, `
		UPDATE action_journal_v1
		SET state = ?, status_code = ?, message_id = ?, expires_at = ?
		WHERE key_hash = ? AND payload_digest = ? AND state = ?
	`, state, statusCode, messageID, expires, keyHash[:], digest[:], actionJournalStateReserved)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return errActionJournalUpdate
	}
	return nil
}
