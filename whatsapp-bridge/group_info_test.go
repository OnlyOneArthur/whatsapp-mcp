package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

const groupInfoChat = "120363000000000001@g.us"

func enableGroupInfo(t *testing.T, allowed ...string) {
	t.Helper()
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", fixtureToken)
	t.Setenv("WHATSAPP_MCP_ENABLE_GROUP_INFO", "1")
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", strings.Join(allowed, ","))
}

func groupInfoTestHandler(t *testing.T, service *groupInfoService) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, nil, nil, service)
	return mux
}

func postGroupInfo(t *testing.T, handler http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/group-info", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+fixtureToken)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	return res
}

func TestGroupInfoDisabledMakesNoSDKCall(t *testing.T) {
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", fixtureToken)
	t.Setenv("WHATSAPP_MCP_ENABLE_GROUP_INFO", "0")
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", groupInfoChat)
	calls := 0
	service := &groupInfoService{lookup: func(context.Context, types.JID) (*types.GroupInfo, error) {
		calls++
		return &types.GroupInfo{}, nil
	}}
	res := postGroupInfo(t, groupInfoTestHandler(t, service), `{"chat_jid":"`+groupInfoChat+`"}`)
	if res.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body %s", res.Code, res.Body.String())
	}
	if !strings.Contains(res.Body.String(), "Group info is disabled") {
		t.Errorf("body = %s", res.Body.String())
	}
	if calls != 0 {
		t.Errorf("disabled route made %d SDK calls, want 0", calls)
	}
}

func TestGroupInfoDisabledIsCheckedBeforeAllowlist(t *testing.T) {
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", fixtureToken)
	t.Setenv("WHATSAPP_MCP_ENABLE_GROUP_INFO", "0")
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", "999@s.whatsapp.net")
	calls := 0
	service := &groupInfoService{lookup: func(context.Context, types.JID) (*types.GroupInfo, error) {
		calls++
		return nil, nil
	}}
	res := postGroupInfo(t, groupInfoTestHandler(t, service), `{"chat_jid":"`+groupInfoChat+`"}`)
	if res.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", res.Code)
	}
	if !strings.Contains(res.Body.String(), "Group info is disabled") {
		t.Errorf("body = %s, want disabled before allowlist", res.Body.String())
	}
	if calls != 0 {
		t.Errorf("disabled route made %d SDK calls, want 0", calls)
	}
}

func TestGroupInfoRejectsNonAllowlistedChat(t *testing.T) {
	enableGroupInfo(t, "120363000000000099@g.us")
	calls := 0
	service := &groupInfoService{lookup: func(context.Context, types.JID) (*types.GroupInfo, error) {
		calls++
		return &types.GroupInfo{}, nil
	}}
	res := postGroupInfo(t, groupInfoTestHandler(t, service), `{"chat_jid":"`+groupInfoChat+`"}`)
	if res.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body %s", res.Code, res.Body.String())
	}
	if !strings.Contains(res.Body.String(), "Recipient is not allowed") {
		t.Errorf("body = %s", res.Body.String())
	}
	if calls != 0 {
		t.Errorf("disallowed route made %d SDK calls, want 0", calls)
	}
}

func TestGroupInfoRejectsNonGroupJIDs(t *testing.T) {
	cases := []string{
		"123@s.whatsapp.net",
		"123@lid",
		"not-a-jid",
		"120363000000000001@g.us:12",
	}
	for _, chat := range cases {
		t.Run(chat, func(t *testing.T) {
			enableGroupInfo(t, chat)
			calls := 0
			service := &groupInfoService{lookup: func(context.Context, types.JID) (*types.GroupInfo, error) {
				calls++
				return &types.GroupInfo{}, nil
			}}
			res := postGroupInfo(t, groupInfoTestHandler(t, service), `{"chat_jid":`+mustJSON(t, chat)+`}`)
			if res.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body %s", res.Code, res.Body.String())
			}
			if !strings.Contains(res.Body.String(), "Invalid group JID") {
				t.Errorf("body = %s", res.Body.String())
			}
			if calls != 0 {
				t.Errorf("invalid JID made %d SDK calls, want 0", calls)
			}
		})
	}
}

