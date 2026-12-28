package main

import (
	"crypto/subtle"
	"regexp"
	"strings"
)

const (
	agentTokenEnvName       = "WHATSAPP_MCP_AGENT_TOKEN"
	agentContactsEnvName    = "WHATSAPP_MCP_AGENT_CONTACTS"
	agentAutoEnvName        = "WHATSAPP_MCP_AGENT_AUTO"
	agentInboxEnvName       = "WHATSAPP_MCP_AGENT_INBOX"
	agentInboxExpandedValue = "all-dms-and-mentions"
	agentKindDM             = "dm"
	agentKindGroupMention   = "group_mention"
	agentModeApproval       = "approval"
	agentModeAuto           = "auto"
)

var (
	agentTokenPattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	agentContactPattern = regexp.MustCompile(`^[0-9]+@s\.whatsapp\.net$`)
)

type agentPolicy struct {
	valid         bool
	token         string
	contacts      map[string]bool
	auto          map[string]bool
	expandedInbox bool
}

func (p agentPolicy) allowsContact(jid string) bool {
	return p.valid && p.contacts[jid]
}

func (p agentPolicy) autoFor(jid string) bool {
	return p.valid && p.auto[jid]
}

func (p agentPolicy) allowBatch(kind, senderPN string) bool {
	if !p.valid {
		return false
	}
	switch kind {
	case agentKindDM:
		if senderPN != "" && p.contacts[senderPN] {
			return true
		}
		return p.expandedInbox
	case agentKindGroupMention:
		return p.expandedInbox
	default:
		return false
	}
}

func (p agentPolicy) batchMode(kind, senderPN string, truncated bool) string {
	if !p.valid || kind != agentKindDM || truncated || senderPN == "" {
		return agentModeApproval
	}
	if p.contacts[senderPN] && p.auto[senderPN] {
		return agentModeAuto
	}
	return agentModeApproval
}

func parseAgentContacts(raw string) (map[string]bool, bool) {
	contacts := make(map[string]bool)
	if raw == "" {
		return contacts, true
	}
	for _, entry := range strings.Split(raw, ",") {
		if !agentContactPattern.MatchString(entry) {
			return nil, false
		}
		contacts[entry] = true
	}
	return contacts, true
}

func (p runtimePolicy) loadAgentPolicy() agentPolicy {
	token := p.get(agentTokenEnvName)
	bridgeToken := p.get("WHATSAPP_MCP_BRIDGE_TOKEN")
	if !agentTokenPattern.MatchString(token) || token == bridgeToken {
		return agentPolicy{}
	}
	contacts, ok := parseAgentContacts(p.get(agentContactsEnvName))
	if !ok {
		return agentPolicy{}
	}
	auto, ok := parseAgentContacts(p.get(agentAutoEnvName))
	if !ok {
		return agentPolicy{}
	}
	for jid := range auto {
		if !contacts[jid] {
			return agentPolicy{}
		}
	}
	expanded := false
	switch p.get(agentInboxEnvName) {
	case "":
	case agentInboxExpandedValue:
		expanded = true
	default:
		return agentPolicy{}
	}
	return agentPolicy{valid: true, token: token, contacts: contacts, auto: auto, expandedInbox: expanded}
}

func (p runtimePolicy) validAgentAuth(authValues []string) bool {
	ap := p.loadAgentPolicy()
	if !ap.valid || len(authValues) != 1 {
		return false
	}
	expected := []byte("Bearer " + ap.token)
	return subtle.ConstantTimeCompare([]byte(authValues[0]), expected) == 1
}

func (p runtimePolicy) agentTokenCollidesWithBridge(token string) bool {
	agentToken := p.get(agentTokenEnvName)
	return agentToken != "" && agentToken == token
}
