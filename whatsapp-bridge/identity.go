package main

import (
	"sync"

	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

// unknownAuthor is stored when a protocol event carries no usable author JID.
// It is deliberately not a JID and never resolves to one, so an unresolved
// author stays visible instead of being guessed or dropping the message row.
const unknownAuthor = "unknown"

// authorJID renders a protocol author: the PN/LID namespace is preserved and
// only device/agent qualification is dropped. A JID that is not a usable
// address is reported as unknown rather than repaired with a guessed server.
func authorJID(j types.JID) string {
	if j.User == "" || j.Server == "" {
		return unknownAuthor
	}
	return j.ToNonAD().String()
}

// authorFromLiveMessage extracts the author from a live events.Message source.
// The SDK has already parsed the stanza (participant for groups, `from` for
// direct chats, hosted servers rewritten to their PN/LID equivalents), so the
// author is Info.Sender verbatim. Own identity is only a fallback for a
// from-me event that arrived without a sender, and it is the JID its caller
// selected for this chat's namespace - never a numeric match against another
// namespace.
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

// authorFromHistoryMessage extracts the author from one history-sync message.
//
// Rules mirror the pinned SDK's history parsing (Client.ParseWebMessage) and
// are applied here without adopting that function, because it rewrites edited
// message IDs, requires a logged-in store and fails the whole message when the
// sender is missing - all of which would change ID semantics or drop rows:
//
//   - from-me: OriginalSelfAuthorUserJIDString when it parses (this is the
//     author actually recorded in the sync payload), otherwise the own JID the
//     caller selected for the chat's namespace;
//   - direct chat (PN, LID, newsletter, bot): the chat JID is the author;
//   - group/broadcast: Participant, falling back to the message key's
//     Participant;
//   - anything else: unknown, with the row retained.
//
// PN/LID alternates are intentionally unused: they are alias evidence, not the
// author, and this change records no alias data.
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

// accountIdentity is the bridge's own copy of the account's PN.
//
// It exists because whatsmeow writes Store.ID and Store.LID during login and
// pairing while history ingestion runs on its own goroutine: reading those
// fields from a handler would be an unsynchronized read of SDK state. The
// bridge instead snapshots the persisted device once before Connect and
// refreshes the PN from the immutable PairSuccess event payload, then serves
// ingestion from this copy under RLock.
//
// The own LID is deliberately not captured. The pinned SDK replaces or clears
// Store.LID on every connect success when the server's LID differs from the
// stored one (connectionevents.go handleConnectSuccess, the `Stored LID doesn't
// match` branch), and it fills Store.LID there for an already-paired device, so
// a value captured at pairing or at startup can be stale for the lifetime of
// the process. Nothing outside that mutable field is authoritative, so a
// from-me LID row is recorded as unknown unless the payload itself carries the
// author.
type accountIdentity struct {
	mu sync.RWMutex
	pn types.JID
}

// normalizeOwnJID keeps a usable PN JID in non-AD form and otherwise reports the
// zero JID, so an unknown or non-PN namespace stays unknown.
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

// Set replaces the snapshot. An empty or malformed JID clears it instead of
// being repaired with a guessed identity.
func (a *accountIdentity) Set(pn types.JID) {
	if a == nil {
		return
	}
	pn = normalizeOwnJID(pn)
	a.mu.Lock()
	a.pn = pn
	a.mu.Unlock()
}

// Own returns the bridge's own author JID for a chat, or the zero JID when the
// chat's namespace cannot be resolved with certainty.
//
// Only PN-addressed chats have a trustworthy own author. LID, hosted-LID and
// unrecognised namespaces return zero, so the author is recorded as unknown
// rather than being labelled with a stale LID or with the account PN.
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

// snapshotOwnIDs reads the persisted PN. Call it once during startup, before
// Connect starts any SDK goroutine; afterwards the snapshot is refreshed from
// PairSuccess instead. It performs no store writes and no LID mapping lookups.
func snapshotOwnIDs(device *store.Device) types.JID {
	if device == nil || device.ID == nil {
		return types.JID{}
	}
	return normalizeOwnJID(*device.ID)
}
