package main

import (
	"sync"
	"testing"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

func strPtr(v string) *string { return &v }

func jid(user, server string) types.JID {
	return types.JID{User: user, Server: server}
}

func jidDevice(user, server string, device uint16) types.JID {
	return types.JID{User: user, Server: server, Device: device}
}

func TestAuthorFromLiveMessage(t *testing.T) {
	own := jid("555", types.DefaultUserServer)

	tests := []struct {
		name    string
		chat    types.JID
		sender  types.JID
		isGroup bool
		fromMe  bool
		want    string
	}{
		{
			name:   "direct PN",
			chat:   jid("123", types.DefaultUserServer),
			sender: jid("123", types.DefaultUserServer),
			want:   "123@s.whatsapp.net",
		},
		{
			name:   "direct LID keeps LID namespace",
			chat:   jid("999", types.HiddenUserServer),
			sender: jid("999", types.HiddenUserServer),
			want:   "999@lid",
		},
		{
			name:    "group participant LID drops device",
			chat:    jid("120363@server", types.GroupServer),
			sender:  jidDevice("999", types.HiddenUserServer, 4),
			isGroup: true,
			want:    "999@lid",
		},
		{
			name:    "group participant PN drops device",
			chat:    jid("120363@server", types.GroupServer),
			sender:  jidDevice("777", types.DefaultUserServer, 12),
			isGroup: true,
			want:    "777@s.whatsapp.net",
		},
		{
			name:   "from me falls back to own account JID",
			chat:   jid("999", types.HiddenUserServer),
			fromMe: true,
			want:   "555@s.whatsapp.net",
		},
		{
			name: "unknown sender is not guessed from direct chat",
			chat: jid("123", types.DefaultUserServer),
			want: unknownAuthor,
		},
		{
			name:    "unknown group participant is not guessed from group chat",
			chat:    jid("120363@server", types.GroupServer),
			isGroup: true,
			want:    unknownAuthor,
		},
		{
			name:    "zero server sender is not guessed",
			chat:    jid("120363@server", types.GroupServer),
			sender:  types.JID{User: "777"},
			isGroup: true,
			want:    unknownAuthor,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			info := &types.MessageInfo{
				MessageSource: types.MessageSource{
					Chat:     tc.chat,
					Sender:   tc.sender,
					IsGroup:  tc.isGroup,
					IsFromMe: tc.fromMe,
				},
			}
			got := authorFromLiveMessage(info, own)
			if got != tc.want {
				t.Fatalf("authorFromLiveMessage() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAuthorFromLiveMessageWithoutOwnIdentity(t *testing.T) {
	info := &types.MessageInfo{
		MessageSource: types.MessageSource{
			Chat:     jid("999", types.HiddenUserServer),
			IsFromMe: true,
		},
	}
	if got := authorFromLiveMessage(info, types.JID{}); got != unknownAuthor {
		t.Fatalf("authorFromLiveMessage() = %q, want %q", got, unknownAuthor)
	}
	if got := authorFromLiveMessage(nil, types.JID{}); got != unknownAuthor {
		t.Fatalf("nil info = %q, want %q", got, unknownAuthor)
	}
}

func TestAuthorFromHistoryMessage(t *testing.T) {
	own := jid("555", types.DefaultUserServer)
	ownLID := jid("555", types.HiddenUserServer)

	tests := []struct {
		name   string
		chat   types.JID
		webMsg *waWeb.WebMessageInfo
		own    types.JID
		want   string
	}{
		{
			name: "incoming direct PN",
			chat: jid("123", types.DefaultUserServer),
			webMsg: &waWeb.WebMessageInfo{
				Key: &waCommon.MessageKey{ID: strPtr("m1")},
			},
			want: "123@s.whatsapp.net",
		},
		{
			name: "incoming direct LID keeps namespace",
			chat: jid("999", types.HiddenUserServer),
			webMsg: &waWeb.WebMessageInfo{
				Key: &waCommon.MessageKey{ID: strPtr("m2")},
			},
			want: "999@lid",
		},
		{
			name: "group participant drops device",
			chat: jid("120363@server", types.GroupServer),
			webMsg: &waWeb.WebMessageInfo{
				Key:         &waCommon.MessageKey{ID: strPtr("m3")},
				Participant: strPtr("777:9@s.whatsapp.net"),
			},
			want: "777@s.whatsapp.net",
		},
		{
			name: "group participant fallback key participant LID",
			chat: jid("120363@server", types.GroupServer),
			webMsg: &waWeb.WebMessageInfo{
				Key: &waCommon.MessageKey{
					ID:          strPtr("m4"),
					Participant: strPtr("888@lid"),
				},
			},
			want: "888@lid",
		},
		{
			name: "group without participant retains unknown",
			chat: jid("120363@server", types.GroupServer),
			webMsg: &waWeb.WebMessageInfo{
				Key: &waCommon.MessageKey{ID: strPtr("m5")},
			},
			want: unknownAuthor,
		},
		{
			name: "group with invalid participant retains unknown",
			chat: jid("120363@server", types.GroupServer),
			webMsg: &waWeb.WebMessageInfo{
				Key:         &waCommon.MessageKey{ID: strPtr("m6")},
				Participant: strPtr("not-a-jid"),
			},
			want: unknownAuthor,
		},
		{
			name: "from me uses original self author JID",
			chat: jid("999", types.HiddenUserServer),
			webMsg: &waWeb.WebMessageInfo{
				Key:                             &waCommon.MessageKey{ID: strPtr("m7"), FromMe: boolPtr(true)},
				OriginalSelfAuthorUserJIDString: strPtr("555:3@lid"),
			},
			own:  own,
			want: "555@lid",
		},
		{
			name: "from me uses the own JID the caller selected for the chat",
			chat: jid("555", types.HiddenUserServer),
			webMsg: &waWeb.WebMessageInfo{
				Key: &waCommon.MessageKey{ID: strPtr("m8"), FromMe: boolPtr(true)},
			},
			own:  own,
			want: "555@s.whatsapp.net",
		},
		{
			name: "from me with own LID account JID",
			chat: jid("999", types.HiddenUserServer),
			webMsg: &waWeb.WebMessageInfo{
				Key: &waCommon.MessageKey{ID: strPtr("m9"), FromMe: boolPtr(true)},
			},
			own:  ownLID,
			want: "555@lid",
		},
		{
			name: "from me without any own identity retains unknown",
			chat: jid("123", types.DefaultUserServer),
			webMsg: &waWeb.WebMessageInfo{
				Key: &waCommon.MessageKey{ID: strPtr("m10"), FromMe: boolPtr(true)},
			},
			want: unknownAuthor,
		},
		{
			name: "from me with invalid original self author keeps own identity",
			chat: jid("123", types.DefaultUserServer),
			webMsg: &waWeb.WebMessageInfo{
				Key:                             &waCommon.MessageKey{ID: strPtr("m11"), FromMe: boolPtr(true)},
				OriginalSelfAuthorUserJIDString: strPtr("nonsense"),
			},
			own:  own,
			want: "555@s.whatsapp.net",
		},
		{
			name:   "nil message retains unknown",
			chat:   jid("123", types.DefaultUserServer),
			webMsg: nil,
			want:   unknownAuthor,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := authorFromHistoryMessage(tc.chat, tc.webMsg, tc.own)
			if got != tc.want {
				t.Fatalf("authorFromHistoryMessage() = %q, want %q", got, tc.want)
			}
		})
	}
}

// The author string must not change when the same protocol identity is
// ingested twice, and it must never depend on numeric user equality across
// namespaces.
func TestAuthorNamespaceSeparation(t *testing.T) {
	sameUserPN := authorFromHistoryMessage(
		jid("123", types.DefaultUserServer),
		&waWeb.WebMessageInfo{Key: &waCommon.MessageKey{ID: strPtr("a")}},
		types.JID{},
	)
	sameUserLID := authorFromHistoryMessage(
		jid("123", types.HiddenUserServer),
		&waWeb.WebMessageInfo{Key: &waCommon.MessageKey{ID: strPtr("b")}},
		types.JID{},
	)
	if sameUserPN == sameUserLID {
		t.Fatalf("PN and LID authors collapsed to %q", sameUserPN)
	}
	if sameUserPN != "123@s.whatsapp.net" || sameUserLID != "123@lid" {
		t.Fatalf("unexpected authors %q / %q", sameUserPN, sameUserLID)
	}
}

func boolPtr(v bool) *bool { return &v }

// The author helper takes the own JID it is given; accountIdentity is what
// selects the namespace, so these tests pin that selection.
func TestAccountIdentityOwnMatchesChatNamespace(t *testing.T) {
	tests := []struct {
		name string
		chat types.JID
		want string
	}{
		{"direct PN chat uses own PN", jid("123", types.DefaultUserServer), "555@s.whatsapp.net"},
		{"direct LID chat uses own LID", jid("999", types.HiddenUserServer), "555@lid"},
		{"group chat uses own PN like the SDK", jid("120363", types.GroupServer), "555@s.whatsapp.net"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			own := &accountIdentity{}
			own.Set(jid("555", types.DefaultUserServer), jid("555", types.HiddenUserServer))
			if got := own.Own(tc.chat); got.String() != tc.want {
				t.Fatalf("Own(%s) = %q, want %q", tc.chat.Server, got.String(), tc.want)
			}
		})
	}
}

// An unknown namespace stays unknown instead of borrowing the other one.
func TestAccountIdentityOwnUnknownNamespaceStaysEmpty(t *testing.T) {
	own := &accountIdentity{}
	own.Set(jid("555", types.DefaultUserServer), types.JID{})
	chat := jid("999", types.HiddenUserServer)
	if got := own.Own(chat); got != (types.JID{}) {
		t.Fatalf("Own(%s) = %q, want empty", chat.Server, got.String())
	}
	if got := authorFromHistoryMessage(chat, &waWeb.WebMessageInfo{
		Key: &waCommon.MessageKey{ID: strPtr("m1"), FromMe: boolPtr(true)},
	}, own.Own(chat)); got != unknownAuthor {
		t.Fatalf("author = %q, want %q", got, unknownAuthor)
	}
}

// Startup reads the persisted device once; nothing is read from the SDK store
// afterwards. Nil and empty devices report no identity rather than a guessed one.
func TestSnapshotOwnIDs(t *testing.T) {
	pn := jidDevice("555", types.DefaultUserServer, 3)
	lid := jid("555", types.HiddenUserServer)
	gotPN, gotLID := snapshotOwnIDs(&store.Device{ID: &pn, LID: lid})
	if gotPN.String() != "555@s.whatsapp.net" || gotLID.String() != "555@lid" {
		t.Fatalf("snapshot = %q / %q", gotPN.String(), gotLID.String())
	}
	if pn, lid := snapshotOwnIDs(nil); pn != (types.JID{}) || lid != (types.JID{}) {
		t.Fatalf("nil device snapshot = %q / %q", pn.String(), lid.String())
	}
	if pn, lid := snapshotOwnIDs(&store.Device{}); pn != (types.JID{}) || lid != (types.JID{}) {
		t.Fatalf("empty device snapshot = %q / %q", pn.String(), lid.String())
	}
}

// Event and ingestion goroutines read the snapshot concurrently; run under
// -race to prove the lock keeps it coherent.
func TestAccountIdentityConcurrentSetAndOwn(t *testing.T) {
	own := &accountIdentity{}
	pn, lid := jid("555", types.DefaultUserServer), jid("555", types.HiddenUserServer)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); own.Set(pn, lid) }()
		go func() {
			defer wg.Done()
			if got := own.Own(lid); got != (types.JID{}) && got.String() != "555@lid" {
				t.Errorf("Own during Set = %q", got.String())
			}
		}()
	}
	wg.Wait()
	if got := own.Own(lid); got.String() != "555@lid" {
		t.Fatalf("final own LID = %q", got.String())
	}
}
