package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	agentBatchesTable = "agent_batches_v1"
	agentEventsTable  = "agent_events_v1"

	agentQuietPeriod             = 15 * time.Second
	agentMaxBatchWait            = 60 * time.Second
	agentCooldownPeriod          = 60 * time.Second
	agentProcessingLease         = 120 * time.Second
	agentAbandonedLeaseBackoff   = 60 * time.Second
	agentReadyCandidatePage      = 32
	agentReadyCandidatePages     = 8
	agentRetentionPeriod         = 7 * 24 * time.Hour
	agentMaxStoredEventsPerBatch = 64
	agentMaxRetentionBatches     = 512
	agentMaxRetentionEvents      = 4096

	agentStateOpen    = "open"
	agentStateReady   = "ready"
	agentStateLeased  = "leased"
	agentStateDone    = "done"
	agentStateExpired = "expired"
)

var errAgentBatchInvalid = errors.New("agent batch is not available")

const agentStoreSchema = `
CREATE TABLE IF NOT EXISTS agent_batches_v1 (
	batch_id TEXT PRIMARY KEY,
	chat_jid TEXT NOT NULL,
	sender_jid TEXT NOT NULL,
	sender_pn TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL,
	mode TEXT NOT NULL,
	state TEXT NOT NULL,
	truncated INTEGER NOT NULL DEFAULT 0,
	first_ts INTEGER NOT NULL,
	last_ts INTEGER NOT NULL,
	ready_at INTEGER NOT NULL,
	lease_until INTEGER NOT NULL DEFAULT 0,
	cooldown_until INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS agent_events_v1 (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	batch_id TEXT NOT NULL,
	message_id TEXT NOT NULL,
	chat_jid TEXT NOT NULL,
	sender_jid TEXT NOT NULL,
	sender_pn TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL,
	text TEXT NOT NULL,
	timestamp INTEGER NOT NULL,
	received_at INTEGER NOT NULL,
	UNIQUE(chat_jid, message_id)
);

CREATE INDEX IF NOT EXISTS idx_agent_batches_ready_v1
	ON agent_batches_v1(state, ready_at, batch_id);
CREATE INDEX IF NOT EXISTS idx_agent_batches_pair_v1
	ON agent_batches_v1(chat_jid, sender_jid, state);
CREATE INDEX IF NOT EXISTS idx_agent_events_batch_v1
	ON agent_events_v1(batch_id, timestamp, seq);

CREATE TABLE IF NOT EXISTS agent_actions_v1 (
	batch_id TEXT PRIMARY KEY,
	action TEXT NOT NULL,
	approval_id TEXT NOT NULL UNIQUE,
	recipient TEXT NOT NULL,
	text TEXT NOT NULL,
	status TEXT NOT NULL,
	original_mode TEXT NOT NULL,
	source_digest TEXT NOT NULL,
	expires_at INTEGER NOT NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	message_id TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_agent_actions_approval_v1
	ON agent_actions_v1(approval_id);
CREATE INDEX IF NOT EXISTS idx_agent_actions_status_v1
	ON agent_actions_v1(status, expires_at);
CREATE TRIGGER IF NOT EXISTS agent_actions_immutable_v1
	BEFORE UPDATE OF batch_id, action, approval_id, recipient, text, original_mode, source_digest, expires_at, created_at
	ON agent_actions_v1
	BEGIN
		SELECT RAISE(ABORT, 'agent action identity is immutable');
	END;
`

type agentTableSpec struct {
	name    string
	columns []agentColumnSpec
}

type agentColumnSpec struct {
	name string
	typ  string
	pk   int
}