func mustJSON(t *testing.T, value string) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestGroupInfoRequiresAuthentication(t *testing.T) {
	enableGroupInfo(t, groupInfoChat)
	for _, auth := range []string{"", "Bearer " + strings.Repeat("0", 64)} {
		req := httptest.NewRequest(http.MethodPost, "/api/group-info", strings.NewReader("not JSON"))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		res := httptest.NewRecorder()
		groupInfoTestHandler(t, &groupInfoService{lookup: func(context.Context, types.JID) (*types.GroupInfo, error) {
			t.Fatal("unauthenticated request reached the SDK")
			return nil, nil
		}}).ServeHTTP(res, req)
		if res.Code != http.StatusUnauthorized {
			t.Errorf("auth %q: status = %d, want 401", auth, res.Code)
		}
	}
}

func TestGroupInfoRefusedWhileDraining(t *testing.T) {
	enableGroupInfo(t, groupInfoChat)
	calls := 0
	service := &groupInfoService{lookup: func(context.Context, types.JID) (*types.GroupInfo, error) {
		calls++
		return &types.GroupInfo{}, nil
	}}
	work := newBridgeWork()
	work.stop()
	res := postGroupInfo(t, work.admitHTTP(groupInfoTestHandler(t, service)), `{"chat_jid":"`+groupInfoChat+`"}`)
	if res.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 while draining", res.Code)
	}
	if calls != 0 {
		t.Errorf("draining bridge made %d SDK calls, want 0", calls)
	}
}

func TestGroupInfoCapsAndSortsParticipants(t *testing.T) {
	enableGroupInfo(t, groupInfoChat)
	participants := make([]types.GroupParticipant, 0, 150)
	for i := 150; i > 0; i-- {
		participants = append(participants, types.GroupParticipant{
			JID:          types.NewJID(strings.Repeat("0", 3)+itoa(i), types.DefaultUserServer),
			IsAdmin:      i == 2,
			IsSuperAdmin: i == 3,
		})
	}
	group := &types.GroupInfo{
		JID:              types.NewJID("120363000000000001", types.GroupServer),
		GroupName:        types.GroupName{Name: strings.Repeat("é", 300)},
		GroupTopic:       types.GroupTopic{Topic: strings.Repeat("topic", 500)},
		OwnerJID:         types.NewJID("111", types.HiddenUserServer),
		OwnerPN:          types.NewJID("222", types.DefaultUserServer),
		GroupCreated:     time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC),
		Participants:     participants,
		ParticipantCount: 150,
	}
	res := postGroupInfo(t, groupInfoTestHandler(t, &groupInfoService{
		lookup: func(context.Context, types.JID) (*types.GroupInfo, error) { return group, nil },
	}), `{"chat_jid":"`+groupInfoChat+`"}`)
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", res.Code, res.Body.String())
	}
	var response GroupInfoResponse
	if err := json.Unmarshal(res.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !response.Success || response.Group == nil {
		t.Fatalf("response = %+v", response)
	}
	view := response.Group
	if !view.Truncated || len(view.Participants) != 100 {
		t.Errorf("truncated=%v participants=%d, want true/100", view.Truncated, len(view.Participants))
	}
	if view.ParticipantCount != 150 {
		t.Errorf("participant_count = %d, want 150", view.ParticipantCount)
	}
	if len([]rune(view.Name)) != 256 || len([]rune(view.Topic)) != 2048 {
		t.Errorf("name/topic runes = %d/%d, want 256/2048", len([]rune(view.Name)), len([]rune(view.Topic)))
	}
	if view.OwnerJID != "222@s.whatsapp.net" {
		t.Errorf("owner_jid = %q, want PN", view.OwnerJID)
	}
	if view.CreatedAt != "2020-01-02T03:04:05Z" {
		t.Errorf("created_at = %q", view.CreatedAt)
	}
	for i := 1; i < len(view.Participants); i++ {
		if view.Participants[i-1].JID >= view.Participants[i].JID {
			t.Fatalf("participants not sorted at %d: %q >= %q", i, view.Participants[i-1].JID, view.Participants[i].JID)
		}
	}
	foundAdmin, foundSuper := false, false
	for _, participant := range view.Participants {
		if participant.IsAdmin {
			foundAdmin = true
		}
		if participant.IsSuperAdmin {
			foundSuper = true
		}
	}
	if !foundAdmin || !foundSuper {
		t.Errorf("admin=%v super=%v, want both flags preserved", foundAdmin, foundSuper)
	}
}

