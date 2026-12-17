package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
)

const (
	maxPolicyFileBytes = 64 << 10
	defaultConfigRel   = ".config/whatsapp-mcp/bridge.env"
	defaultDataRel     = ".local/share/whatsapp-mcp"
)

var (
	policyJIDPattern   = regexp.MustCompile(`^(?:[0-9]+@s\.whatsapp\.net|[0-9]+(?:-[0-9]+)?@g\.us)$`)
	policyPhonePattern = regexp.MustCompile(`^[0-9]{7,20}$`)
	capabilityEnvKeys  = map[string]string{
		"text":            "WHATSAPP_MCP_ENABLE_TEXT_SEND",
		"reactions":       "WHATSAPP_MCP_ENABLE_REACTION_SEND",
		"edit":            "WHATSAPP_MCP_ENABLE_MESSAGE_EDIT",
		"revoke":          "WHATSAPP_MCP_ENABLE_MESSAGE_REVOKE",
		"mark-read":       "WHATSAPP_MCP_ENABLE_MARK_READ",
		"group-info":      "WHATSAPP_MCP_ENABLE_GROUP_INFO",
		"profile-picture": "WHATSAPP_MCP_ENABLE_PROFILE_PICTURE",
		"media-download":  "WHATSAPP_MCP_ENABLE_MEDIA_DOWNLOAD",
		"media-send":      "WHATSAPP_MCP_ENABLE_MEDIA_SEND",
		"approval-queue":  "WHATSAPP_MCP_APPROVAL_QUEUE",
		"notify":          "WHATSAPP_MCP_NOTIFY",
	}
	fullCapabilities = []string{
		"text",
		"reactions",
		"edit",
		"revoke",
		"mark-read",
		"group-info",
		"profile-picture",
		"media-download",
		"media-send",
		"approval-queue",
	}
)

type envEntry struct {
	rawLine string
	key     string
	val     string
	isKV    bool
}

type envDocument struct {
	entries []envEntry
	index   map[string]int
}

func resolvePolicyEnvFile(flagVal string) (string, error) {
	path := strings.TrimSpace(flagVal)
	if path == "" {
		path = strings.TrimSpace(os.Getenv("WHATSAPP_MCP_ENV_FILE"))
	}
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", errors.New("could not determine policy env file path; pass --env-file")
		}
		path = filepath.Join(home, defaultConfigRel)
	}
	if !filepath.IsAbs(path) {
		return "", errors.New("policy env file must be an absolute path")
	}
	return path, nil
}

func resolveDefaultDataDir(flagVal string, doc *envDocument) (string, error) {
	if val := strings.TrimSpace(flagVal); val != "" {
		return filepath.Abs(val)
	}
	if val := strings.TrimSpace(os.Getenv("WHATSAPP_MCP_DATA_DIR")); val != "" {
		return filepath.Abs(val)
	}
	if doc != nil {
		if val := strings.TrimSpace(doc.get("WHATSAPP_MCP_DATA_DIR")); val != "" {
			if !filepath.IsAbs(val) {
				return "", errors.New("WHATSAPP_MCP_DATA_DIR in policy file must be absolute")
			}
			return val, nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", errors.New("data directory is required (--data-dir or WHATSAPP_MCP_DATA_DIR)")
	}
	return filepath.Join(home, defaultDataRel), nil
}

func loadEnvDocument(path string, allowMissing bool) (*envDocument, error) {
	doc := &envDocument{index: make(map[string]int)}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if os.IsNotExist(err) && allowMissing {
			return doc, nil
		}
		return nil, fmt.Errorf("cannot open policy file: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("policy file must be a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("policy file permissions must be 0600 (not group/world accessible)")
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Geteuid() {
		return nil, errors.New("policy file must be owned by current user")
	}
	if info.Size() > maxPolicyFileBytes {
		return nil, errors.New("policy file exceeds 64 KiB limit")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxPolicyFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxPolicyFileBytes {
		return nil, errors.New("policy file exceeds 64 KiB limit")
	}
	content := strings.TrimSuffix(string(raw), "\n")
	if content == "" {
		return doc, nil
	}
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			doc.entries = append(doc.entries, envEntry{rawLine: line})
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			return nil, errors.New("policy file contains an invalid line")
		}
		key := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])
		if !validPolicyEnvKey(key) || hasControlChar(val) {
			return nil, errors.New("policy file contains an invalid entry")
		}
		if idx, exists := doc.index[key]; exists {
			doc.entries[idx].val = val
			doc.entries[idx].rawLine = key + "=" + val
			continue
		}
		doc.index[key] = len(doc.entries)
		doc.entries = append(doc.entries, envEntry{rawLine: key + "=" + val, key: key, val: val, isKV: true})
	}
	return doc, nil
}

func validPolicyEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		isUpper := c >= 'A' && c <= 'Z'
		isDigit := c >= '0' && c <= '9'
		if !isUpper && c != '_' && !(i > 0 && isDigit) {
			return false
		}
	}
	return true
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func (d *envDocument) get(key string) string {
	if idx, ok := d.index[key]; ok {
		return d.entries[idx].val
	}
	return ""
}

func (d *envDocument) set(key, val string) error {
	if !validPolicyEnvKey(key) || hasControlChar(val) {
		return errors.New("invalid policy key or value")
	}
	if idx, ok := d.index[key]; ok {
		d.entries[idx].val = val
		d.entries[idx].rawLine = key + "=" + val
		return nil
	}
	d.index[key] = len(d.entries)
	d.entries = append(d.entries, envEntry{rawLine: key + "=" + val, key: key, val: val, isKV: true})
	return nil
}

func (d *envDocument) writeAtomic(path string) error {
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return errors.New("refusing to overwrite non-regular policy path")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	var b strings.Builder
	for _, entry := range d.entries {
		if entry.isKV {
			b.WriteString(entry.key)
			b.WriteByte('=')
			b.WriteString(entry.val)
		} else {
			b.WriteString(entry.rawLine)
		}
		b.WriteByte('\n')
	}
	tmp, err := os.CreateTemp(parent, ".bridge.env.tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(b.String()); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	keep = true
	return syncDir(parent)
}

func validBridgeToken(token string) bool {
	if len(token) != 64 {
		return false
	}
	_, err := hex.DecodeString(token)
	return err == nil
}

func ensureBridgeToken(doc *envDocument) (bool, error) {
	if validBridgeToken(doc.get("WHATSAPP_MCP_BRIDGE_TOKEN")) {
		return false, nil
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return false, err
	}
	if err := doc.set("WHATSAPP_MCP_BRIDGE_TOKEN", hex.EncodeToString(raw[:])); err != nil {
		return false, err
	}
	return true, nil
}

func ensureMediaOutboxDir(doc *envDocument, dataDirFlag string) (string, error) {
	dir := strings.TrimSpace(doc.get("WHATSAPP_MCP_MEDIA_SEND_DIR"))
	if dir == "" {
		dataDir, err := resolveDefaultDataDir(dataDirFlag, doc)
		if err != nil {
			return "", err
		}
		dir = filepath.Join(dataDir, "outbox")
	}
	if !filepath.IsAbs(dir) {
		return "", errors.New("WHATSAPP_MCP_MEDIA_SEND_DIR must be absolute")
	}
	if info, err := os.Lstat(dir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", errors.New("media send dir must be a real directory, not a symlink")
		}
	} else if os.IsNotExist(err) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return "", err
		}
	} else {
		return "", err
	}
	if err := doc.set("WHATSAPP_MCP_MEDIA_SEND_DIR", dir); err != nil {
		return "", err
	}
	return dir, nil
}

func normalizeRecipient(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || hasControlChar(trimmed) {
		return "", fmt.Errorf("invalid recipient %q", raw)
	}
	if policyJIDPattern.MatchString(trimmed) {
		return trimmed, nil
	}
	if strings.ContainsRune(trimmed, '@') {
		return "", fmt.Errorf("invalid JID %q (expected <digits>@s.whatsapp.net or <digits>@g.us)", raw)
	}
	stripped := strings.NewReplacer("+", "", " ", "", "-", "", "(", "", ")", "").Replace(trimmed)
	if !policyPhonePattern.MatchString(stripped) {
		return "", fmt.Errorf("invalid phone or JID %q", raw)
	}
	return stripped + "@s.whatsapp.net", nil
}

func parseAllowedList(doc *envDocument) []string {
	seen := make(map[string]bool)
	var out []string
	for _, entry := range strings.Split(doc.get("WHATSAPP_MCP_ALLOWED_RECIPIENTS"), ",") {
		jid := strings.TrimSpace(entry)
		if policyJIDPattern.MatchString(jid) && !seen[jid] {
			seen[jid] = true
			out = append(out, jid)
		}
	}
	sort.Strings(out)
	return out
}

