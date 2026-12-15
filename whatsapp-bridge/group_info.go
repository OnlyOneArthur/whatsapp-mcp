package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

// Group info is a live read, not a cache lookup: the pinned SDK sends a group
// IQ in namespace w:g2 and may persist LID mappings and redacted phone names.
// It therefore needs an independent opt-in plus the shared recipient allowlist.
const (
	maxGroupParticipants = 100
	maxGroupNameRunes    = 256
	maxGroupTopicRunes   = 2048
)

var errGroupInfoDisabled = errors.New("group info is disabled")

// groupInfoFunc is the only SDK surface the route needs, so tests can supply a
// fake transport and prove that a disabled bridge makes zero network calls.
type groupInfoFunc func(context.Context, types.JID) (*types.GroupInfo, error)

type groupInfoService struct {
	lookup groupInfoFunc
	logger *slog.Logger
}

type groupInfoPolicy struct {
	enabled bool
	allowed map[string]bool
}

func loadGroupInfoPolicy() groupInfoPolicy {
	policy := groupInfoPolicy{
		enabled: os.Getenv("WHATSAPP_MCP_ENABLE_GROUP_INFO") == "1",
		allowed: make(map[string]bool),
	}
	for _, entry := range strings.Split(os.Getenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS"), ",") {
		if jid := strings.TrimSpace(entry); jid != "" {
			policy.allowed[jid] = true
		}
	}
	return policy
}

func (p groupInfoPolicy) authorize(chatJID string) error {
	if !p.enabled {
		return errGroupInfoDisabled
	}
	if !p.allowed[chatJID] {
		return errors.New("recipient is not allowed")
	}
	return nil
}

// groupInfoServiceFor wires the route to the SDK. A nil client is valid for
// tests that never reach the transport; production passes a connected client.
func groupInfoServiceFor(client *whatsmeow.Client, logger *slog.Logger) *groupInfoService {
	service := &groupInfoService{logger: logger}
	if client != nil {
		service.lookup = client.GetGroupInfo
	}
	return service
}

type GroupInfoRequest struct {
	ChatJID string `json:"chat_jid"`
}

type GroupInfoParticipant struct {
	JID          string `json:"jid"`
	IsAdmin      bool   `json:"is_admin"`
	IsSuperAdmin bool   `json:"is_super_admin"`
}

type GroupInfoView struct {
	JID              string                 `json:"jid"`
	Name             string                 `json:"name"`
	Topic            string                 `json:"topic"`
	OwnerJID         string                 `json:"owner_jid"`
	CreatedAt        string                 `json:"created_at"`
	ParticipantCount int                    `json:"participant_count"`
	Participants     []GroupInfoParticipant `json:"participants"`
	Truncated        bool                   `json:"truncated"`
}

type GroupInfoResponse struct {
	Success bool           `json:"success"`
	Message string         `json:"message"`
	Group   *GroupInfoView `json:"group,omitempty"`
}

func canonicalGroupJID(raw string) (types.JID, error) {
	if !textRecipientJID.MatchString(raw) || !strings.HasSuffix(raw, "@g.us") {
		return types.JID{}, errors.New("invalid group JID")
	}
	jid, err := types.ParseJID(raw)
	if err != nil || jid.Server != types.GroupServer || jid.String() != raw {
		return types.JID{}, errors.New("invalid group JID")
	}
	return jid, nil
}

func canonicalContactJID(primary, fallback types.JID) string {
	if primary.User != "" {
		return primary.ToNonAD().String()
	}
	if fallback.User != "" {
		return fallback.ToNonAD().String()
	}
	return ""
}

// capGroupText bounds metadata by runes so a hostile or corrupt group node
// cannot inflate the response. Invalid UTF-8 is replaced before counting.
func capGroupText(value string, limit int) string {
	value = strings.ToValidUTF8(value, "\uFFFD")
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	count := 0
	for position := range value {
		if count == limit {
			return value[:position]
		}
		count++
	}
	return value
}

