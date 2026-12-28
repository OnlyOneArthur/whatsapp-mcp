package main

import (
	"context"
	"errors"
	"net/http"
	"time"
)

type realAgentBackend struct {
	messageStore *MessageStore
	approvals    *approvalQueue
	sendText     sendTextFunc
}

func newAgentBackend(messageStore *MessageStore) agentBackend {
	return &realAgentBackend{messageStore: messageStore}
}

func (b *realAgentBackend) configureRuntime(sendText sendTextFunc, approvals *approvalQueue) {
	if b == nil {
		return
	}
	if sendText != nil {
		b.sendText = sendText
	}
	if approvals != nil {
		b.approvals = approvals
		if store := b.agent(); store != nil {
			approvals.attachAgentActions(store)
		}
	}
}

func (b *realAgentBackend) agent() *agentStore {
	if b == nil || b.messageStore == nil {
		return nil
	}
	return b.messageStore.agent
}

func (b *realAgentBackend) NextBatch(ctx context.Context, policy agentPolicy) (agentBatch, bool, error) {
	store := b.agent()
	if store == nil {
		return agentBatch{}, false, errors.New("agent store is unavailable")
	}
	return store.nextReadyBatch(ctx, policy)
}

func (b *realAgentBackend) Conversation(ctx context.Context, policy agentPolicy, batchID string) (agentConversation, error) {
	store := b.agent()
	if store == nil {
		return agentConversation{}, errAgentBatchInvalid
	}
	return store.conversationForBatch(ctx, policy, batchID)
}

func (b *realAgentBackend) DraftReply(ctx context.Context, policy agentPolicy, batchID, text string) (string, error) {
	return b.requestAction(ctx, policy, batchID, text, agentActionDraftReply)
}

func (b *realAgentBackend) SendMessage(ctx context.Context, policy agentPolicy, batchID, text string) (string, error) {
	return b.requestAction(ctx, policy, batchID, text, agentActionSendMessage)
}

func (b *realAgentBackend) ActionStatus(ctx context.Context, policy agentPolicy, batchID string) (string, error) {
	store := b.agent()
	if store == nil {
		return "", errAgentBatchInvalid
	}
	return store.agentActionStatus(ctx, policy, batchID)
}

func mapAgentActionError(err error) (string, error) {
	switch {
	case err == nil:
		return "", nil
	case errors.Is(err, errAgentBatchInvalid):
		return agentActionStatusUnknown, nil
	case errors.Is(err, errAgentActionRejected), errors.Is(err, errAgentActionConflict):
		return agentActionStatusFailed, nil
	default:
		return "", err
	}
}

func (b *realAgentBackend) requestAction(ctx context.Context, policy agentPolicy,
	batchID, text, tool string) (string, error) {
	store := b.agent()
	if store == nil || !policy.valid || !validAgentBatchID(batchID) || !validAgentText(text) {
		return agentActionStatusFailed, nil
	}
	rp := loadRuntimePolicy()
	rec, created, auto, err := store.createAgentAction(ctx, policy, rp, tool, batchID, text, b.approvals != nil)
	if err != nil {
		return mapAgentActionError(err)
	}
	if !created {
		if rec.Status == agentActionStatusPending && b.approvals != nil {
			b.ensurePendingApprovalAdded(ctx, rec)
		}
		return mapAgentActionStatus(rec.Status), nil
	}
	if auto {
		return b.executeAutoAction(ctx, rec)
	}
	return b.enqueueApproval(ctx, rec)
}

func (b *realAgentBackend) approvalView(rec agentActionRecord) ApprovalView {
	return ApprovalView{
		ID:        rec.ApprovalID,
		Action:    "send_text",
		Recipient: rec.Recipient,
		Preview:   rec.Text,
		CreatedAt: time.Unix(rec.CreatedAt, 0).UTC().Format(time.RFC3339),
		ExpiresAt: time.Unix(rec.ExpiresAt, 0).UTC().Format(time.RFC3339),
	}
}

func (b *realAgentBackend) approvalExec(rec agentActionRecord) approvalExecFunc {
	return func(execCtx context.Context) approvalExecResult {
		return b.executeApprovedAction(execCtx, rec)
	}
}

func (b *realAgentBackend) ensurePendingApprovalAdded(ctx context.Context, rec agentActionRecord) {
	if b == nil || b.approvals == nil || rec.Status != agentActionStatusPending {
		return
	}
	if b.approvals.hasPending(rec.ApprovalID) {
		return
	}
	exp := time.Unix(rec.ExpiresAt, 0).UTC()
	_ = b.approvals.addPendingExact(b.approvalView(rec), exp, b.approvalExec(rec), false)
}