var agentSchemaSpecs = []agentTableSpec{
	{
		name: agentBatchesTable,
		columns: []agentColumnSpec{
			{"batch_id", "TEXT", 1},
			{"chat_jid", "TEXT", 0},
			{"sender_jid", "TEXT", 0},
			{"sender_pn", "TEXT", 0},
			{"kind", "TEXT", 0},
			{"mode", "TEXT", 0},
			{"state", "TEXT", 0},
			{"truncated", "INTEGER", 0},
			{"first_ts", "INTEGER", 0},
			{"last_ts", "INTEGER", 0},
			{"ready_at", "INTEGER", 0},
			{"lease_until", "INTEGER", 0},
			{"cooldown_until", "INTEGER", 0},
			{"created_at", "INTEGER", 0},
			{"updated_at", "INTEGER", 0},
		},
	},
	{
		name: agentEventsTable,
		columns: []agentColumnSpec{
			{"seq", "INTEGER", 1},
			{"batch_id", "TEXT", 0},
			{"message_id", "TEXT", 0},
			{"chat_jid", "TEXT", 0},
			{"sender_jid", "TEXT", 0},
			{"sender_pn", "TEXT", 0},
			{"kind", "TEXT", 0},
			{"text", "TEXT", 0},
			{"timestamp", "INTEGER", 0},
			{"received_at", "INTEGER", 0},
		},
	},
	{
		name: agentActionsTable,
		columns: []agentColumnSpec{
			{"batch_id", "TEXT", 1},
			{"action", "TEXT", 0},
			{"approval_id", "TEXT", 0},
			{"recipient", "TEXT", 0},
			{"text", "TEXT", 0},
			{"status", "TEXT", 0},
			{"original_mode", "TEXT", 0},
			{"source_digest", "TEXT", 0},
			{"expires_at", "INTEGER", 0},
			{"created_at", "INTEGER", 0},
			{"updated_at", "INTEGER", 0},
			{"message_id", "TEXT", 0},
		},
	},
}

