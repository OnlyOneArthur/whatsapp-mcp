package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

// Profile picture is a live metadata read. It never downloads the returned
// image URL; it validates the returned direct path and WhatsApp CDN URL, then
// returns bounded identifiers only.
const (
	maxProfilePictureJIDBytes    = 128
	maxProfilePictureIDBytes     = 256
	maxProfilePictureTypeBytes   = 64
	maxProfilePictureLookupWait  = 15 * time.Second
	profilePictureFoundStatus    = "available"
	profilePictureNotSetStatus   = "not_set"
	profilePictureUnauthorized   = "unauthorized"
	profilePictureDisabledBody   = "Profile picture is disabled"
	profilePictureNotAllowedBody = "Recipient is not allowed"
)

var errProfilePictureDisabled = errors.New("profile picture is disabled")

type profilePictureFunc func(context.Context, types.JID, *whatsmeow.GetProfilePictureParams) (*types.ProfilePictureInfo, error)

type profilePictureService struct {
	lookup profilePictureFunc
	logger *slog.Logger
}

type profilePicturePolicy struct {
	enabled bool
	allowed map[string]bool
}

type ProfilePictureRequest struct {
	JID     string `json:"jid"`
	Preview bool   `json:"preview"`
}

type ProfilePictureResponse struct {
	Success    bool   `json:"success"`
	Message    string `json:"message"`
	JID        string `json:"jid,omitempty"`
	HasPicture bool   `json:"has_picture"`
	Status     string `json:"status,omitempty"`
	ID         string `json:"id,omitempty"`
	Type       string `json:"type,omitempty"`
	DirectPath string `json:"direct_path,omitempty"`
}

func loadProfilePicturePolicy() profilePicturePolicy {
	policy := profilePicturePolicy{
		enabled: os.Getenv("WHATSAPP_MCP_ENABLE_PROFILE_PICTURE") == "1",
		allowed: make(map[string]bool),
	}
	for _, entry := range strings.Split(os.Getenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS"), ",") {
		if jid := strings.TrimSpace(entry); jid != "" {
			policy.allowed[jid] = true
		}
	}
	return policy
}

func (p profilePicturePolicy) authorize(jid string) error {
	if !p.enabled {
		return errProfilePictureDisabled
	}
	if !p.allowed[jid] {
		return errors.New("recipient is not allowed")
	}
	return nil
}

// profilePictureServiceFor wires the route to the pinned SDK. A nil client is
// valid for tests that never reach the transport.
func profilePictureServiceFor(client *whatsmeow.Client, logger *slog.Logger) *profilePictureService {
	service := &profilePictureService{logger: logger}
	if client != nil {
		service.lookup = client.GetProfilePictureInfo
	}
	return service
}

func canonicalProfileJID(raw string) (types.JID, error) {
	if raw == "" || len(raw) > maxProfilePictureJIDBytes || !textRecipientJID.MatchString(raw) {
		return types.JID{}, errors.New("invalid profile JID")
	}
	jid, err := types.ParseJID(raw)
	if err != nil || jid.String() != raw {
		return types.JID{}, errors.New("invalid profile JID")
	}
	if jid.Server != types.DefaultUserServer && jid.Server != types.GroupServer {
		return types.JID{}, errors.New("invalid profile JID")
	}
	return jid, nil
}

func capProfileText(value string, limit int) (string, bool) {
	value = strings.ToValidUTF8(value, "\uFFFD")
	if utf8.RuneCountInString(value) > limit {
		return "", false
	}
	return value, true
}

func validateProfilePictureURL(rawURL string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return errors.New("invalid profile picture URL")
	}
	if !strings.EqualFold(parsed.Scheme, "https") || parsed.Opaque != "" || parsed.User != nil {
		return errors.New("profile picture URL must use HTTPS without credentials")
	}
	if port := parsed.Port(); port != "" && port != "443" {
		return errors.New("profile picture URL must use the default HTTPS port")
	}
	if parsed.Path == "" {
		return errors.New("profile picture URL must include a path")
	}
	host := parsed.Hostname()
	if !strings.EqualFold(host, "pps.whatsapp.net") && !allowedMediaCDNHost(host) {
		return errors.New("profile picture host is not allowed")
	}
	return nil
}

