package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync"
	"time"
)

const (
	maxIdempotencyKeys   = 1024
	idempotencyRetention = 10 * time.Minute
)

var idempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)

type idempotencyState int

const (
	idempotencyProceed idempotencyState = iota
	idempotencyReplay
	idempotencyConflict
	idempotencyInProgress
	idempotencyFull
	idempotencyUnknownDelivery
)

type idempotentResponse struct {
	status int
	header http.Header
	body   []byte
}

type idempotencyEntry struct {
	digest    [32]byte
	keyHash   [32]byte
	journaled bool
	active    bool
	response  idempotentResponse
	expiresAt time.Time
}

type idempotencyBeginResult struct {
	state    idempotencyState
	entry    *idempotencyEntry
	response idempotentResponse
}

type idempotencyStore struct {
	mu        sync.Mutex
	entries   map[string]*idempotencyEntry
	max       int
	retention time.Duration
	now       func() time.Time
	db        *sql.DB
}

func newIdempotencyStore() *idempotencyStore {
	return &idempotencyStore{
		entries:   make(map[string]*idempotencyEntry),
		max:       maxIdempotencyKeys,
		retention: idempotencyRetention,
		now:       time.Now,
	}
}

func (s *idempotencyStore) pruneLocked(now time.Time) {
	for key, entry := range s.entries {
		if !entry.active && !now.Before(entry.expiresAt) {
			delete(s.entries, key)
		}
	}
}

func (s *idempotencyStore) begin(key string, digest [32]byte) idempotencyBeginResult {
	return s.beginContext(context.Background(), key, digest)
}

func (s *idempotencyStore) beginContext(ctx context.Context, key string, digest [32]byte) idempotencyBeginResult {
	keyHash := hashIdempotencyKey(key)
	s.mu.Lock()
	now := s.now()
	s.pruneLocked(now)
	if entry, ok := s.entries[key]; ok {
		if entry.digest != digest {
			s.mu.Unlock()
			return idempotencyBeginResult{state: idempotencyConflict}
		}
		if entry.active {
			s.mu.Unlock()
			return idempotencyBeginResult{state: idempotencyInProgress}
		}
		response := entry.response
		s.mu.Unlock()
		return idempotencyBeginResult{state: idempotencyReplay, response: response}
	}
	if len(s.entries) >= s.max {
		s.mu.Unlock()
		return idempotencyBeginResult{state: idempotencyFull}
	}
	entry := &idempotencyEntry{
		digest:    digest,
		keyHash:   keyHash,
		journaled: s.db != nil,
		active:    true,
	}
	s.entries[key] = entry
	s.mu.Unlock()

	reservation, err := s.reserveActionJournal(ctx, keyHash, digest)
	if err != nil {
		s.removePlaceholder(key, entry)
		return idempotencyBeginResult{state: idempotencyUnknownDelivery}
	}
	switch reservation.state {
	case idempotencyProceed:
		return idempotencyBeginResult{state: idempotencyProceed, entry: entry}
	case idempotencyReplay:
		s.removePlaceholder(key, entry)
		return idempotencyBeginResult{state: idempotencyReplay, response: reservation.response}
	default:
		s.removePlaceholder(key, entry)
		return idempotencyBeginResult{state: reservation.state}
	}
}

func (s *idempotencyStore) removePlaceholder(key string, entry *idempotencyEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if current, ok := s.entries[key]; ok && current == entry {
		delete(s.entries, key)
	}
}

func (s *idempotencyStore) dropEntry(entry *idempotencyEntry) {
	if entry == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, current := range s.entries {
		if current == entry {
			delete(s.entries, key)
			return
		}
	}
}

func (s *idempotencyStore) finish(entry *idempotencyEntry, response idempotentResponse) {
	_ = s.finishResult(entry, response)
}

func (s *idempotencyStore) finishResult(entry *idempotencyEntry, response idempotentResponse) error {
	if entry == nil {
		return nil
	}
	if s.db != nil && entry.journaled {
		if err := s.completeActionJournal(context.Background(), entry.keyHash, entry.digest, response); err != nil {
			s.dropEntry(entry)
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !entry.active {
		return nil
	}
	entry.active = false
	entry.response = cloneIdempotentResponse(response)
	entry.expiresAt = s.now().Add(s.retention)
	return nil
}

func cloneIdempotentResponse(response idempotentResponse) idempotentResponse {
	cloned := idempotentResponse{
		status: response.status,
		body:   append([]byte(nil), response.body...),
	}
	if response.header != nil {
		cloned.header = response.header.Clone()
	}
	return cloned
}

func extractIdempotencyKey(r *http.Request) (key string, present bool, valid bool) {
	values := r.Header.Values("Idempotency-Key")
	if len(values) == 0 {
		return "", false, true
	}
	if len(values) > 1 {
		return "", true, false
	}
	key = values[0]
	if !idempotencyKeyPattern.MatchString(key) {
		return "", true, false
	}
	return key, true, true
}

func textSendPayloadDigest(req SendMessageRequest) [32]byte {
	hash := sha256.New()
	writeString := func(value string) {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(value)))
		_, _ = hash.Write(length[:])
		_, _ = hash.Write([]byte(value))
	}
	writeString(req.Recipient)
	writeString(req.Message)
	writeString(req.MediaPath)
	writeString(req.MediaType)
	writeString(req.Caption)
	writeString(req.ReplyToMessageID)
	if req.MentionAll {
		_, _ = hash.Write([]byte{1})
	} else {
		_, _ = hash.Write([]byte{0})
	}
	var sum [32]byte
	copy(sum[:], hash.Sum(nil))
	return sum
}

func captureIdempotentResponse(fn func(http.ResponseWriter)) idempotentResponse {
	recorder := httptest.NewRecorder()
	fn(recorder)
	status := recorder.Code
	if status == 0 {
		status = http.StatusOK
	}
	return idempotentResponse{
		status: status,
		header: recorder.Header().Clone(),
		body:   append([]byte(nil), recorder.Body.Bytes()...),
	}
}

func writeIdempotentResponse(w http.ResponseWriter, response idempotentResponse) {
	for name, values := range response.header {
		w.Header()[name] = append([]string(nil), values...)
	}
	status := response.status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	if len(response.body) > 0 {
		_, _ = w.Write(response.body)
	}
}

func writeIdempotencyError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Status  string `json:"status"`
		Success bool   `json:"success"`
	}{Status: code, Success: false})
}

func (s *idempotencyStore) handle(w http.ResponseWriter, key string, digest [32]byte, execute func(http.ResponseWriter)) {
	result := s.begin(key, digest)
	switch result.state {
	case idempotencyConflict:
		writeIdempotencyError(w, http.StatusConflict, "idempotency_conflict")
	case idempotencyInProgress:
		writeIdempotencyError(w, http.StatusConflict, "in_progress")
	case idempotencyFull:
		writeIdempotencyError(w, http.StatusTooManyRequests, "idempotency_full")
	case idempotencyUnknownDelivery:
		writeIdempotencyError(w, http.StatusServiceUnavailable, "unknown_delivery")
	case idempotencyReplay:
		writeIdempotentResponse(w, result.response)
	case idempotencyProceed:
		response := captureIdempotentResponse(execute)
		if err := s.finishResult(result.entry, response); err != nil {
			writeIdempotencyError(w, http.StatusServiceUnavailable, "unknown_delivery")
			return
		}
		writeIdempotentResponse(w, response)
	}
}