func initAgentStore(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, spec := range agentSchemaSpecs {
		exists, err := agentTableExists(ctx, tx, spec.name)
		if err != nil {
			return err
		}
		if exists {
			if err := validateAgentTableSpec(ctx, tx, spec); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, agentStoreSchema); err != nil {
		return err
	}
	for _, spec := range agentSchemaSpecs {
		if err := validateAgentTableSpec(ctx, tx, spec); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func agentTableExists(ctx context.Context, tx *sql.Tx, name string) (bool, error) {
	var found string
	err := tx.QueryRowContext(ctx, `SELECT type FROM sqlite_master WHERE name = ?`, name).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if found != "table" {
		return false, fmt.Errorf("agent schema object %s has unexpected type %q", name, found)
	}
	return true, nil
}

func validateAgentTableSpec(ctx context.Context, tx *sql.Tx, spec agentTableSpec) error {
	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(`+spec.name+`)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type colInfo struct {
		name string
		typ  string
		pk   int
	}
	var actual []colInfo
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var defaultValue sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk); err != nil {
			return err
		}
		actual = append(actual, colInfo{name: name, typ: strings.ToUpper(typ), pk: pk})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(actual) != len(spec.columns) {
		return fmt.Errorf("agent schema table %s has incompatible columns", spec.name)
	}
	for i, want := range spec.columns {
		got := actual[i]
		if got.name != want.name || got.typ != want.typ || got.pk != want.pk {
			return fmt.Errorf("agent schema table %s has incompatible column %s", spec.name, want.name)
		}
	}
	return nil
}

type agentStore struct {
	db    *sql.DB
	now   func() time.Time
	newID func() (string, error)
}

func newAgentStore(db *sql.DB) *agentStore {
	return &agentStore{db: db, now: time.Now, newID: newAgentID}
}

func newAgentID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (s *agentStore) currentTime() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *agentStore) newBatchID() (string, error) {
	if s != nil && s.newID != nil {
		id, err := s.newID()
		if err != nil {
			return "", err
		}
		if !validAgentBatchID(id) {
			return "", errors.New("generated invalid agent batch id")
		}
		return id, nil
	}
	return newAgentID()
}

type agentIngestEvent struct {
	ChatJID   string
	SenderJID string
	SenderPN  string
	Kind      string
	MessageID string
	Text      string
	Mode      string
	Timestamp int64
}

type agentBatchRow struct {
	ID            string
	ChatJID       string
	SenderJID     string
	SenderPN      string
	Kind          string
	Mode          string
	State         string
	Truncated     bool
	FirstTS       int64
	LastTS        int64
	ReadyAt       int64
	LeaseUntil    int64
	CooldownUntil int64
	CreatedAt     int64
	UpdatedAt     int64
}

func (s *agentStore) ingestLiveTx(ctx context.Context, tx *sql.Tx, evt agentIngestEvent, now time.Time) error {
	if s == nil || tx == nil {
		return errors.New("agent store unavailable")
	}
	nowUnix := now.UTC().Unix()
	var exists int
	err := tx.QueryRowContext(ctx,
		`SELECT 1 FROM agent_events_v1 WHERE chat_jid = ? AND message_id = ?`,
		evt.ChatJID, evt.MessageID).Scan(&exists)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	mode := evt.Mode
	if mode != agentModeAuto {
		mode = agentModeApproval
	}

	if err := s.pruneTx(ctx, tx, nowUnix); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE agent_batches_v1 SET state = ?, updated_at = ?
		 WHERE chat_jid = ? AND sender_jid = ? AND state = ? AND ready_at <= ?`,
		agentStateReady, nowUnix, evt.ChatJID, evt.SenderJID, agentStateOpen, nowUnix); err != nil {
		return err
	}

	var (
		openID        string
		openMode      string
		openTruncated bool
		openFirstTS   int64
		openLastTS    int64
		openReadyAt   int64
		openFound     bool
	)
	var truncatedInt int
	err = tx.QueryRowContext(ctx,
		`SELECT batch_id, mode, truncated, first_ts, last_ts, ready_at
		 FROM agent_batches_v1
		 WHERE chat_jid = ? AND sender_jid = ? AND state = ? AND ready_at > ?
		 ORDER BY created_at DESC, batch_id DESC LIMIT 1`,
		evt.ChatJID, evt.SenderJID, agentStateOpen, nowUnix).
		Scan(&openID, &openMode, &truncatedInt, &openFirstTS, &openLastTS, &openReadyAt)
	if err == nil {
		openFound = true
		openTruncated = truncatedInt != 0
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	if openFound {
		var (
			count int
			bytes int64
		)
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*), COALESCE(SUM(length(CAST(text AS BLOB))), 0)
			 FROM agent_events_v1 WHERE batch_id = ?`, openID).Scan(&count, &bytes); err != nil {
			return err
		}
		if count >= agentMaxStoredEventsPerBatch {
			if _, err := tx.ExecContext(ctx,
				`UPDATE agent_batches_v1 SET state = ?, mode = ?, truncated = 1, updated_at = ? WHERE batch_id = ?`,
				agentStateReady, effectiveAgentBatchMode(openMode, mode, true), nowUnix, openID); err != nil {
				return err
			}
			openFound = false
		} else {
			newCount := count + 1
			newBytes := bytes + int64(len(evt.Text))
			truncated := openTruncated ||
				newCount > maxAgentConversationMessages ||
				newBytes > maxAgentConversationJSONBytes
			lastUnix := nowUnix
			if lastUnix < openLastTS {
				lastUnix = openLastTS
			}
			readyAt := minInt64(lastUnix+int64(agentQuietPeriod/time.Second),
				openFirstTS+int64(agentMaxBatchWait/time.Second))
			if _, err := tx.ExecContext(ctx,
				`UPDATE agent_batches_v1
				 SET truncated = ?, last_ts = ?, ready_at = ?, mode = ?, updated_at = ?
				 WHERE batch_id = ?`,
				boolToInt(truncated), lastUnix, readyAt, effectiveAgentBatchMode(openMode, mode, truncated), nowUnix, openID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO agent_events_v1
					(batch_id, message_id, chat_jid, sender_jid, sender_pn, kind, text, timestamp, received_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				openID, evt.MessageID, evt.ChatJID, evt.SenderJID, evt.SenderPN,
				evt.Kind, evt.Text, evt.Timestamp, nowUnix); err != nil {
				return err
			}
			return nil
		}
	}

	batchID, err := s.newBatchID()
	if err != nil {
		return err
	}
	var cooldownUntil int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(cooldown_until), 0) FROM agent_batches_v1
		 WHERE chat_jid = ? AND sender_jid = ? AND state = ?`,
		evt.ChatJID, evt.SenderJID, agentStateDone).Scan(&cooldownUntil); err != nil {
		return err
	}
	readyAt := nowUnix + int64(agentQuietPeriod/time.Second)
	if cooldownUntil > readyAt {
		readyAt = cooldownUntil
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO agent_batches_v1
			(batch_id, chat_jid, sender_jid, sender_pn, kind, mode, state, truncated,
			 first_ts, last_ts, ready_at, lease_until, cooldown_until, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, 0, 0, ?, ?)`,
		batchID, evt.ChatJID, evt.SenderJID, evt.SenderPN, evt.Kind, mode, agentStateOpen,
		nowUnix, nowUnix, readyAt, nowUnix, nowUnix); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO agent_events_v1
			(batch_id, message_id, chat_jid, sender_jid, sender_pn, kind, text, timestamp, received_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		batchID, evt.MessageID, evt.ChatJID, evt.SenderJID, evt.SenderPN,
		evt.Kind, evt.Text, evt.Timestamp, nowUnix); err != nil {
		return err
	}
	return nil
}