func TestGroupInfoTruncatedWhenParticipantsLackValidIdentity(t *testing.T) {
	enableGroupInfo(t, groupInfoChat)
	participants := make([]types.GroupParticipant, 0, 104)
	for i := 1; i <= 99; i++ {
		participants = append(participants, types.GroupParticipant{
			JID: types.NewJID("1555000"+itoa(i), types.DefaultUserServer),
		})
	}
	for i := 0; i < 5; i++ {
		participants = append(participants, types.GroupParticipant{})
	}
	group := &types.GroupInfo{
		JID:              types.NewJID("120363000000000001", types.GroupServer),
		Participants:     participants,
		ParticipantCount: 104,
	}
	res := postGroupInfo(t, groupInfoTestHandler(t, &groupInfoService{
		lookup: func(context.Context, types.JID) (*types.GroupInfo, error) { return group, nil },
	}), `{"chat_jid":"`+groupInfoChat+`"}`)
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", res.Code, res.Body.String())
	}
	var response GroupInfoResponse
	if err := json.Unmarshal(res.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if response.Group == nil || !response.Group.Truncated {
		t.Fatalf("group = %+v, want truncated=true because five identities were dropped", response.Group)
	}
	if len(response.Group.Participants) != 99 || response.Group.ParticipantCount != 104 {
		t.Fatalf("participants/count = %d/%d, want 99/104", len(response.Group.Participants), response.Group.ParticipantCount)
	}
}

func TestGroupInfoValidResponseUsesCanonicalJIDs(t *testing.T) {
	enableGroupInfo(t, groupInfoChat)
	group := &types.GroupInfo{
		JID:        types.NewJID("120363000000000001", types.GroupServer),
		GroupName:  types.GroupName{Name: "Family"},
		GroupTopic: types.GroupTopic{Topic: "quiet hours"},
		OwnerJID:   types.NewJID("111", types.HiddenUserServer),
		Participants: []types.GroupParticipant{
			{JID: types.NewJID("333", types.HiddenUserServer), PhoneNumber: types.NewJID("444", types.DefaultUserServer)},
			{JID: types.NewJID("555", types.DefaultUserServer)},
		},
	}
	res := postGroupInfo(t, groupInfoTestHandler(t, &groupInfoService{
		lookup: func(_ context.Context, jid types.JID) (*types.GroupInfo, error) {
			if jid.String() != groupInfoChat {
				t.Errorf("lookup jid = %s", jid)
			}
			return group, nil
		},
	}), `{"chat_jid":"`+groupInfoChat+`"}`)
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d; body %s", res.Code, res.Body.String())
	}
	var response GroupInfoResponse
	if err := json.Unmarshal(res.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Group == nil || response.Group.Name != "Family" || response.Group.Topic != "quiet hours" {
		t.Fatalf("group = %+v", response.Group)
	}
	if response.Group.OwnerJID != "111@lid" {
		t.Errorf("owner_jid = %q, want LID fallback", response.Group.OwnerJID)
	}
	got := []string{response.Group.Participants[0].JID, response.Group.Participants[1].JID}
	want := []string{"444@s.whatsapp.net", "555@s.whatsapp.net"}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("participant[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	if response.Group.Truncated {
		t.Error("small group must not be truncated")
	}
}

func TestGroupInfoFailureLogIsRedacted(t *testing.T) {
	enableGroupInfo(t, groupInfoChat)
	var buffer bytes.Buffer
	service := &groupInfoService{
		logger: newLifecycleLogger(&buffer),
		lookup: func(context.Context, types.JID) (*types.GroupInfo, error) {
			return nil, whatsmeow.ErrIQTimedOut
		},
	}
	res := postGroupInfo(t, groupInfoTestHandler(t, service), `{"chat_jid":"`+groupInfoChat+`"}`)
	if res.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", res.Code)
	}
	logged := buffer.String()
	if !strings.Contains(logged, `"msg":"group_info_failed"`) || !strings.Contains(logged, `"reason":"iq_timeout"`) {
		t.Errorf("log = %s", logged)
	}
	for _, secret := range []string{groupInfoChat, "Family", "quiet hours"} {
		if strings.Contains(logged, secret) {
			t.Errorf("log leaks %q: %s", secret, logged)
		}
	}
	if strings.Contains(res.Body.String(), "Family") {
		t.Errorf("failed response leaks group data: %s", res.Body.String())
	}
}

func TestGroupInfoLookupFailureDoesNotReturnGroup(t *testing.T) {
	enableGroupInfo(t, groupInfoChat)
	for _, err := range []error{errors.New("boom"), whatsmeow.ErrGroupNotFound, whatsmeow.ErrNotInGroup} {
		res := postGroupInfo(t, groupInfoTestHandler(t, &groupInfoService{
			lookup: func(context.Context, types.JID) (*types.GroupInfo, error) { return nil, err },
		}), `{"chat_jid":"`+groupInfoChat+`"}`)
		if res.Code != http.StatusBadGateway {
			t.Errorf("%v: status = %d, want 502", err, res.Code)
		}
		if strings.Contains(res.Body.String(), `"group"`) {
			t.Errorf("%v: failed response contains group: %s", err, res.Body.String())
		}
	}
}

