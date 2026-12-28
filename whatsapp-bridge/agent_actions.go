package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	agentActionsTable = "agent_actions_v1"

	agentActionDraftReply  = "draft_reply"
	agentActionSendMessage = "send_message"

	agentActionStatusPending  = "pending"
	agentActionStatusUnknown  = "unknown"
	agentActionStatusSent     = "sent"
	agentActionStatusDenied   = "denied"
	agentActionStatusExpired  = "expired"
	agentActionStatusFailed   = "failed"
	agentActionStatusConflict = "conflict"
)

var (
	errAgentActionRejected   = errors.New("agent action is not allowed")
	errAgentActionConflict   = errors.New("agent action is immutable")
	errAgentActionNotFound   = errors.New("agent action is not available")
	agentNumericDMJIDPattern = regexp.MustCompile(`^[0-9]+@s\.whatsapp\.net$`)
)

const agentActionSelectColumns = `batch_id, action, approval_id, recipient, text, status,
	original_mode, source_digest, expires_at, created_at, updated_at, message_id`

type agentActionRecord struct {
	BatchID      string
	Action       string
	ApprovalID   string
	Recipient    string
	Text         string
	Status       string
	OriginalMode string
	SourceDigest string
	ExpiresAt    int64
	CreatedAt    int64
	UpdatedAt    int64
	MessageID    string
}

func scanAgentActionRow(scanner agentRowScanner) (agentActionRecord, error) {
	var rec agentActionRecord
	err := scanner.Scan(&rec.BatchID, &rec.Action, &rec.ApprovalID, &rec.Recipient, &rec.Text,
		&rec.Status, &rec.OriginalMode, &rec.SourceDigest, &rec.ExpiresAt, &rec.CreatedAt,
		&rec.UpdatedAt, &rec.MessageID)
	return rec, err
}

func mapAgentActionStatus(status string) string {
	switch status {
	case agentActionStatusPending, agentActionStatusSent, agentActionStatusDenied,
		agentActionStatusExpired, agentActionStatusUnknown, agentActionStatusFailed:
		return status
	default:
		return agentActionStatusUnknown
	}
}

func validAgentActionRecipient(kind, chatJID, senderPN string) bool {
	switch kind {
	case agentKindDM:
		return agentNumericDMJIDPattern.MatchString(chatJID) && (senderPN == "" || senderPN == chatJID)
	case agentKindGroupMention:
		return textRecipientJID.MatchString(chatJID) && strings.HasSuffix(chatJID, "@g.us")
	default:
		return false
	}
}

func writeAgentDigestString(h interface{ Write([]byte) (int, error) }, value string) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	_, _ = h.Write(length[:])
	_, _ = h.Write([]byte(value))
}