func (s *agentStore) pruneTx(ctx context.Context, tx *sql.Tx, nowUnix int64) error {
	cutoff := nowUnix - int64(agentRetentionPeriod/time.Second)
	if _, err := tx.ExecContext(ctx,
		`UPDATE agent_batches_v1 SET state = ?, updated_at = ?
		 WHERE state IN (?, ?, ?) AND created_at < ?`,
		agentStateExpired, nowUnix, agentStateOpen, agentStateReady, agentStateLeased, cutoff); err != nil {
		return err
	}
	const doomedTerminalBatches = `SELECT batch_id FROM agent_batches_v1
		WHERE state IN (?, ?) AND (
			updated_at < ? OR batch_id NOT IN (
				SELECT batch_id FROM agent_batches_v1
				WHERE state IN (?, ?)
				ORDER BY updated_at DESC, batch_id DESC
				LIMIT ?))`
	args := []any{agentStateDone, agentStateExpired, cutoff, agentStateDone, agentStateExpired,
		agentMaxRetentionBatches}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM agent_actions_v1 WHERE batch_id IN (`+doomedTerminalBatches+`)`, args...); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM agent_events_v1 WHERE batch_id IN (`+doomedTerminalBatches+`)`, args...); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM agent_batches_v1 WHERE batch_id IN (`+doomedTerminalBatches+`)`, args...); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM agent_actions_v1 WHERE NOT EXISTS (
			SELECT 1 FROM agent_batches_v1 b WHERE b.batch_id = agent_actions_v1.batch_id)`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM agent_events_v1 WHERE NOT EXISTS (
			SELECT 1 FROM agent_batches_v1 b WHERE b.batch_id = agent_events_v1.batch_id)`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM agent_events_v1 WHERE seq IN (
			SELECT e.seq FROM agent_events_v1 e
			JOIN agent_batches_v1 b ON b.batch_id = e.batch_id
			WHERE b.state IN (?, ?)
			ORDER BY e.seq DESC
			LIMIT -1 OFFSET ?)`,
		agentStateDone, agentStateExpired, agentMaxRetentionEvents); err != nil {
		return err
	}
	return nil
}

const agentBatchSelectColumns = `batch_id, chat_jid, sender_jid, sender_pn, kind, mode, state,
	truncated, first_ts, last_ts, ready_at, lease_until, cooldown_until, created_at, updated_at`

type agentRowScanner interface {
	Scan(dest ...any) error
}