func setAllowedList(doc *envDocument, list []string) error {
	seen := make(map[string]bool, len(list))
	clean := make([]string, 0, len(list))
	for _, jid := range list {
		if policyJIDPattern.MatchString(jid) && !seen[jid] {
			seen[jid] = true
			clean = append(clean, jid)
		}
	}
	sort.Strings(clean)
	return doc.set("WHATSAPP_MCP_ALLOWED_RECIPIENTS", strings.Join(clean, ","))
}

func addAllowedRecipientToFile(envPath, rawRecipient string) (string, error) {
	jid, err := normalizeRecipient(rawRecipient)
	if err != nil {
		return "", err
	}
	doc, err := loadEnvDocument(envPath, true)
	if err != nil {
		return "", err
	}
	allowed := parseAllowedList(doc)
	allowed = append(allowed, jid)
	if err := setAllowedList(doc, allowed); err != nil {
		return "", err
	}
	if err := doc.writeAtomic(envPath); err != nil {
		return "", err
	}
	return jid, nil
}

type policySummary struct {
	Command               string          `json:"command"`
	EnvFile               string          `json:"env_file"`
	BridgeTokenConfigured bool            `json:"bridge_token_configured"`
	ApprovalQueue         bool            `json:"approval_queue"`
	Notify                bool            `json:"notify"`
	MediaSendDir          string          `json:"media_send_dir,omitempty"`
	Capabilities          map[string]bool `json:"capabilities"`
	AllowedRecipients     []string        `json:"allowed_recipients"`
}

func buildPolicySummary(cmd, envPath string, doc *envDocument) policySummary {
	caps := make(map[string]bool, 9)
	for _, name := range []string{"text", "reactions", "edit", "revoke", "mark-read", "group-info", "profile-picture", "media-download", "media-send"} {
		caps[name] = doc.get(capabilityEnvKeys[name]) == "1"
	}
	allowed := parseAllowedList(doc)
	if allowed == nil {
		allowed = []string{}
	}
	return policySummary{
		Command:               cmd,
		EnvFile:               envPath,
		BridgeTokenConfigured: validBridgeToken(doc.get("WHATSAPP_MCP_BRIDGE_TOKEN")),
		ApprovalQueue:         doc.get("WHATSAPP_MCP_APPROVAL_QUEUE") == "1",
		Notify:                doc.get("WHATSAPP_MCP_NOTIFY") != "0",
		MediaSendDir:          doc.get("WHATSAPP_MCP_MEDIA_SEND_DIR"),
		Capabilities:          caps,
		AllowedRecipients:     allowed,
	}
}

func reorderFlagsFirst(args []string, valueFlags map[string]bool) []string {
	var flagsPart, posPart []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			posPart = append(posPart, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			flagsPart = append(flagsPart, arg)
			if !strings.Contains(arg, "=") {
				name := strings.TrimLeft(arg, "-")
				if valueFlags[name] && i+1 < len(args) {
					i++
					flagsPart = append(flagsPart, args[i])
				}
			}
			continue
		}
		posPart = append(posPart, arg)
	}
	return append(flagsPart, posPart...)
}