func agentSourceDigest(batch agentBatchRow, conv agentConversation) string {
	h := sha256.New()
	for _, value := range []string{
		batch.ID, batch.ChatJID, batch.SenderJID, batch.SenderPN, batch.Kind,
	} {
		writeAgentDigestString(h, value)
	}
	var count [8]byte
	binary.BigEndian.PutUint64(count[:], uint64(len(conv.Messages)))
	_, _ = h.Write(count[:])
	for _, msg := range conv.Messages {
		writeAgentDigestString(h, msg.ID)
		writeAgentDigestString(h, strconv.FormatInt(msg.UnixSeconds, 10))
		writeAgentDigestString(h, msg.Direction)
		writeAgentDigestString(h, msg.Text)
	}
	binary.BigEndian.PutUint64(count[:], uint64(len(conv.NewIDs)))
	_, _ = h.Write(count[:])
	for _, id := range conv.NewIDs {
		writeAgentDigestString(h, id)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s *agentStore) getAgentAction(ctx context.Context, batchID string) (agentActionRecord, error) {
	if s == nil || s.db == nil || !validAgentBatchID(batchID) {
		return agentActionRecord{}, errAgentBatchInvalid
	}
	rec, err := scanAgentActionRow(s.db.QueryRowContext(ctx,
		`SELECT `+agentActionSelectColumns+` FROM agent_actions_v1 WHERE batch_id = ?`, batchID))
	if errors.Is(err, sql.ErrNoRows) {
		return agentActionRecord{}, errAgentActionNotFound
	}
	return rec, err
}

func (s *agentStore) createAgentAction(ctx context.Context, policy agentPolicy, rp runtimePolicy,
	tool, batchID, text string, queueAvailable bool) (agentActionRecord, bool, bool, error) {
	for attempt := range 2 {
		rec, created, auto, err := s.createAgentActionOnce(ctx, policy, rp, tool, batchID, text, queueAvailable)
		if err == nil {
			return rec, created, auto, nil
		}
		message := err.Error()
		if strings.Contains(message, "UNIQUE constraint failed: agent_actions_v1") ||
			strings.Contains(message, "database is locked") || strings.Contains(message, "SQLITE_BUSY") {
			existing, getErr := s.getAgentAction(ctx, batchID)
			if getErr == nil {
				if existing.Action != tool || existing.Text != text {
					return agentActionRecord{}, false, false, errAgentActionConflict
				}
				return existing, false, false, nil
			}
			if !errors.Is(getErr, errAgentActionNotFound) && !errors.Is(getErr, errAgentBatchInvalid) {
				return agentActionRecord{}, false, false, getErr
			}
			if attempt == 0 {
				time.Sleep(5 * time.Millisecond)
				continue
			}
		}
		return agentActionRecord{}, false, false, err
	}
	return agentActionRecord{}, false, false, errAgentActionRejected
}

func (s *agentStore) createAgentActionOnce(ctx context.Context, policy agentPolicy, rp runtimePolicy,
	tool, batchID, text string, queueAvailable bool) (agentActionRecord, bool, bool, error) {
	if s == nil || s.db == nil || !validAgentBatchID(batchID) || !validAgentText(text) ||
		(tool != agentActionDraftReply && tool != agentActionSendMessage) {
		return agentActionRecord{}, false, false, errAgentActionRejected
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return agentActionRecord{}, false, false, err
	}
	defer tx.Rollback()

	batch, err := scanAgentBatchRow(tx.QueryRowContext(ctx,
		`SELECT `+agentBatchSelectColumns+` FROM agent_batches_v1 WHERE batch_id = ?`, batchID))
	if errors.Is(err, sql.ErrNoRows) {
		return agentActionRecord{}, false, false, errAgentBatchInvalid
	}
	if err != nil {
		return agentActionRecord{}, false, false, err
	}

	existing, err := scanAgentActionRow(tx.QueryRowContext(ctx,
		`SELECT `+agentActionSelectColumns+` FROM agent_actions_v1 WHERE batch_id = ?`, batchID))
	if err == nil {
		if existing.Action != tool || existing.Text != text || existing.Recipient != batch.ChatJID {
			return agentActionRecord{}, false, false, errAgentActionConflict
		}
		if err := tx.Commit(); err != nil {
			return agentActionRecord{}, false, false, err
		}
		return existing, false, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return agentActionRecord{}, false, false, err
	}

	now := s.currentTime()
	nowUnix := now.Unix()
	if batch.State != agentStateLeased || batch.LeaseUntil <= nowUnix {
		return agentActionRecord{}, false, false, errAgentActionRejected
	}
	if !policy.valid || !policy.allowBatch(batch.Kind, batch.SenderPN) ||
		!validAgentActionRecipient(batch.Kind, batch.ChatJID, batch.SenderPN) {
		return agentActionRecord{}, false, false, errAgentActionRejected
	}
	conv, truncated, err := s.loadConversationTx(ctx, tx, batch)
	if err != nil {
		if errors.Is(err, errAgentBatchInvalid) {
			return agentActionRecord{}, false, false, errAgentActionRejected
		}
		return agentActionRecord{}, false, false, err
	}
	truncated = batch.Truncated || truncated || conv.Truncated ||
		agentConversationNeedsTruncation(conv)
	digest := agentSourceDigest(batch, conv)
	originalMode := batch.Mode
	if originalMode != agentModeAuto && originalMode != agentModeApproval {
		return agentActionRecord{}, false, false, errAgentActionRejected
	}

	textSendEnabled := rp.capabilityEnabled("WHATSAPP_MCP_ENABLE_TEXT_SEND")
	auto := tool == agentActionSendMessage &&
		originalMode == agentModeAuto &&
		policy.autoFor(batch.SenderPN) &&
		policy.batchMode(batch.Kind, batch.SenderPN, truncated) == agentModeAuto &&
		batch.Kind == agentKindDM &&
		batch.SenderPN != "" && batch.ChatJID == batch.SenderPN &&
		!truncated && !conv.Truncated && !agentConversationNeedsTruncation(conv) &&
		textSendEnabled && rp.recipientAllowed(batch.ChatJID)
	if !auto {
		if !textSendEnabled || !rp.approvalQueueEnabled() || !queueAvailable {
			return agentActionRecord{}, false, false, errAgentActionRejected
		}
	}

	approvalID, err := newApprovalID()
	if err != nil {
		return agentActionRecord{}, false, false, err
	}
	status := agentActionStatusPending
	if auto {
		// Claiming before any network call is durable in the same transaction: a
		// crash after this commit leaves unknown and can never be retried.
		status = agentActionStatusUnknown
	}
	expiresAt := nowUnix + int64(approvalTTL/time.Second)
	rec := agentActionRecord{
		BatchID: batchID, Action: tool, ApprovalID: approvalID,
		Recipient: batch.ChatJID, Text: text, Status: status,
		OriginalMode: originalMode, SourceDigest: digest,
		ExpiresAt: expiresAt, CreatedAt: nowUnix, UpdatedAt: nowUnix,
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO agent_actions_v1
		 (batch_id, action, approval_id, recipient, text, status, original_mode,
		  source_digest, expires_at, created_at, updated_at, message_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '')`,
		rec.BatchID, rec.Action, rec.ApprovalID, rec.Recipient, rec.Text, rec.Status,
		rec.OriginalMode, rec.SourceDigest, rec.ExpiresAt, rec.CreatedAt, rec.UpdatedAt); err != nil {
		return agentActionRecord{}, false, false, err
	}
	if err := tx.Commit(); err != nil {
		return agentActionRecord{}, false, false, err
	}
	return rec, true, auto, nil
}

func (s *agentStore) agentActionStatus(ctx context.Context, policy agentPolicy, batchID string) (string, error) {
	if s == nil || s.db == nil || !policy.valid || !validAgentBatchID(batchID) {
		return "", errAgentBatchInvalid
	}
	rec, err := s.getAgentAction(ctx, batchID)
	if errors.Is(err, errAgentActionNotFound) {
		var one int
		batchErr := s.db.QueryRowContext(ctx,
			`SELECT 1 FROM agent_batches_v1 WHERE batch_id = ?`, batchID).Scan(&one)
		if errors.Is(batchErr, sql.ErrNoRows) {
			return agentActionStatusUnknown, nil
		}
		if batchErr != nil {
			return "", batchErr
		}
		return agentActionStatusFailed, nil
	}
	if err != nil {
		return "", err
	}
	if rec.Status == agentActionStatusPending && rec.ExpiresAt <= s.currentTime().Unix() {
		if err := s.expireAgentApproval(rec.ApprovalID, s.currentTime()); err != nil {
			return "", err
		}
		updated, getErr := s.getAgentAction(ctx, batchID)
		if getErr != nil {
			return "", getErr
		}
		rec = updated
	}
	return mapAgentActionStatus(rec.Status), nil
}

func (s *agentStore) claimAgentApproval(id string, at time.Time) (bool, bool, error) {
	if s == nil || s.db == nil || !approvalIDPattern.MatchString(id) {
		return false, false, nil
	}
	ctx := context.Background()
	nowUnix := at.UTC().Unix()
	if storeNow := s.currentTime().Unix(); storeNow > nowUnix {
		nowUnix = storeNow
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, false, err
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx,
		`UPDATE agent_actions_v1 SET status = ?, updated_at = ?
		 WHERE approval_id = ? AND status = ? AND expires_at > ?`,
		agentActionStatusUnknown, nowUnix, id, agentActionStatusPending, nowUnix)
	if err != nil {
		return false, false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, false, err
	}
	if affected == 1 {
		if err := tx.Commit(); err != nil {
			return false, false, err
		}
		return true, true, nil
	}

	rec, err := scanAgentActionRow(tx.QueryRowContext(ctx,
		`SELECT `+agentActionSelectColumns+` FROM agent_actions_v1 WHERE approval_id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		if err := tx.Commit(); err != nil {
			return false, false, err
		}
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if rec.Status == agentActionStatusPending && rec.ExpiresAt <= nowUnix {
		if _, err := tx.ExecContext(ctx,
			`UPDATE agent_actions_v1 SET status = ?, updated_at = ? WHERE batch_id = ? AND status = ?`,
			agentActionStatusExpired, nowUnix, rec.BatchID, agentActionStatusPending); err != nil {
			return false, false, err
		}
		if err := s.completeBatchTx(ctx, tx, rec.BatchID, nowUnix); err != nil {
			return false, false, err
		}
		if err := tx.Commit(); err != nil {
			return false, false, err
		}
		return true, false, nil
	}
	if err := tx.Commit(); err != nil {
		return false, false, err
	}
	return true, false, nil
}

func (s *agentStore) expireAgentApproval(id string, at time.Time) error {
	if s == nil || s.db == nil || !approvalIDPattern.MatchString(id) {
		return nil
	}
	return s.finishAgentActionByApprovalID(id, agentActionStatusExpired, at.UTC().Unix())
}

func (s *agentStore) denyAgentApproval(id string, at time.Time) error {
	if s == nil || s.db == nil || !approvalIDPattern.MatchString(id) {
		return nil
	}
	return s.finishAgentActionByApprovalID(id, agentActionStatusDenied, at.UTC().Unix())
}

func (s *agentStore) finishAgentActionByApprovalID(id, target string, nowUnix int64) error {
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rec, err := scanAgentActionRow(tx.QueryRowContext(ctx,
		`SELECT `+agentActionSelectColumns+` FROM agent_actions_v1 WHERE approval_id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var result sql.Result
	switch target {
	case agentActionStatusExpired:
		result, err = tx.ExecContext(ctx,
			`UPDATE agent_actions_v1 SET status = ?, updated_at = ?
			 WHERE batch_id = ? AND status = ? AND expires_at <= ?`,
			target, nowUnix, rec.BatchID, agentActionStatusPending, nowUnix)
	case agentActionStatusDenied:
		result, err = tx.ExecContext(ctx,
			`UPDATE agent_actions_v1 SET status = ?, updated_at = ?
			 WHERE batch_id = ? AND status IN (?, ?)`,
			target, nowUnix, rec.BatchID, agentActionStatusPending, agentActionStatusUnknown)
	default:
		return errAgentActionRejected
	}
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 1 {
		if err := s.completeBatchTx(ctx, tx, rec.BatchID, nowUnix); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *agentStore) expirePendingAgentActions(ctx context.Context, now time.Time) error {
	if s == nil || s.db == nil {
		return nil
	}
	nowUnix := now.UTC().Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx,
		`SELECT approval_id, batch_id FROM agent_actions_v1
		 WHERE status = ? AND expires_at <= ?`, agentActionStatusPending, nowUnix)
	if err != nil {
		return err
	}
	type expiredRow struct {
		approvalID string
		batchID    string
	}
	var expired []expiredRow
	for rows.Next() {
		var item expiredRow
		if err := rows.Scan(&item.approvalID, &item.batchID); err != nil {
			rows.Close()
			return err
		}
		expired = append(expired, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, item := range expired {
		result, err := tx.ExecContext(ctx,
			`UPDATE agent_actions_v1 SET status = ?, updated_at = ?
			 WHERE approval_id = ? AND status = ?`,
			agentActionStatusExpired, nowUnix, item.approvalID, agentActionStatusPending)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 1 {
			if err := s.completeBatchTx(ctx, tx, item.batchID, nowUnix); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (s *agentStore) completeUnknownAgentActionBatches(ctx context.Context, now time.Time) error {
	if s == nil || s.db == nil {
		return nil
	}
	nowUnix := now.UTC().Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx,
		`SELECT DISTINCT b.batch_id FROM agent_actions_v1 a
		 JOIN agent_batches_v1 b ON b.batch_id = a.batch_id
		 WHERE a.status = ? AND b.state IN (?, ?, ?)`,
		agentActionStatusUnknown, agentStateOpen, agentStateReady, agentStateLeased)
	if err != nil {
		return err
	}
	var batchIDs []string
	for rows.Next() {
		var batchID string
		if err := rows.Scan(&batchID); err != nil {
			rows.Close()
			return err
		}
		batchIDs = append(batchIDs, batchID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, batchID := range batchIDs {
		if err := s.completeBatchTx(ctx, tx, batchID, nowUnix); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *agentStore) listPendingAgentActions(ctx context.Context) ([]agentActionRecord, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+agentActionSelectColumns+` FROM agent_actions_v1
		 WHERE status = ? ORDER BY created_at ASC, batch_id ASC`, agentActionStatusPending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var records []agentActionRecord
	for rows.Next() {
		rec, err := scanAgentActionRow(rows)
		if err != nil {
			return nil, err
		}
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return records, nil
}

func (s *agentStore) validateAgentActionExecution(ctx context.Context, rec agentActionRecord,
	rp runtimePolicy, policy agentPolicy, auto bool) (bool, error) {
	if s == nil || s.db == nil || !validAgentBatchID(rec.BatchID) || !validAgentText(rec.Text) {
		return false, errAgentBatchInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	current, err := scanAgentActionRow(tx.QueryRowContext(ctx,
		`SELECT `+agentActionSelectColumns+` FROM agent_actions_v1 WHERE batch_id = ?`, rec.BatchID))
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if current.ApprovalID != rec.ApprovalID || current.Action != rec.Action ||
		current.Recipient != rec.Recipient || current.Text != rec.Text ||
		current.SourceDigest != rec.SourceDigest || current.Status != agentActionStatusUnknown {
		return false, nil
	}
	batch, err := scanAgentBatchRow(tx.QueryRowContext(ctx,
		`SELECT `+agentBatchSelectColumns+` FROM agent_batches_v1 WHERE batch_id = ?`, rec.BatchID))
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if batch.ChatJID != rec.Recipient || batch.State != agentStateLeased || !policy.valid ||
		!rp.capabilityEnabled("WHATSAPP_MCP_ENABLE_TEXT_SEND") ||
		!policy.allowBatch(batch.Kind, batch.SenderPN) ||
		!validAgentActionRecipient(batch.Kind, batch.ChatJID, batch.SenderPN) {
		return false, nil
	}
	conv, truncated, err := s.loadConversationTx(ctx, tx, batch)
	if err != nil {
		if errors.Is(err, errAgentBatchInvalid) {
			return false, nil
		}
		return false, err
	}
	if agentSourceDigest(batch, conv) != rec.SourceDigest {
		return false, nil
	}
	if auto {
		wireTruncated := batch.Truncated || truncated || conv.Truncated ||
			agentConversationNeedsTruncation(conv)
		if rec.OriginalMode != agentModeAuto || batch.Mode != agentModeAuto || batch.Kind != agentKindDM ||
			batch.SenderPN == "" || batch.ChatJID != batch.SenderPN ||
			!policy.autoFor(batch.SenderPN) || !rp.recipientAllowed(batch.ChatJID) ||
			wireTruncated || policy.batchMode(batch.Kind, batch.SenderPN, wireTruncated) != agentModeAuto {
			return false, nil
		}
	} else if !rp.approvalQueueEnabled() {
		return false, nil
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *agentStore) completeBatch(ctx context.Context, batchID string) error {
	if s == nil || s.db == nil || !validAgentBatchID(batchID) {
		return errAgentBatchInvalid
	}
	nowUnix := s.currentTime().Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.completeBatchTx(ctx, tx, batchID, nowUnix); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *agentStore) completeBatchTx(ctx context.Context, tx *sql.Tx, batchID string, nowUnix int64) error {
	var chatJID, senderJID, state string
	err := tx.QueryRowContext(ctx,
		`SELECT chat_jid, sender_jid, state FROM agent_batches_v1 WHERE batch_id = ?`, batchID).
		Scan(&chatJID, &senderJID, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return errAgentBatchInvalid
	}
	if err != nil {
		return err
	}
	if state == agentStateDone || state == agentStateExpired {
		return nil
	}
	cooldownUntil := nowUnix + int64(agentCooldownPeriod/time.Second)
	result, err := tx.ExecContext(ctx,
		`UPDATE agent_batches_v1
		 SET state = ?, cooldown_until = CASE WHEN cooldown_until < ? THEN ? ELSE cooldown_until END,
		     updated_at = ?
		 WHERE batch_id = ? AND state IN (?, ?, ?)`,
		agentStateDone, cooldownUntil, cooldownUntil, nowUnix, batchID,
		agentStateOpen, agentStateReady, agentStateLeased)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return errAgentBatchInvalid
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE agent_batches_v1
		 SET ready_at = CASE WHEN ready_at < ? THEN ? ELSE ready_at END, updated_at = ?
		 WHERE chat_jid = ? AND sender_jid = ? AND state = ?`,
		cooldownUntil, cooldownUntil, nowUnix, chatJID, senderJID, agentStateOpen); err != nil {
		return err
	}
	return nil
}

func (s *agentStore) finishAgentAction(ctx context.Context, rec agentActionRecord,
	target, messageID string) (string, error) {
	if s == nil || s.db == nil || !validAgentBatchID(rec.BatchID) {
		return "", errAgentBatchInvalid
	}
	nowUnix := s.currentTime().Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	current, err := scanAgentActionRow(tx.QueryRowContext(ctx,
		`SELECT `+agentActionSelectColumns+` FROM agent_actions_v1 WHERE batch_id = ?`, rec.BatchID))
	if errors.Is(err, sql.ErrNoRows) {
		return "", errAgentActionNotFound
	}
	if err != nil {
		return "", err
	}
	if current.ApprovalID != rec.ApprovalID || current.Action != rec.Action ||
		current.Recipient != rec.Recipient || current.Text != rec.Text ||
		current.SourceDigest != rec.SourceDigest {
		return "", errAgentActionConflict
	}
	var result sql.Result
	switch target {
	case agentActionStatusSent, agentActionStatusUnknown:
		result, err = tx.ExecContext(ctx,
			`UPDATE agent_actions_v1
			 SET status = ?, message_id = CASE WHEN ? <> '' THEN ? ELSE message_id END, updated_at = ?
			 WHERE batch_id = ? AND status = ?`,
			target, messageID, messageID, nowUnix, rec.BatchID, agentActionStatusUnknown)
	case agentActionStatusFailed:
		result, err = tx.ExecContext(ctx,
			`UPDATE agent_actions_v1
			 SET status = ?, message_id = CASE WHEN ? <> '' THEN ? ELSE message_id END, updated_at = ?
			 WHERE batch_id = ? AND status IN (?, ?)`,
			target, messageID, messageID, nowUnix, rec.BatchID,
			agentActionStatusPending, agentActionStatusUnknown)
	case agentActionStatusDenied:
		result, err = tx.ExecContext(ctx,
			`UPDATE agent_actions_v1 SET status = ?, updated_at = ?
			 WHERE batch_id = ? AND status IN (?, ?)`,
			target, nowUnix, rec.BatchID, agentActionStatusPending, agentActionStatusUnknown)
	case agentActionStatusExpired:
		result, err = tx.ExecContext(ctx,
			`UPDATE agent_actions_v1 SET status = ?, updated_at = ?
			 WHERE batch_id = ? AND status = ?`,
			target, nowUnix, rec.BatchID, agentActionStatusPending)
	default:
		return "", errAgentActionRejected
	}
	if err != nil {
		return "", err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return "", err
	}
	if affected == 0 {
		if err := tx.Commit(); err != nil {
			return "", err
		}
		return mapAgentActionStatus(current.Status), nil
	}
	if err := s.completeBatchTx(ctx, tx, rec.BatchID, nowUnix); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return mapAgentActionStatus(target), nil
}
