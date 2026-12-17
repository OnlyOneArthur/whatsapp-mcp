package main

import (
	"sync"

	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

const unknownAuthor = "unknown"

func authorJID(j types.JID) string {
	if j.User == "" || j.Server == "" {
		return unknownAuthor
	}
	return j.ToNonAD().String()
}

func authorFromLiveMessage(info *types.MessageInfo, ownJID types.JID) string {
	if info == nil {
		return unknownAuthor
	}
	if info.Sender.User != "" && info.Sender.Server != "" {
		return authorJID(info.Sender)
	}
	if info.IsFromMe {
		return authorJID(ownJID)
	}
	return unknownAuthor
}

func authorFromHistoryMessage(chat types.JID, webMsg *waWeb.WebMessageInfo, ownJID types.JID) string {
	if webMsg == nil {
		return unknownAuthor
	}
	if webMsg.GetKey().GetFromMe() {
		if original := webMsg.GetOriginalSelfAuthorUserJIDString(); original != "" {
			if jid, err := types.ParseJID(original); err == nil && jid.User != "" && jid.Server != "" {
				return authorJID(jid)
			}
		}
		return authorJID(ownJID)
	}
	switch chat.Server {
	case types.DefaultUserServer, types.HiddenUserServer, types.NewsletterServer, types.BotServer:
		return authorJID(chat)
	}
	participant := webMsg.GetParticipant()
	if participant == "" {
		participant = webMsg.GetKey().GetParticipant()
	}
	if participant != "" {
		if jid, err := types.ParseJID(participant); err == nil && jid.User != "" && jid.Server != "" {
			return authorJID(jid)
		}
	}
	return unknownAuthor
}

type accountIdentity struct {
	mu sync.RWMutex
	pn types.JID
}

func normalizeOwnJID(j types.JID) types.JID {
	if j.User == "" {
		return types.JID{}
	}
	switch j.Server {
	case types.DefaultUserServer, types.LegacyUserServer, types.HostedServer:
		return j.ToNonAD()
	default:
		return types.JID{}
	}
}

func (a *accountIdentity) Set(pn types.JID) {
	if a == nil {
		return
	}
	pn = normalizeOwnJID(pn)
	a.mu.Lock()
	a.pn = pn
	a.mu.Unlock()
}

func (a *accountIdentity) Own(chat types.JID) types.JID {
	if a == nil {
		return types.JID{}
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	switch chat.Server {
	case types.DefaultUserServer,
		types.LegacyUserServer,
		types.HostedServer,
		types.GroupServer,
		types.BroadcastServer,
		types.NewsletterServer,
		types.BotServer:
		return a.pn
	default:
		return types.JID{}
	}
}

func snapshotOwnIDs(device *store.Device) types.JID {
	if device == nil || device.ID == nil {
		return types.JID{}
	}
	return normalizeOwnJID(*device.ID)
}