func buildGroupInfoView(group *types.GroupInfo) *GroupInfoView {
	if group == nil {
		return nil
	}
	view := &GroupInfoView{
		JID:       group.JID.ToNonAD().String(),
		Name:      capGroupText(group.Name, maxGroupNameRunes),
		Topic:     capGroupText(group.Topic, maxGroupTopicRunes),
		OwnerJID:  canonicalContactJID(group.OwnerPN, group.OwnerJID),
		CreatedAt: "",
	}
	if !group.GroupCreated.IsZero() {
		view.CreatedAt = group.GroupCreated.UTC().Format(time.RFC3339)
	}

	total := len(group.Participants)
	sorted := make([]GroupInfoParticipant, 0, total)
	dropped := 0
	for _, participant := range group.Participants {
		jid := canonicalContactJID(participant.PhoneNumber, participant.JID)
		if jid == "" {
			jid = canonicalContactJID(participant.LID, types.JID{})
		}
		if jid == "" {
			dropped++
			continue
		}
		sorted = append(sorted, GroupInfoParticipant{
			JID:          jid,
			IsAdmin:      participant.IsAdmin,
			IsSuperAdmin: participant.IsSuperAdmin,
		})
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].JID < sorted[j].JID })
	view.ParticipantCount = total
	if group.ParticipantCount > total {
		view.ParticipantCount = group.ParticipantCount
	}
	if len(sorted) > maxGroupParticipants {
		sorted = sorted[:maxGroupParticipants]
		view.Truncated = true
	}
	if dropped > 0 {
		view.Truncated = true
	}
	view.Participants = sorted
	return view
}

func writeGroupInfoJSON(w http.ResponseWriter, status int, response GroupInfoResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = jsonEncode(w, response)
}

// jsonEncode is a tiny seam so the handler stays testable without repeating the
// encoder and its ignored-error policy at every call site.
func jsonEncode(w http.ResponseWriter, value any) error {
	return json.NewEncoder(w).Encode(value)
}

func groupInfoFailureResponse(w http.ResponseWriter, status int, message string) {
	writeGroupInfoJSON(w, status, GroupInfoResponse{Success: false, Message: message})
}

func (s *groupInfoService) handle(w http.ResponseWriter, r *http.Request) {
	policy := loadGroupInfoPolicy()
	if s == nil || s.lookup == nil {
		groupInfoFailureResponse(w, http.StatusForbidden, "Group info is disabled")
		return
	}
	if !policy.enabled {
		groupInfoFailureResponse(w, http.StatusForbidden, "Group info is disabled")
		return
	}

	var req GroupInfoRequest
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		var oversized *http.MaxBytesError
		if errors.As(err, &oversized) {
			groupInfoFailureResponse(w, http.StatusRequestEntityTooLarge, "Request too large")
		} else {
			groupInfoFailureResponse(w, http.StatusBadRequest, "Invalid request format")
		}
		return
	}
	if err := policy.authorize(req.ChatJID); err != nil {
		groupInfoFailureResponse(w, http.StatusForbidden, "Recipient is not allowed")
		return
	}
	chat, err := canonicalGroupJID(req.ChatJID)
	if err != nil {
		groupInfoFailureResponse(w, http.StatusBadRequest, "Invalid group JID")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	group, err := s.lookup(ctx, chat)
	if err != nil {
		emitGroupInfoFailure(s.logger, err)
		groupInfoFailureResponse(w, http.StatusBadGateway, "Group info lookup failed")
		return
	}
	view := buildGroupInfoView(group)
	if view == nil {
		emitGroupInfoFailure(s.logger, fmt.Errorf("empty group info"))
		groupInfoFailureResponse(w, http.StatusBadGateway, "Group info lookup failed")
		return
	}
	writeGroupInfoJSON(w, http.StatusOK, GroupInfoResponse{
		Success: true,
		Message: "Group info retrieved",
		Group:   view,
	})
}
