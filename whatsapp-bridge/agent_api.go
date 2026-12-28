package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxAgentRequestBodyBytes      = 64 << 10
	maxAgentTextBytes             = 4096
	maxAgentConversationMessages  = 10
	maxAgentConversationJSONBytes = 16 << 10
	agentRequestTimeout           = 10 * time.Second
)

var agentBatchIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

var (
	agentBatchModes = map[string]bool{"approval": true, "auto": true}
	agentStatuses   = map[string]bool{
		"pending": true,
		"sent":    true,
		"denied":  true,
		"expired": true,
		"unknown": true,
		"failed":  true,
	}
)

type agentBatch struct {
	ID   string
	Mode string
}

type agentMessage struct {
	ID          string
	UnixSeconds int64
	Direction   string
	Text        string
}

type agentConversation struct {
	Messages  []agentMessage
	NewIDs    []string
	Truncated bool
}

type agentBackend interface {
	NextBatch(ctx context.Context, policy agentPolicy) (agentBatch, bool, error)
	Conversation(ctx context.Context, policy agentPolicy, batchID string) (agentConversation, error)
	DraftReply(ctx context.Context, policy agentPolicy, batchID, text string) (string, error)
	SendMessage(ctx context.Context, policy agentPolicy, batchID, text string) (string, error)
	ActionStatus(ctx context.Context, policy agentPolicy, batchID string) (string, error)
}

type agentEmptyRequest struct{}

type agentBatchRequest struct {
	BatchID string `json:"batch_id"`
}

type agentTextRequest struct {
	BatchID string `json:"batch_id"`
	Text    string `json:"text"`
}

type agentInboxResponse struct {
	BatchID *string `json:"batch_id"`
	Mode    string  `json:"mode,omitempty"`
}

type agentMessageTuple [4]any

type agentConversationPayload struct {
	Messages  []agentMessageTuple `json:"messages"`
	NewIDs    []string            `json:"new_ids"`
	Truncated bool                `json:"truncated"`
}

type agentStatusPayload struct {
	Status string `json:"status"`
}

func registerAgentRoutes(mux *http.ServeMux, backend agentBackend) {
	if mux == nil {
		return
	}
	for _, tool := range []string{"get_inbox", "get_conversation", "draft_reply", "send_message", "get_action_status"} {
		tool := tool
		mux.HandleFunc("/api/agent/"+tool, func(w http.ResponseWriter, r *http.Request) {
			handleAgentRequest(w, r, backend, tool)
		})
	}
}

func handleAgentRequest(w http.ResponseWriter, r *http.Request, backend agentBackend, tool string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	policy := loadRuntimePolicy()
	if !policy.validAgentAuth(r.Header.Values("Authorization")) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "Authentication required", http.StatusUnauthorized)
		return
	}
	agentP := policy.loadAgentPolicy()
	if !agentP.valid {
		http.Error(w, "Agent access is disabled", http.StatusForbidden)
		return
	}
	if r.URL.RawQuery != "" {
		http.Error(w, "Invalid request format", http.StatusBadRequest)
		return
	}
	if backend == nil {
		writeAgentUnavailable(w, tool)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), agentRequestTimeout)
	defer cancel()

	switch tool {
	case "get_inbox":
		handleAgentGetInbox(ctx, w, r, backend, agentP)
	case "get_conversation":
		handleAgentGetConversation(ctx, w, r, backend, agentP)
	case "draft_reply":
		handleAgentTextAction(ctx, w, r, backend, agentP, "draft_reply")
	case "send_message":
		handleAgentTextAction(ctx, w, r, backend, agentP, "send_message")
	case "get_action_status":
		handleAgentActionStatus(ctx, w, r, backend, agentP)
	}
}

func writeAgentUnavailable(w http.ResponseWriter, tool string) {
	switch tool {
	case "draft_reply", "send_message", "get_action_status":
		writeAgentStatus(w, http.StatusServiceUnavailable, "unknown")
	default:
		writeAgentJSON(w, http.StatusServiceUnavailable, struct {
			Error string `json:"error"`
		}{Error: "unavailable"})
	}
}

func writeAgentJSON(w http.ResponseWriter, status int, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, "Response encoding failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeAgentStatus(w http.ResponseWriter, httpStatus int, status string) {
	if !agentStatuses[status] {
		status = "unknown"
	}
	writeAgentJSON(w, httpStatus, agentStatusPayload{Status: status})
}

func decodeAgentRequest(w http.ResponseWriter, r *http.Request, dst any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAgentRequestBodyBytes))
	if err != nil {
		var oversized *http.MaxBytesError
		if errors.As(err, &oversized) {
			http.Error(w, "Request too large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
		}
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		http.Error(w, "Invalid request format", http.StatusBadRequest)
		return false
	}
	if !agentJSONStrictObject(trimmed, dst) {
		http.Error(w, "Invalid request format", http.StatusBadRequest)
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		http.Error(w, "Invalid request format", http.StatusBadRequest)
		return false
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		http.Error(w, "Invalid request format", http.StatusBadRequest)
		return false
	}
	return true
}