func TestGroupInfoRejectsMalformedAndOversizedRequests(t *testing.T) {
	enableGroupInfo(t, groupInfoChat)
	calls := 0
	service := &groupInfoService{lookup: func(context.Context, types.JID) (*types.GroupInfo, error) {
		calls++
		return &types.GroupInfo{}, nil
	}}
	handler := groupInfoTestHandler(t, service)
	for _, body := range []string{
		"not json",
		`{"chat_jid":"` + groupInfoChat + `","unexpected":true}`,
		`{"chat_jid":"` + groupInfoChat + `"}{"chat_jid":"` + groupInfoChat + `"}`,
	} {
		res := postGroupInfo(t, handler, body)
		if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), "Invalid request format") {
			t.Errorf("body %s: status = %d response = %s, want 400 invalid request", body, res.Code, res.Body.String())
		}
	}
	oversized := `{"chat_jid":"` + strings.Repeat("a", 65<<10) + `"}`
	res := postGroupInfo(t, handler, oversized)
	if res.Code != http.StatusRequestEntityTooLarge || !strings.Contains(res.Body.String(), "Request too large") {
		t.Errorf("oversized: status = %d response = %s, want 413 request too large", res.Code, res.Body.String())
	}
	if calls != 0 {
		t.Errorf("invalid requests made %d SDK calls, want 0", calls)
	}
}

func TestGroupInfoNilServiceIsDisabled(t *testing.T) {
	enableGroupInfo(t, groupInfoChat)
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, nil, nil)
	res := postGroupInfo(t, mux, `{"chat_jid":"`+groupInfoChat+`"}`)
	if res.Code != http.StatusForbidden || !strings.Contains(res.Body.String(), "Group info is disabled") {
		t.Errorf("status = %d response = %s, want 403 disabled", res.Code, res.Body.String())
	}
}

func TestGroupInfoRequiresPost(t *testing.T) {
	enableGroupInfo(t, groupInfoChat)
	req := httptest.NewRequest(http.MethodGet, "/api/group-info", nil)
	req.Header.Set("Authorization", "Bearer "+fixtureToken)
	res := httptest.NewRecorder()
	groupInfoTestHandler(t, &groupInfoService{lookup: func(context.Context, types.JID) (*types.GroupInfo, error) {
		t.Fatal("GET reached the SDK")
		return nil, nil
	}}).ServeHTTP(res, req)
	if res.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405", res.Code)
	}
}

func TestGroupInfoLookupContextIsBoundedAndTimeoutIsFailClosed(t *testing.T) {
	enableGroupInfo(t, groupInfoChat)
	deadlineSeen := false
	service := &groupInfoService{lookup: func(ctx context.Context, jid types.JID) (*types.GroupInfo, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > 15*time.Second {
			t.Errorf("lookup deadline = %v (ok=%v), want bounded 15s context", deadline, ok)
		}
		deadlineSeen = true
		if jid.String() != groupInfoChat {
			t.Errorf("lookup jid = %s, want %s", jid, groupInfoChat)
		}
		return nil, context.DeadlineExceeded
	}}
	res := postGroupInfo(t, groupInfoTestHandler(t, service), `{"chat_jid":"`+groupInfoChat+`"}`)
	if !deadlineSeen {
		t.Fatal("lookup was not called")
	}
	if res.Code != http.StatusBadGateway || strings.Contains(res.Body.String(), `"group"`) {
		t.Errorf("status = %d response = %s, want 502 without group", res.Code, res.Body.String())
	}
}

func TestGroupInfoNilLookupResultIsFailure(t *testing.T) {
	enableGroupInfo(t, groupInfoChat)
	res := postGroupInfo(t, groupInfoTestHandler(t, &groupInfoService{
		lookup: func(context.Context, types.JID) (*types.GroupInfo, error) { return nil, nil },
	}), `{"chat_jid":"`+groupInfoChat+`"}`)
	if res.Code != http.StatusBadGateway || strings.Contains(res.Body.String(), `"group"`) {
		t.Errorf("status = %d response = %s, want 502 without group", res.Code, res.Body.String())
	}
}

// itoa avoids importing strconv in a test that only needs small positive ints.
func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	var digits [3]byte
	position := len(digits)
	for value > 0 {
		position--
		digits[position] = byte('0' + value%10)
		value /= 10
	}
	return string(digits[position:])
}