func runPolicy(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("policy requires a subcommand: show, init, enable, disable, allow, disallow, clear-allowed")
	}
	sub := args[0]
	flags := newFlagSet("policy " + sub)
	envFileFlag := flags.String("env-file", "", "policy env file path")
	dataDirFlag := flags.String("data-dir", "", "WhatsApp data directory")
	mediaDirFlag := flags.String("media-dir", "", "override media send directory")
	reordered := reorderFlagsFirst(args[1:], map[string]bool{"env-file": true, "data-dir": true, "media-dir": true})
	if err := flags.Parse(reordered); err != nil {
		return errInvalidFlags
	}
	envPath, err := resolvePolicyEnvFile(*envFileFlag)
	if err != nil {
		return err
	}

	switch sub {
	case "show":
		if flags.NArg() != 0 {
			return errInvalidFlags
		}
		doc, err := loadEnvDocument(envPath, true)
		if err != nil {
			return err
		}
		return writeAudit(stdout, buildPolicySummary("policy show", envPath, doc))

	case "init":
		if flags.NArg() != 0 {
			return errInvalidFlags
		}
		doc, err := loadEnvDocument(envPath, true)
		if err != nil {
			return err
		}
		if doc.get("WHATSAPP_MCP_DATA_DIR") == "" {
			dataDir, err := resolveDefaultDataDir(*dataDirFlag, doc)
			if err != nil {
				return err
			}
			if err := doc.set("WHATSAPP_MCP_DATA_DIR", dataDir); err != nil {
				return err
			}
		}
		if _, err := ensureBridgeToken(doc); err != nil {
			return err
		}
		if err := doc.writeAtomic(envPath); err != nil {
			return err
		}
		return writeAudit(stdout, buildPolicySummary("policy init", envPath, doc))

	case "enable", "disable":
		if flags.NArg() == 0 {
			return fmt.Errorf("policy %s requires at least one capability (or 'full')", sub)
		}
		enable := sub == "enable"
		doc, err := loadEnvDocument(envPath, enable)
		if err != nil {
			return err
		}
		val := "0"
		if enable {
			val = "1"
		}
		needMediaDir := false
		for _, rawCap := range flags.Args() {
			capName := strings.ToLower(strings.TrimSpace(rawCap))
			if capName == "full" || capName == "all" {
				for _, item := range fullCapabilities {
					if err := doc.set(capabilityEnvKeys[item], val); err != nil {
						return err
					}
				}
				if enable {
					needMediaDir = true
				}
				continue
			}
			envKey, ok := capabilityEnvKeys[capName]
			if !ok {
				return fmt.Errorf("unknown capability %q", rawCap)
			}
			if err := doc.set(envKey, val); err != nil {
				return err
			}
			if enable && capName == "media-send" {
				needMediaDir = true
			}
		}
		if enable {
			if doc.get("WHATSAPP_MCP_DATA_DIR") == "" {
				if dataDir, derr := resolveDefaultDataDir(*dataDirFlag, doc); derr == nil {
					_ = doc.set("WHATSAPP_MCP_DATA_DIR", dataDir)
				}
			}
			if _, err := ensureBridgeToken(doc); err != nil {
				return err
			}
			if *mediaDirFlag != "" {
				if err := doc.set("WHATSAPP_MCP_MEDIA_SEND_DIR", strings.TrimSpace(*mediaDirFlag)); err != nil {
					return err
				}
				needMediaDir = true
			}
			if needMediaDir {
				if _, err := ensureMediaOutboxDir(doc, *dataDirFlag); err != nil {
					return err
				}
			}
		}
		if err := doc.writeAtomic(envPath); err != nil {
			return err
		}
		return writeAudit(stdout, buildPolicySummary("policy "+sub, envPath, doc))

	case "allow":
		if flags.NArg() == 0 {
			return errors.New("policy allow requires one or more JIDs or phone numbers")
		}
		doc, err := loadEnvDocument(envPath, true)
		if err != nil {
			return err
		}
		allowed := parseAllowedList(doc)
		for _, raw := range flags.Args() {
			jid, err := normalizeRecipient(raw)
			if err != nil {
				return err
			}
			allowed = append(allowed, jid)
		}
		if err := setAllowedList(doc, allowed); err != nil {
			return err
		}
		if err := doc.writeAtomic(envPath); err != nil {
			return err
		}
		return writeAudit(stdout, buildPolicySummary("policy allow", envPath, doc))

	case "disallow":
		if flags.NArg() == 0 {
			return errors.New("policy disallow requires one or more JIDs or phone numbers")
		}
		doc, err := loadEnvDocument(envPath, false)
		if err != nil {
			return err
		}
		remove := make(map[string]bool)
		for _, raw := range flags.Args() {
			jid, err := normalizeRecipient(raw)
			if err != nil {
				return err
			}
			remove[jid] = true
		}
		var kept []string
		for _, jid := range parseAllowedList(doc) {
			if !remove[jid] {
				kept = append(kept, jid)
			}
		}
		if err := setAllowedList(doc, kept); err != nil {
			return err
		}
		if err := doc.writeAtomic(envPath); err != nil {
			return err
		}
		return writeAudit(stdout, buildPolicySummary("policy disallow", envPath, doc))

	case "clear-allowed":
		if flags.NArg() != 0 {
			return errInvalidFlags
		}
		doc, err := loadEnvDocument(envPath, false)
		if err != nil {
			return err
		}
		if err := setAllowedList(doc, nil); err != nil {
			return err
		}
		if err := doc.writeAtomic(envPath); err != nil {
			return err
		}
		return writeAudit(stdout, buildPolicySummary("policy clear-allowed", envPath, doc))

	default:
		return fmt.Errorf("unknown policy subcommand %q", sub)
	}
}