func agentJSONStrictObject(raw []byte, dst any) bool {
	if !utf8.Valid(raw) || !agentJSONEscapesValid(raw) {
		return false
	}
	t := reflect.TypeOf(dst)
	if t == nil {
		return false
	}
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return false
	}
	allowed := make(map[string]bool)
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		if field.PkgPath != "" {
			continue
		}
		tag := field.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name := strings.Split(tag, ",")[0]
		if name == "" {
			name = field.Name
		}
		allowed[name] = true
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	tok, err := decoder.Token()
	if err != nil || tok != json.Delim('{') {
		return false
	}
	seen := make(map[string]bool)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		key, ok := token.(string)
		if !ok || !allowed[key] || seen[key] {
			return false
		}
		seen[key] = true
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return false
		}
	}
	tok, err = decoder.Token()
	if err != nil || tok != json.Delim('}') {
		return false
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return false
	}
	return true
}

func agentJSONEscapesValid(raw []byte) bool {
	inString := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if !inString {
			if c == '"' {
				inString = true
			}
			continue
		}
		if c == '"' {
			inString = false
			continue
		}
		if c != '\\' {
			continue
		}
		i++
		if i >= len(raw) {
			return false
		}
		if raw[i] != 'u' {
			continue
		}
		if i+4 >= len(raw) {
			return false
		}
		code, ok := parseJSONHex4(raw[i+1 : i+5])
		if !ok {
			return false
		}
		i += 4
		if code >= 0xD800 && code <= 0xDBFF {
			if i+7 > len(raw) || raw[i+1] != '\\' || raw[i+2] != 'u' {
				return false
			}
			low, ok := parseJSONHex4(raw[i+3 : i+7])
			if !ok || low < 0xDC00 || low > 0xDFFF {
				return false
			}
			i += 6
		} else if code >= 0xDC00 && code <= 0xDFFF {
			return false
		}
	}
	return true
}

func parseJSONHex4(raw []byte) (int, bool) {
	if len(raw) != 4 {
		return 0, false
	}
	value := 0
	for _, c := range raw {
		var digit int
		switch {
		case c >= '0' && c <= '9':
			digit = int(c - '0')
		case c >= 'a' && c <= 'f':
			digit = int(c-'a') + 10
		case c >= 'A' && c <= 'F':
			digit = int(c-'A') + 10
		default:
			return 0, false
		}
		value = value*16 + digit
	}
	return value, true
}

func agentJSONHasDuplicateKeys(raw []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	tok, err := decoder.Token()
	if err != nil || tok != json.Delim('{') {
		return true
	}
	seen := make(map[string]bool)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return true
		}
		key, ok := keyToken.(string)
		if !ok || seen[key] {
			return true
		}
		seen[key] = true
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return true
		}
	}
	_, err = decoder.Token()
	return err != nil
}

func validAgentBatchID(id string) bool {
	return agentBatchIDPattern.MatchString(id)
}

func validAgentText(text string) bool {
	if !utf8.ValidString(text) || strings.TrimSpace(text) == "" {
		return false
	}
	return len(text) <= maxAgentTextBytes
}

func handleAgentGetInbox(ctx context.Context, w http.ResponseWriter, r *http.Request, backend agentBackend, policy agentPolicy) {
	var req agentEmptyRequest
	if !decodeAgentRequest(w, r, &req) {
		return
	}
	batch, ok, err := backend.NextBatch(ctx, policy)
	if err != nil {
		writeAgentUnavailable(w, "get_inbox")
		return
	}
	if !ok {
		writeAgentJSON(w, http.StatusOK, agentInboxResponse{})
		return
	}
	if !validAgentBatchID(batch.ID) || !agentBatchModes[batch.Mode] {
		writeAgentUnavailable(w, "get_inbox")
		return
	}
	id := batch.ID
	writeAgentJSON(w, http.StatusOK, agentInboxResponse{BatchID: &id, Mode: batch.Mode})
}