func scanAgentBatchRow(scanner agentRowScanner) (agentBatchRow, error) {
	var (
		row        agentBatchRow
		truncated  int
		batchID    string
		chatJID    string
		senderJID  string
		senderPN   string
		kind       string
		mode       string
		state      string
		firstTS    int64
		lastTS     int64
		readyAt    int64
		leaseUntil int64
		cooldown   int64
		createdAt  int64
		updatedAt  int64
	)
	if err := scanner.Scan(&batchID, &chatJID, &senderJID, &senderPN, &kind, &mode, &state,
		&truncated, &firstTS, &lastTS, &readyAt, &leaseUntil, &cooldown, &createdAt, &updatedAt); err != nil {
		return row, err
	}
	row = agentBatchRow{
		ID: batchID, ChatJID: chatJID, SenderJID: senderJID, SenderPN: senderPN,
		Kind: kind, Mode: mode, State: state, Truncated: truncated != 0,
		FirstTS: firstTS, LastTS: lastTS, ReadyAt: readyAt, LeaseUntil: leaseUntil,
		CooldownUntil: cooldown, CreatedAt: createdAt, UpdatedAt: updatedAt,
	}
	return row, nil
}

func (s *agentStore) nextReadyBatch(ctx context.Context, policy agentPolicy) (agentBatch, bool, error) {
	if s == nil || s.db == nil || !policy.valid {
		return agentBatch{}, false, nil
	}
	for attempt := 0; attempt < 3; attempt++ {
		batch, ok, err := s.nextReadyBatchOnce(ctx, policy)
		if err == nil {
			return batch, ok, nil
		}
		message := err.Error()
		if (strings.Contains(message, "database is locked") || strings.Contains(message, "SQLITE_BUSY")) && attempt < 2 {
			time.Sleep(5 * time.Millisecond)
			continue
		}
		return agentBatch{}, false, err
	}
	return agentBatch{}, false, errAgentBatchInvalid
}