func (b *realAgentBackend) enqueueApproval(ctx context.Context, rec agentActionRecord) (string, error) {
	if b == nil || b.approvals == nil {
		return agentActionStatusFailed, nil
	}
	exp := time.Unix(rec.ExpiresAt, 0).UTC()
	err := b.approvals.addPendingExact(b.approvalView(rec), exp, b.approvalExec(rec), true)
	if err == nil {
		return agentActionStatusPending, nil
	}
	if errors.Is(err, errApprovalQueueFull) {
		return b.finishAction(ctx, rec, agentActionStatusFailed, "")
	}
	if errors.Is(err, errApprovalExpired) {
		return b.finishAction(ctx, rec, agentActionStatusExpired, "")
	}
	if errors.Is(err, errApprovalDuplicate) {
		return agentActionStatusPending, nil
	}
	return "", err
}

func (b *realAgentBackend) finishAction(ctx context.Context, rec agentActionRecord,
	target, messageID string) (string, error) {
	store := b.agent()
	if store == nil {
		return "", errAgentBatchInvalid
	}
	finishCtx := context.Background()
	if ctx != nil && ctx.Err() == nil {
		finishCtx = ctx
	}
	return store.finishAgentAction(finishCtx, rec, target, messageID)
}

func (b *realAgentBackend) executeAutoAction(ctx context.Context, rec agentActionRecord) (string, error) {
	store := b.agent()
	if store == nil {
		return "", errAgentBatchInvalid
	}
	rp := loadRuntimePolicy()
	policy := rp.loadAgentPolicy()
	valid, err := store.validateAgentActionExecution(ctx, rec, rp, policy, true)
	if err != nil {
		return "", err
	}
	if !valid {
		return b.finishAction(ctx, rec, agentActionStatusFailed, "")
	}
	if b.sendText == nil {
		return b.finishAction(ctx, rec, agentActionStatusFailed, "")
	}
	sendCtx, cancel := context.WithTimeout(ctx, sendRequestTimeout)
	success, _, messageID, _ := b.sendText(sendCtx, rec.Recipient, rec.Text, "", false)
	cancel()
	if success {
		return b.finishAction(ctx, rec, agentActionStatusSent, messageID)
	}
	return b.finishAction(ctx, rec, agentActionStatusUnknown, "")
}

func (b *realAgentBackend) executeApprovedAction(execCtx context.Context, rec agentActionRecord) approvalExecResult {
	store := b.agent()
	if store == nil {
		return approvalExecResult{Success: false, Message: "Agent store is unavailable", Status: http.StatusServiceUnavailable}
	}
	rp := loadRuntimePolicy()
	policy := rp.loadAgentPolicy()
	valid, err := store.validateAgentActionExecution(execCtx, rec, rp, policy, false)
	if err != nil {
		return approvalExecResult{Success: false, Message: "Agent action validation failed", Status: http.StatusServiceUnavailable}
	}
	if !valid {
		_, _ = b.finishAction(execCtx, rec, agentActionStatusFailed, "")
		return approvalExecResult{Success: false, Message: "Agent action is no longer allowed", Status: http.StatusForbidden}
	}
	if b.sendText == nil {
		_, _ = b.finishAction(execCtx, rec, agentActionStatusFailed, "")
		return approvalExecResult{Success: false, Message: "Text sending is unavailable", Status: http.StatusServiceUnavailable}
	}
	sendCtx, cancel := context.WithTimeout(execCtx, sendRequestTimeout)
	success, message, messageID, _ := b.sendText(sendCtx, rec.Recipient, rec.Text, "", false)
	cancel()
	if success {
		if _, err := b.finishAction(execCtx, rec, agentActionStatusSent, messageID); err != nil {
			return approvalExecResult{Success: false, Message: "Send outcome could not be recorded", Status: http.StatusServiceUnavailable}
		}
		if message == "" {
			message = "Message sent"
		}
		return approvalExecResult{Success: true, Message: message, MessageID: messageID, Status: http.StatusOK}
	}
	_, _ = b.finishAction(execCtx, rec, agentActionStatusUnknown, "")
	return approvalExecResult{Success: false, Message: "WhatsApp send failed; delivery may be unknown", Status: http.StatusBadGateway}
}

func (b *realAgentBackend) restorePendingApprovals(ctx context.Context) error {
	store := b.agent()
	if b == nil || store == nil || b.approvals == nil {
		return nil
	}
	if err := store.expirePendingAgentActions(ctx, store.currentTime()); err != nil {
		return err
	}
	if err := store.completeUnknownAgentActionBatches(ctx, store.currentTime()); err != nil {
		return err
	}
	records, err := store.listPendingAgentActions(ctx)
	if err != nil {
		return err
	}
	for _, rec := range records {
		if b.approvals.hasPending(rec.ApprovalID) {
			continue
		}
		exp := time.Unix(rec.ExpiresAt, 0).UTC()
		if err := b.approvals.addPendingExact(b.approvalView(rec), exp, b.approvalExec(rec), false); err != nil {
			if errors.Is(err, errApprovalDuplicate) {
				continue
			}
			if errors.Is(err, errApprovalExpired) {
				_, _ = b.finishAction(ctx, rec, agentActionStatusExpired, "")
				continue
			}
			if errors.Is(err, errApprovalQueueFull) {
				continue
			}
			return err
		}
	}
	return nil
}