func handleAgentGetConversation(ctx context.Context, w http.ResponseWriter, r *http.Request, backend agentBackend, policy agentPolicy) {
	var req agentBatchRequest
	if !decodeAgentRequest(w, r, &req) {
		return
	}
	if !validAgentBatchID(req.BatchID) {
		http.Error(w, "Invalid batch id", http.StatusBadRequest)
		return
	}
	conv, err := backend.Conversation(ctx, policy, req.BatchID)
	if err != nil {
		writeAgentUnavailable(w, "get_conversation")
		return
	}
	body, err := encodeAgentConversation(conv)
	if err != nil {
		writeAgentUnavailable(w, "get_conversation")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func agentConversationNeedsTruncation(conv agentConversation) bool {
	if conv.Truncated || len(conv.Messages) > maxAgentConversationMessages {
		return true
	}
	for _, msg := range conv.Messages {
		if msg.ID == "" || !utf8.ValidString(msg.ID) || !utf8.ValidString(msg.Text) ||
			(msg.Direction != "in" && msg.Direction != "out") {
			return true
		}
	}
	payload := agentConversationPayload{
		Messages:  makeAgentMessageTuples(conv.Messages),
		NewIDs:    filterAgentNewIDs(conv.NewIDs, conv.Messages),
		Truncated: false,
	}
	body, err := json.Marshal(payload)
	return err != nil || len(body) > maxAgentConversationJSONBytes
}

func encodeAgentConversation(conv agentConversation) ([]byte, error) {
	messages := make([]agentMessage, 0, len(conv.Messages))
	for _, msg := range conv.Messages {
		if msg.ID == "" || !utf8.ValidString(msg.ID) || !utf8.ValidString(msg.Text) {
			return nil, errors.New("invalid message")
		}
		if msg.Direction != "in" && msg.Direction != "out" {
			return nil, errors.New("invalid direction")
		}
		messages = append(messages, msg)
	}
	truncated := conv.Truncated
	if len(messages) > maxAgentConversationMessages {
		messages = messages[len(messages)-maxAgentConversationMessages:]
		truncated = true
	}
	newIDs := filterAgentNewIDs(conv.NewIDs, messages)
	payload := agentConversationPayload{
		Messages:  makeAgentMessageTuples(messages),
		NewIDs:    newIDs,
		Truncated: truncated,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	if len(body) <= maxAgentConversationJSONBytes {
		return body, nil
	}
	truncated = true
	for len(messages) > 1 {
		messages = messages[1:]
		payload = agentConversationPayload{
			Messages:  makeAgentMessageTuples(messages),
			NewIDs:    filterAgentNewIDs(conv.NewIDs, messages),
			Truncated: true,
		}
		body, err = json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		if len(body) <= maxAgentConversationJSONBytes {
			return body, nil
		}
	}
	if len(messages) == 1 {
		msg := messages[0]
		runes := []rune(msg.Text)
		lo, hi := 0, len(runes)
		for lo < hi {
			mid := (lo + hi + 1) / 2
			msg.Text = string(runes[:mid])
			payload = agentConversationPayload{
				Messages:  makeAgentMessageTuples([]agentMessage{msg}),
				NewIDs:    filterAgentNewIDs(conv.NewIDs, []agentMessage{msg}),
				Truncated: true,
			}
			candidate, marshalErr := json.Marshal(payload)
			if marshalErr != nil {
				return nil, marshalErr
			}
			if len(candidate) <= maxAgentConversationJSONBytes {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		msg.Text = string(runes[:lo])
		payload = agentConversationPayload{
			Messages:  makeAgentMessageTuples([]agentMessage{msg}),
			NewIDs:    filterAgentNewIDs(conv.NewIDs, []agentMessage{msg}),
			Truncated: true,
		}
		body, err = json.Marshal(payload)
		if err == nil && len(body) <= maxAgentConversationJSONBytes {
			return body, nil
		}
	}
	payload = agentConversationPayload{
		Messages:  []agentMessageTuple{},
		NewIDs:    []string{},
		Truncated: true,
	}
	return json.Marshal(payload)
}

func makeAgentMessageTuples(messages []agentMessage) []agentMessageTuple {
	out := make([]agentMessageTuple, 0, len(messages))
	for _, msg := range messages {
		out = append(out, agentMessageTuple{msg.ID, msg.UnixSeconds, msg.Direction, msg.Text})
	}
	return out
}

func filterAgentNewIDs(newIDs []string, messages []agentMessage) []string {
	included := make(map[string]bool, len(messages))
	for _, msg := range messages {
		included[msg.ID] = true
	}
	out := make([]string, 0, len(newIDs))
	seen := make(map[string]bool, len(newIDs))
	for _, id := range newIDs {
		if !included[id] || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func handleAgentTextAction(ctx context.Context, w http.ResponseWriter, r *http.Request, backend agentBackend, policy agentPolicy, tool string) {
	var req agentTextRequest
	if !decodeAgentRequest(w, r, &req) {
		return
	}
	if !validAgentBatchID(req.BatchID) {
		http.Error(w, "Invalid batch id", http.StatusBadRequest)
		return
	}
	if !validAgentText(req.Text) {
		http.Error(w, "Invalid text", http.StatusBadRequest)
		return
	}
	var (
		status string
		err    error
	)
	if tool == "draft_reply" {
		status, err = backend.DraftReply(ctx, policy, req.BatchID, req.Text)
	} else {
		status, err = backend.SendMessage(ctx, policy, req.BatchID, req.Text)
	}
	if err != nil || !agentStatuses[status] {
		writeAgentStatus(w, http.StatusServiceUnavailable, "unknown")
		return
	}
	writeAgentStatus(w, http.StatusOK, status)
}

func handleAgentActionStatus(ctx context.Context, w http.ResponseWriter, r *http.Request, backend agentBackend, policy agentPolicy) {
	var req agentBatchRequest
	if !decodeAgentRequest(w, r, &req) {
		return
	}
	if !validAgentBatchID(req.BatchID) {
		http.Error(w, "Invalid batch id", http.StatusBadRequest)
		return
	}
	status, err := backend.ActionStatus(ctx, policy, req.BatchID)
	if err != nil || !agentStatuses[status] {
		writeAgentStatus(w, http.StatusServiceUnavailable, "unknown")
		return
	}
	writeAgentStatus(w, http.StatusOK, status)
}
