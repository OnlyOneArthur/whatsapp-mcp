package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

const profileDirect = "15551234567@s.whatsapp.net"
const profileGroup = "120363000000000001@g.us"

func enableProfilePicture(t *testing.T, allowed ...string) {
	t.Helper()
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", fixtureToken)
	t.Setenv("WHATSAPP_MCP_ENABLE_PROFILE_PICTURE", "1")
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", strings.Join(allowed, ","))
}

func profileTestHandler(t *testing.T, service *profilePictureService) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, nil, nil, service)
	return mux
}

func postProfilePicture(t *testing.T, handler http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/profile-picture", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+fixtureToken)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	return res
}

func TestProfilePictureDisabledMakesNoSDKCall(t *testing.T) {
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", fixtureToken)
	t.Setenv("WHATSAPP_MCP_ENABLE_PROFILE_PICTURE", "0")
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", profileDirect)
	calls := 0
	service := &profilePictureService{lookup: func(context.Context, types.JID, *whatsmeow.GetProfilePictureParams) (*types.ProfilePictureInfo, error) {
		calls++
		return &types.ProfilePictureInfo{}, nil
	}}
	res := postProfilePicture(t, profileTestHandler(t, service), `{"jid":"`+profileDirect+`"}`)
	if res.Code != http.StatusForbidden || !strings.Contains(res.Body.String(), profilePictureDisabledBody) {
		t.Fatalf("disabled = %d %q", res.Code, res.Body.String())
	}
	if calls != 0 {
		t.Fatalf("disabled route made %d SDK calls", calls)
	}
}

func TestProfilePictureDisabledIsCheckedBeforeAllowlist(t *testing.T) {
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", fixtureToken)
	t.Setenv("WHATSAPP_MCP_ENABLE_PROFILE_PICTURE", "0")
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", "999@s.whatsapp.net")
	calls := 0
	service := &profilePictureService{lookup: func(context.Context, types.JID, *whatsmeow.GetProfilePictureParams) (*types.ProfilePictureInfo, error) {
		calls++
		return nil, nil
	}}
	res := postProfilePicture(t, profileTestHandler(t, service), `{"jid":"`+profileDirect+`"}`)
	if res.Code != http.StatusForbidden || !strings.Contains(res.Body.String(), profilePictureDisabledBody) {
		t.Fatalf("disabled before allowlist = %d %q", res.Code, res.Body.String())
	}
	if calls != 0 {
		t.Fatalf("disabled route made %d SDK calls", calls)
	}
}

func TestProfilePictureRejectsNonAllowlistedJID(t *testing.T) {
	enableProfilePicture(t, "120363000000000099@g.us")
	calls := 0
	service := &profilePictureService{lookup: func(context.Context, types.JID, *whatsmeow.GetProfilePictureParams) (*types.ProfilePictureInfo, error) {
		calls++
		return &types.ProfilePictureInfo{}, nil
	}}
	res := postProfilePicture(t, profileTestHandler(t, service), `{"jid":"`+profileDirect+`"}`)
	if res.Code != http.StatusForbidden || !strings.Contains(res.Body.String(), profilePictureNotAllowedBody) {
		t.Fatalf("non-allowlisted = %d %q", res.Code, res.Body.String())
	}
	if calls != 0 {
		t.Fatalf("disallowed route made %d SDK calls", calls)
	}
}

func TestProfilePictureRejectsInvalidJIDs(t *testing.T) {
	for _, jid := range []string{
		"",
		"123@lid",
		"not-a-jid",
		"15551234567@s.whatsapp.net:12",
		"15551234567@s.whatsapp.net/extra",
		strings.Repeat("1", 129) + "@s.whatsapp.net",
	} {
		t.Run(jid, func(t *testing.T) {
			enableProfilePicture(t, jid)
			calls := 0
			service := &profilePictureService{lookup: func(context.Context, types.JID, *whatsmeow.GetProfilePictureParams) (*types.ProfilePictureInfo, error) {
				calls++
				return nil, nil
			}}
			res := postProfilePicture(t, profileTestHandler(t, service), `{"jid":`+mustJSON(t, jid)+`}`)
			if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), "Invalid profile JID") {
				t.Fatalf("invalid JID = %d %q", res.Code, res.Body.String())
			}
			if calls != 0 {
				t.Fatalf("invalid JID made %d SDK calls", calls)
			}
		})
	}
}

func TestProfilePictureRequiresAuthentication(t *testing.T) {
	enableProfilePicture(t, profileDirect)
	for _, auth := range []string{"", "Bearer " + strings.Repeat("0", 64)} {
		req := httptest.NewRequest(http.MethodPost, "/api/profile-picture", strings.NewReader("not JSON"))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		res := httptest.NewRecorder()
		profileTestHandler(t, &profilePictureService{lookup: func(context.Context, types.JID, *whatsmeow.GetProfilePictureParams) (*types.ProfilePictureInfo, error) {
			t.Fatal("unauthenticated request reached the SDK")
			return nil, nil
		}}).ServeHTTP(res, req)
		if res.Code != http.StatusUnauthorized {
			t.Errorf("auth %q: status = %d, want 401", auth, res.Code)
		}
	}
}

