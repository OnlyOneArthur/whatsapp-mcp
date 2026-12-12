package main

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
)

func TestSessionStoreUpgradeOnCopy(t *testing.T) {
	// Synthetic v6 fixture: only the legacy tables used by v7–v16 or read below.
	origin := t.TempDir()
	t.Setenv("WHATSAPP_MCP_DATA_DIR", origin)
	dsn, err := storeDSN("whatsapp.db")
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	_, err = legacy.Exec(`
		CREATE TABLE whatsmeow_version (version INTEGER);
		INSERT INTO whatsmeow_version VALUES (6);
		CREATE TABLE whatsmeow_device (
			jid TEXT PRIMARY KEY, registration_id INTEGER, noise_key BLOB, identity_key BLOB,
			signed_pre_key BLOB, signed_pre_key_id INTEGER, signed_pre_key_sig BLOB,
			adv_key BLOB, adv_details BLOB, adv_account_sig BLOB, adv_account_sig_key BLOB,
			adv_device_sig BLOB, platform TEXT, business_name TEXT, push_name TEXT, facebook_uuid UUID
		);
		INSERT INTO whatsmeow_device VALUES (
			'12345:2@s.whatsapp.net', 42, zeroblob(32), zeroblob(32), zeroblob(32), 1, zeroblob(64),
			x'AABB', x'CC', zeroblob(64), zeroblob(32), zeroblob(64), 'fixture', '', 'Fixture', NULL
		);
		CREATE TABLE whatsmeow_contacts (
			our_jid TEXT, their_jid TEXT, first_name TEXT, full_name TEXT,
			push_name TEXT, business_name TEXT, PRIMARY KEY (our_jid, their_jid)
		);
		INSERT INTO whatsmeow_contacts VALUES ('12345:2@s.whatsapp.net', '67890@s.whatsapp.net',
			'Contact', 'Fixture Contact', '', '');
		CREATE TABLE whatsmeow_chat_settings (our_jid TEXT, chat_jid TEXT, PRIMARY KEY (our_jid, chat_jid));
		CREATE TABLE whatsmeow_privacy_tokens (our_jid TEXT, their_jid TEXT, token BLOB, timestamp INTEGER,
			PRIMARY KEY (our_jid, their_jid));
	`)
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	originalPath := filepath.Join(origin, "whatsapp.db")
	snapshot, err := os.ReadFile(originalPath)
	if err != nil {
		t.Fatal(err)
	}
	copyDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(copyDir, "whatsapp.db"), snapshot, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WHATSAPP_MCP_DATA_DIR", copyDir)
	copyDSN, err := storeDSN("whatsapp.db")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		func() {
			container, err := sqlstore.New(t.Context(), "sqlite3", copyDSN, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer container.Close()
			device, err := container.GetFirstDevice(t.Context())
			if err != nil || device.ID == nil || device.ID.String() != "12345:2@s.whatsapp.net" ||
				device.RegistrationID != 42 || !bytes.Equal(device.AdvSecretKey, []byte{0xaa, 0xbb}) {
				t.Fatalf("legacy device not preserved: %v", err)
			}
			contact, err := device.Contacts.GetContact(t.Context(), types.NewJID("67890", types.DefaultUserServer))
			if err != nil || contact.FullName != "Fixture Contact" {
				t.Fatalf("legacy contact not preserved: %v", err)
			}
		}()
	}
	upgraded, err := sql.Open("sqlite3", copyDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()
	var version int
	if err := upgraded.QueryRow("SELECT version FROM whatsmeow_version").Scan(&version); err != nil || version != 16 {
		t.Fatalf("copied store version = %d, want 16: %v", version, err)
	}
	if retained, err := os.ReadFile(originalPath); err != nil || !bytes.Equal(retained, snapshot) {
		t.Fatalf("rollback snapshot changed: %v", err)
	}
}