func (s *agentStore) nextReadyBatchOnce(ctx context.Context, policy agentPolicy) (agentBatch, bool, error) {
	now := s.currentTime()
	nowUnix := now.Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return agentBatch{}, false, err
	}
	defer tx.Rollback()

	if err := s.pruneTx(ctx, tx, nowUnix); err != nil {
		return agentBatch{}, false, err
	}

	var activeLease int
	err = tx.QueryRowContext(ctx,
		`SELECT 1 FROM agent_batches_v1 b
		 WHERE b.state = ? AND b.lease_until > ?
		   AND NOT EXISTS (SELECT 1 FROM agent_actions_v1 a WHERE a.batch_id = b.batch_id)
		 LIMIT 1`,
		agentStateLeased, nowUnix).Scan(&activeLease)
	if err == nil {
		if err := tx.Commit(); err != nil {
			return agentBatch{}, false, err
		}
		return agentBatch{}, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return agentBatch{}, false, err
	}

	for page := 0; page < agentReadyCandidatePages; page++ {
		rows, err := tx.QueryContext(ctx,
			`SELECT `+agentBatchSelectColumns+`
			 FROM agent_batches_v1
			 WHERE ((state IN (?, ?) AND ready_at <= ?)
			    OR (state = ? AND lease_until <= ?))
			   AND NOT EXISTS (SELECT 1 FROM agent_actions_v1 a WHERE a.batch_id = agent_batches_v1.batch_id)
			 ORDER BY CASE WHEN state = ? THEN 1 ELSE 0 END ASC,
			          ready_at ASC, created_at ASC, batch_id ASC
			 LIMIT ?`,
			agentStateOpen, agentStateReady, nowUnix, agentStateLeased, nowUnix,
			agentStateLeased, agentReadyCandidatePage)
		if err != nil {
			return agentBatch{}, false, err
		}
		var candidates []agentBatchRow
		for rows.Next() {
			row, scanErr := scanAgentBatchRow(rows)
			if scanErr != nil {
				rows.Close()
				return agentBatch{}, false, scanErr
			}
			candidates = append(candidates, row)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return agentBatch{}, false, err
		}
		rows.Close()
		if len(candidates) == 0 {
			break
		}
		for _, candidate := range candidates {
			if !policy.allowBatch(candidate.Kind, candidate.SenderPN) {
				if err := s.expireBatchTx(ctx, tx, candidate.ID, nowUnix); err != nil {
					return agentBatch{}, false, err
				}
				continue
			}
			conv, truncated, err := s.loadConversationTx(ctx, tx, candidate)
			if err != nil {
				if errors.Is(err, errAgentBatchInvalid) {
					if err := s.expireBatchTx(ctx, tx, candidate.ID, nowUnix); err != nil {
						return agentBatch{}, false, err
					}
					continue
				}
				return agentBatch{}, false, err
			}
			wireTruncated := candidate.Truncated || truncated || conv.Truncated
			mode := effectiveAgentBatchMode(candidate.Mode,
				policy.batchMode(candidate.Kind, candidate.SenderPN, wireTruncated), wireTruncated)
			if candidate.State != agentStateLeased {
				if err := s.requeueAbandonedLeasesTx(ctx, tx, nowUnix); err != nil {
					return agentBatch{}, false, err
				}
			}
			leaseUntil := nowUnix + int64(agentProcessingLease/time.Second)
			result, err := tx.ExecContext(ctx,
				`UPDATE agent_batches_v1
				 SET state = ?, lease_until = ?, mode = ?, truncated = ?, updated_at = ?
				 WHERE batch_id = ?
				   AND ((state IN (?, ?) AND ready_at <= ?)
				        OR (state = ? AND lease_until <= ?))`,
				agentStateLeased, leaseUntil, mode, boolToInt(wireTruncated), nowUnix, candidate.ID,
				agentStateOpen, agentStateReady, nowUnix, agentStateLeased, nowUnix)
			if err != nil {
				return agentBatch{}, false, err
			}
			affected, err := result.RowsAffected()
			if err != nil {
				return agentBatch{}, false, err
			}
			if affected != 1 {
				if err := tx.Commit(); err != nil {
					return agentBatch{}, false, err
				}
				return agentBatch{}, false, nil
			}
			if err := tx.Commit(); err != nil {
				return agentBatch{}, false, err
			}
			return agentBatch{ID: candidate.ID, Mode: mode}, true, nil
		}
	}
	if err := tx.Commit(); err != nil {
		return agentBatch{}, false, err
	}
	return agentBatch{}, false, nil
}

func (s *agentStore) requeueAbandonedLeasesTx(ctx context.Context, tx *sql.Tx, nowUnix int64) error {
	backoffUntil := nowUnix + int64(agentAbandonedLeaseBackoff/time.Second)
	_, err := tx.ExecContext(ctx,
		`UPDATE agent_batches_v1
		 SET state = ?, lease_until = 0, ready_at = ?, updated_at = ?
		 WHERE state = ? AND lease_until <= ?
		   AND NOT EXISTS (SELECT 1 FROM agent_actions_v1 a WHERE a.batch_id = agent_batches_v1.batch_id)`,
		agentStateReady, backoffUntil, nowUnix, agentStateLeased, nowUnix)
	return err
}