func TestProfilePictureNotSetAndUnauthorized(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		err          error
	}{
		{"not set", profilePictureNotSetStatus, whatsmeow.ErrProfilePictureNotSet},
		{"unauthorized", profilePictureUnauthorized, whatsmeow.ErrProfilePictureUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enableProfilePicture(t, profileDirect)
			service := &profilePictureService{lookup: func(context.Context, types.JID, *whatsmeow.GetProfilePictureParams) (*types.ProfilePictureInfo, error) {
				return nil, tc.err
			}}
			res := postProfilePicture(t, profileTestHandler(t, service), `{"jid":"`+profileDirect+`"}`)
			if res.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", res.Code, res.Body.String())
			}
			var body ProfilePictureResponse
			if err := decodeTestJSON(res.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if !body.Success || body.HasPicture || body.Status != tc.status || body.JID != profileDirect {
				t.Fatalf("body = %+v", body)
			}
		})
	}
}

func TestProfilePictureReturnsBoundedMetadata(t *testing.T) {
	enableProfilePicture(t, profileDirect, profileGroup)
	var gotJID types.JID
	var gotParams *whatsmeow.GetProfilePictureParams
	service := &profilePictureService{lookup: func(_ context.Context, jid types.JID, params *whatsmeow.GetProfilePictureParams) (*types.ProfilePictureInfo, error) {
		gotJID, gotParams = jid, params
		return &types.ProfilePictureInfo{
			URL:        "https://mmg.whatsapp.net/v/t62/photo",
			ID:         "picture-id",
			Type:       "image",
			DirectPath: "/v/t62/photo",
		}, nil
	}}
	res := postProfilePicture(t, profileTestHandler(t, service), `{"jid":"`+profileDirect+`","preview":true}`)
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", res.Code, res.Body.String())
	}
	var body ProfilePictureResponse
	if err := decodeTestJSON(res.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !body.Success || !body.HasPicture || body.Status != profilePictureFoundStatus ||
		body.JID != profileDirect || body.ID != "picture-id" || body.Type != "image" || body.DirectPath != "/v/t62/photo" {
		t.Fatalf("body = %+v", body)
	}
	if gotJID.String() != profileDirect || gotParams == nil || !gotParams.Preview {
		t.Fatalf("transport jid=%q params=%+v", gotJID, gotParams)
	}
}