func writeProfilePictureJSON(w http.ResponseWriter, status int, response ProfilePictureResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = jsonEncode(w, response)
}

func profilePictureFailure(w http.ResponseWriter, status int, message string) {
	writeProfilePictureJSON(w, status, ProfilePictureResponse{Success: false, Message: message})
}

func (s *profilePictureService) handle(w http.ResponseWriter, r *http.Request) {
	policy := loadProfilePicturePolicy()
	if s == nil || s.lookup == nil || !policy.enabled {
		profilePictureFailure(w, http.StatusForbidden, profilePictureDisabledBody)
		return
	}

	var req ProfilePictureRequest
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		var oversized *http.MaxBytesError
		if errors.As(err, &oversized) {
			profilePictureFailure(w, http.StatusRequestEntityTooLarge, "Request too large")
		} else {
			profilePictureFailure(w, http.StatusBadRequest, "Invalid request format")
		}
		return
	}
	jid, err := canonicalProfileJID(req.JID)
	if err != nil {
		profilePictureFailure(w, http.StatusBadRequest, "Invalid profile JID")
		return
	}
	if err := policy.authorize(req.JID); err != nil {
		profilePictureFailure(w, http.StatusForbidden, profilePictureNotAllowedBody)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), maxProfilePictureLookupWait)
	defer cancel()
	info, err := s.lookup(ctx, jid, &whatsmeow.GetProfilePictureParams{Preview: req.Preview})
	switch {
	case errors.Is(err, whatsmeow.ErrProfilePictureNotSet):
		writeProfilePictureJSON(w, http.StatusOK, ProfilePictureResponse{
			Success: true, Message: "Profile picture not set", JID: jid.String(), Status: profilePictureNotSetStatus,
		})
		return
	case errors.Is(err, whatsmeow.ErrProfilePictureUnauthorized):
		writeProfilePictureJSON(w, http.StatusOK, ProfilePictureResponse{
			Success: true, Message: "Profile picture is not visible", JID: jid.String(), Status: profilePictureUnauthorized,
		})
		return
	case err != nil:
		emitProfilePictureFailure(s.logger, err)
		profilePictureFailure(w, http.StatusBadGateway, "Profile picture lookup failed")
		return
	case info == nil:
		emitProfilePictureFailure(s.logger, errors.New("empty profile picture"))
		profilePictureFailure(w, http.StatusBadGateway, "Profile picture lookup failed")
		return
	}

	if info.URL != "" {
		if err := validateProfilePictureURL(info.URL); err != nil {
			emitProfilePictureFailure(s.logger, err)
			profilePictureFailure(w, http.StatusBadGateway, "Profile picture lookup failed")
			return
		}
	}
	if info.DirectPath != "" && !validMediaDirectPath(info.DirectPath) {
		emitProfilePictureFailure(s.logger, errors.New("invalid profile picture direct path"))
		profilePictureFailure(w, http.StatusBadGateway, "Profile picture lookup failed")
		return
	}
	id, ok := capProfileText(info.ID, maxProfilePictureIDBytes)
	if !ok {
		id = ""
	}
	pictureType, ok := capProfileText(info.Type, maxProfilePictureTypeBytes)
	if !ok {
		pictureType = ""
	}
	directPath, ok := capProfileText(info.DirectPath, maxMediaPathBytes)
	if !ok {
		directPath = ""
	}
	writeProfilePictureJSON(w, http.StatusOK, ProfilePictureResponse{
		Success: true, Message: "Profile picture retrieved", JID: jid.String(),
		HasPicture: true, Status: profilePictureFoundStatus,
		ID: id, Type: pictureType, DirectPath: directPath,
	})
}