func (s *agentStore) conversationForBatch(ctx context.Context, policy agentPolicy, batchID string) (agentConversation, error) {
	if s == nil || s.db == nil || !policy.valid || !validAgentBatchID(batchID) {
		return agentConversation{}, errAgentBatchInvalid
	}
	now := s.currentTime()
	nowUnix := now.Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return agentConversation{}, err
	}
	defer tx.Rollback()

	row, err := scanAgentBatchRow(tx.QueryRowContext(ctx,
		`SELECT `+agentBatchSelectColumns+` FROM agent_batches_v1 WHERE batch_id = ?`, batchID))
	if errors.Is(err, sql.ErrNoRows) {
		return agentConversation{}, errAgentBatchInvalid
	}
	if err != nil {
		return agentConversation{}, err
	}
	if row.State != agentStateLeased {
		return agentConversation{}, errAgentBatchInvalid
	}
	if !policy.allowBatch(row.Kind, row.SenderPN) {
		if err := s.expireBatchTx(ctx, tx, row.ID, nowUnix); err != nil {
			return agentConversation{}, err
		}
		if err := tx.Commit(); err != nil {
			return agentConversation{}, err
		}
		return agentConversation{}, errAgentBatchInvalid
	}
	conv, truncated, err := s.loadConversationTx(ctx, tx, row)
	if err != nil {
		if errors.Is(err, errAgentBatchInvalid) {
			if errExpire := s.expireBatchTx(ctx, tx, row.ID, nowUnix); errExpire != nil {
				return agentConversation{}, errExpire
			}
			if errCommit := tx.Commit(); errCommit != nil {
				return agentConversation{}, errCommit
			}
		}
		return agentConversation{}, err
	}
	if truncated || row.Truncated {
		conv.Truncated = true
	}
	wireTruncated := row.Truncated || truncated || conv.Truncated
	mode := effectiveAgentBatchMode(row.Mode,
		policy.batchMode(row.Kind, row.SenderPN, wireTruncated), wireTruncated)
	leaseUntil := nowUnix + int64(agentProcessingLease/time.Second)
	if _, err := tx.ExecContext(ctx,
		`UPDATE agent_batches_v1
		 SET state = ?, lease_until = ?, mode = ?, truncated = ?, updated_at = ?
		 WHERE batch_id = ?`,
		agentStateLeased, leaseUntil, mode, boolToInt(wireTruncated), nowUnix, row.ID); err != nil {
		return agentConversation{}, err
	}
	if err := tx.Commit(); err != nil {
		return agentConversation{}, err
	}
	return conv, nil
}