func TestProfilePictureSupportsGroupAndBoundsRequest(t *testing.T) {
	enableProfilePicture(t, profileGroup)
	calls := 0
	service := &profilePictureService{lookup: func(_ context.Context, jid types.JID, params *whatsmeow.GetProfilePictureParams) (*types.ProfilePictureInfo, error) {
		calls++
		if jid.String() != profileGroup || params == nil || params.Preview {
			t.Fatalf("group lookup = %q %+v", jid, params)
		}
		return &types.ProfilePictureInfo{URL: "https://mmg.whatsapp.net/group", ID: "group-picture", Type: "image", DirectPath: "/v/t62/group"}, nil
	}}
	res := postProfilePicture(t, profileTestHandler(t, service), `{"jid":"`+profileGroup+`","preview":false}`)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"jid":"`+profileGroup+`"`) {
		t.Fatalf("group response = %d %q", res.Code, res.Body.String())
	}
	oversized := `{"jid":"` + profileGroup + `","preview":` + strings.Repeat(" ", 65<<10) + `true}`
	res = postProfilePicture(t, profileTestHandler(t, service), oversized)
	if res.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized request = %d %q", res.Code, res.Body.String())
	}
	if calls != 1 {
		t.Fatalf("profile lookup calls = %d, want 1", calls)
	}
}

func TestProfilePictureUsesBoundedLookupTimeout(t *testing.T) {
	enableProfilePicture(t, profileDirect)
	service := &profilePictureService{lookup: func(ctx context.Context, _ types.JID, _ *whatsmeow.GetProfilePictureParams) (*types.ProfilePictureInfo, error) {
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("profile picture lookup has no deadline")
		}
		if remaining := time.Until(deadline); remaining <= 0 || remaining > maxProfilePictureLookupWait {
			t.Fatalf("profile picture timeout = %s", remaining)
		}
		return nil, whatsmeow.ErrProfilePictureNotSet
	}}
	res := postProfilePicture(t, profileTestHandler(t, service), `{"jid":"`+profileDirect+`"}`)
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", res.Code, res.Body.String())
	}
}

func TestProfilePictureRejectsNonWhatsAppURLAndDirectPath(t *testing.T) {
	for _, tc := range []struct {
		name string
		info *types.ProfilePictureInfo
	}{
		{"non-WhatsApp host", &types.ProfilePictureInfo{URL: "https://evil.example/photo", DirectPath: "/v/t62/photo"}},
		{"http URL", &types.ProfilePictureInfo{URL: "http://mmg.whatsapp.net/photo", DirectPath: "/v/t62/photo"}},
		{"traversal direct path", &types.ProfilePictureInfo{URL: "https://mmg.whatsapp.net/photo", DirectPath: "/v/../photo"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enableProfilePicture(t, profileDirect)
			service := &profilePictureService{lookup: func(context.Context, types.JID, *whatsmeow.GetProfilePictureParams) (*types.ProfilePictureInfo, error) {
				return tc.info, nil
			}}
			res := postProfilePicture(t, profileTestHandler(t, service), `{"jid":"`+profileDirect+`"}`)
			if res.Code != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502: %s", res.Code, res.Body.String())
			}
			if strings.Contains(res.Body.String(), "evil.example") || strings.Contains(res.Body.String(), "/v/../") {
				t.Fatalf("response leaked metadata: %s", res.Body.String())
			}
		})
	}
}

func TestProfilePictureAcceptsPPSHostAndRejectsSpoofedURLs(t *testing.T) {
	for _, tc := range []struct {
		name, rawURL string
		accepted     bool
	}{
		{"pps", "https://pps.whatsapp.net/v/t62/photo", true},
		{"mmg", "https://mmg.whatsapp.net/v/t62/photo", true},
		{"pps suffix spoof", "https://pps.whatsapp.net.evil.example/v/t62/photo", false},
		{"http", "http://pps.whatsapp.net/v/t62/photo", false},
		{"userinfo", "https://user:secret@pps.whatsapp.net/v/t62/photo", false},
		{"non-default port", "https://pps.whatsapp.net:8443/v/t62/photo", false},
		{"empty path", "https://pps.whatsapp.net", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enableProfilePicture(t, profileDirect)
			service := &profilePictureService{lookup: func(context.Context, types.JID, *whatsmeow.GetProfilePictureParams) (*types.ProfilePictureInfo, error) {
				return &types.ProfilePictureInfo{
					URL:        tc.rawURL,
					ID:         "picture-id",
					Type:       "image",
					DirectPath: "/v/t62/photo",
				}, nil
			}}
			res := postProfilePicture(t, profileTestHandler(t, service), `{"jid":"`+profileDirect+`"}`)
			want := http.StatusOK
			if !tc.accepted {
				want = http.StatusBadGateway
			}
			if res.Code != want {
				t.Fatalf("status = %d, want %d: %s", res.Code, want, res.Body.String())
			}
			if !tc.accepted && (strings.Contains(res.Body.String(), "evil.example") || strings.Contains(res.Body.String(), "secret")) {
				t.Fatalf("rejected response leaked URL: %s", res.Body.String())
			}
		})
	}
}

func TestProfilePictureTransportFailureLogIsRedacted(t *testing.T) {
	enableProfilePicture(t, profileDirect)
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	service := &profilePictureService{logger: logger, lookup: func(context.Context, types.JID, *whatsmeow.GetProfilePictureParams) (*types.ProfilePictureInfo, error) {
		return nil, errors.New("transport failed for " + profileDirect + " https://evil.example/secret")
	}}
	res := postProfilePicture(t, profileTestHandler(t, service), `{"jid":"`+profileDirect+`"}`)
	if res.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502: %s", res.Code, res.Body.String())
	}
	logText := logs.String()
	if !strings.Contains(logText, eventProfilePictureFailed) {
		t.Fatalf("missing lifecycle event: %s", logText)
	}
	for _, secret := range []string{profileDirect, "evil.example", "transport failed"} {
		if strings.Contains(logText, secret) || strings.Contains(res.Body.String(), secret) {
			t.Fatalf("failure leaked %q: logs=%s body=%s", secret, logText, res.Body.String())
		}
	}
}

func TestProfilePictureRefusedWhileDraining(t *testing.T) {
	enableProfilePicture(t, profileDirect)
	calls := 0
	service := &profilePictureService{lookup: func(context.Context, types.JID, *whatsmeow.GetProfilePictureParams) (*types.ProfilePictureInfo, error) {
		calls++
		return nil, nil
	}}
	work := newBridgeWork()
	work.stop()
	res := postProfilePicture(t, work.admitHTTP(profileTestHandler(t, service)), `{"jid":"`+profileDirect+`"}`)
	if res.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 while draining", res.Code)
	}
	if calls != 0 {
		t.Fatalf("draining bridge made %d SDK calls", calls)
	}
}

func decodeTestJSON(data []byte, dst any) error {
	return json.Unmarshal(data, dst)
}