func (s *agentStore) expireBatchTx(ctx context.Context, tx *sql.Tx, batchID string, nowUnix int64) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE agent_batches_v1 SET state = ?, updated_at = ? WHERE batch_id = ?`,
		agentStateExpired, nowUnix, batchID)
	return err
}

func (s *agentStore) loadConversationTx(ctx context.Context, tx *sql.Tx, batch agentBatchRow) (agentConversation, bool, error) {
	type eventRow struct {
		messageID string
		text      string
		timestamp int64
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT message_id, text, timestamp
		 FROM agent_events_v1
		 WHERE batch_id = ? AND chat_jid = ? AND sender_jid = ?
		 ORDER BY timestamp ASC, seq ASC`,
		batch.ID, batch.ChatJID, batch.SenderJID)
	if err != nil {
		return agentConversation{}, false, err
	}
	var events []eventRow
	for rows.Next() {
		var item eventRow
		if err := rows.Scan(&item.messageID, &item.text, &item.timestamp); err != nil {
			rows.Close()
			return agentConversation{}, false, err
		}
		events = append(events, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return agentConversation{}, false, err
	}
	rows.Close()
	if len(events) == 0 {
		return agentConversation{}, false, errAgentBatchInvalid
	}

	eventMessages := make([]agentMessage, 0, len(events))
	eventIDs := make([]string, 0, len(events))
	for _, item := range events {
		var (
			content  string
			isFromMe bool
		)
		err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(content, ''), COALESCE(is_from_me, 0)
			 FROM messages WHERE id = ? AND chat_jid = ?`,
			item.messageID, batch.ChatJID).Scan(&content, &isFromMe)
		if errors.Is(err, sql.ErrNoRows) {
			return agentConversation{}, false, errAgentBatchInvalid
		}
		if err != nil {
			return agentConversation{}, false, err
		}
		if isFromMe || content != item.text || strings.TrimSpace(content) == "" ||
			content == revokedMessageContent {
			return agentConversation{}, false, errAgentBatchInvalid
		}
		eventMessages = append(eventMessages, agentMessage{
			ID: item.messageID, UnixSeconds: item.timestamp, Direction: "in", Text: content,
		})
		eventIDs = append(eventIDs, item.messageID)
	}

	if batch.Kind == agentKindGroupMention {
		conv := agentConversation{
			Messages:  eventMessages,
			NewIDs:    eventIDs,
			Truncated: batch.Truncated || len(events) > maxAgentConversationMessages,
		}
		if agentConversationNeedsTruncation(conv) {
			conv.Truncated = true
		}
		return conv, conv.Truncated, nil
	}
	if batch.Kind != agentKindDM {
		return agentConversation{}, false, errAgentBatchInvalid
	}

	var total int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE chat_jid = ?`, batch.ChatJID).Scan(&total); err != nil {
		return agentConversation{}, false, err
	}
	ctxRows, err := tx.QueryContext(ctx,
		`SELECT id, COALESCE(content, ''), timestamp, COALESCE(is_from_me, 0)
		 FROM messages WHERE chat_jid = ?
		 ORDER BY timestamp DESC, id DESC
		 LIMIT ?`,
		batch.ChatJID, maxAgentConversationMessages*2)
	if err != nil {
		return agentConversation{}, false, err
	}
	type contextRow struct {
		id       string
		content  string
		ts       any
		isFromMe int
	}
	var fetched []contextRow
	for ctxRows.Next() {
		var item contextRow
		if err := ctxRows.Scan(&item.id, &item.content, &item.ts, &item.isFromMe); err != nil {
			ctxRows.Close()
			return agentConversation{}, false, err
		}
		fetched = append(fetched, item)
	}
	if err := ctxRows.Err(); err != nil {
		ctxRows.Close()
		return agentConversation{}, false, err
	}
	ctxRows.Close()

	filtered := false
	messagesDesc := make([]agentMessage, 0, maxAgentConversationMessages)
	for _, item := range fetched {
		if len(messagesDesc) >= maxAgentConversationMessages {
			filtered = true
			break
		}
		if strings.TrimSpace(item.content) == "" || item.content == revokedMessageContent {
			filtered = true
			continue
		}
		direction := "in"
		if item.isFromMe != 0 {
			direction = "out"
		}
		messagesDesc = append(messagesDesc, agentMessage{
			ID: item.id, UnixSeconds: agentDBUnixSeconds(item.ts), Direction: direction, Text: item.content,
		})
	}
	messages := make([]agentMessage, len(messagesDesc))
	for i := range messagesDesc {
		messages[len(messagesDesc)-1-i] = messagesDesc[i]
	}
	included := make(map[string]bool, len(messages))
	for _, msg := range messages {
		included[msg.ID] = true
	}
	eventIncluded := true
	for _, id := range eventIDs {
		if !included[id] {
			eventIncluded = false
			break
		}
	}
	truncated := batch.Truncated || len(events) > maxAgentConversationMessages ||
		total > maxAgentConversationMessages || filtered || !eventIncluded
	conv := agentConversation{
		Messages:  messages,
		NewIDs:    eventIDs,
		Truncated: truncated,
	}
	if agentConversationNeedsTruncation(conv) {
		conv.Truncated = true
	}
	return conv, conv.Truncated, nil
}

func agentDBUnixSeconds(value any) int64 {
	switch typed := value.(type) {
	case time.Time:
		return typed.Unix()
	case int64:
		return typed
	case []byte:
		return agentParseTimestamp(string(typed))
	case string:
		return agentParseTimestamp(typed)
	default:
		return 0
	}
}

func agentParseTimestamp(raw string) int64 {
	trimmed := strings.TrimSpace(raw)
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			return parsed.Unix()
		}
	}
	return 0
}

func (s *agentStore) actionStatus(ctx context.Context, policy agentPolicy, batchID string) (string, error) {
	return s.agentActionStatus(ctx, policy, batchID)
}

func effectiveAgentBatchMode(stored, current string, truncated bool) string {
	if truncated || stored != agentModeAuto || current != agentModeAuto {
		return agentModeApproval
	}
	return agentModeAuto
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
