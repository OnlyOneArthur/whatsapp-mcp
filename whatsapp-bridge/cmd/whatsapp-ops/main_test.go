package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

const sessionSentinel = "WHATSAPP_SESSION_SECRET_SENTINEL_9f3c"

func runCLI(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func newSyntheticDataDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "messages.db")
	db, err := sql.Open("sqlite3", "file:"+dbPath+"?_foreign_keys=on")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	schema := `
CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
CREATE TABLE messages (
 id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP,
 is_from_me BOOLEAN, media_type TEXT, filename TEXT, url TEXT, media_key BLOB,
 file_sha256 BLOB, file_enc_sha256 BLOB, file_length INTEGER, direct_path TEXT,
 PRIMARY KEY (id, chat_jid), FOREIGN KEY (chat_jid) REFERENCES chats(jid)
);
PRAGMA user_version = 2;`
	if _, err := db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO chats (jid, name, last_message_time) VALUES
		('chat1@s.whatsapp.net', 'Alice', '2026-01-01T11:00:00Z'),
		('group1@g.us', 'Group', '2026-01-01T12:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	rows := []struct {
		id, chat, sender, content, ts string
		fromMe                        int
	}{
		{"m1", "chat1@s.whatsapp.net", "alice", "hello one", "2026-01-01T10:00:00Z", 0},
		{"m2", "chat1@s.whatsapp.net", "me", "hello two", "2026-01-01T11:00:00Z", 1},
		{"m3", "group1@g.us", "bob", "group hello", "2026-01-01T12:00:00Z", 0},
	}
	for _, row := range rows {
		if _, err := db.Exec(`INSERT INTO messages
			(id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url,
			 media_key, file_sha256, file_enc_sha256, file_length, direct_path)
			VALUES (?, ?, ?, ?, ?, ?, '', '', '', NULL, NULL, NULL, NULL, NULL)`,
			row.id, row.chat, row.sender, row.content, row.ts, row.fromMe); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "whatsapp.db"), []byte(sessionSentinel), 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func decodeAudit(t *testing.T, output string) map[string]any {
	t.Helper()
	var got map[string]any
	decoder := json.NewDecoder(strings.NewReader(strings.TrimSpace(output)))
	if err := decoder.Decode(&got); err != nil {
		t.Fatalf("decode audit JSON %q: %v", output, err)
	}
	if decoder.More() {
		t.Fatalf("audit output has trailing JSON: %q", output)
	}
	return got
}

func assertAbsent(t *testing.T, text string, values ...string) {
	t.Helper()
	for _, value := range values {
		if value != "" && strings.Contains(text, value) {
			t.Fatalf("output leaked %q in %q", value, text)
		}
	}
}

func TestExportDryRunAndActualParity(t *testing.T) {
	dataDir := newSyntheticDataDir(t)
	outPath := filepath.Join(t.TempDir(), "export.jsonl")
	baseArgs := []string{
		"export", "--data-dir", dataDir,
		"--chat-jid", "chat1@s.whatsapp.net",
		"--after", "2026-01-01T10:30:00Z",
		"--before", "2026-01-01T11:30:00Z",
	}

	code, stdout, stderr := runCLI(t, append(baseArgs, "--dry-run")...)
	if code != 0 {
		t.Fatalf("dry-run exit %d, stderr %q", code, stderr)
	}
	dry := decodeAudit(t, stdout)
	if dry["dry_run"] != true || dry["messages"] != float64(1) || dry["chats"] != float64(1) {
		t.Fatalf("unexpected dry-run audit: %#v", dry)
	}
	if dry["session_excluded"] != true {
		t.Fatalf("dry-run did not assert session exclusion: %#v", dry)
	}
	assertAbsent(t, stdout+stderr, sessionSentinel, dataDir, outPath, "chat1@s.whatsapp.net", "hello two")

	code, stdout, stderr = runCLI(t, append(baseArgs, "--output", outPath)...)
	if code != 0 {
		t.Fatalf("export exit %d, stderr %q", code, stderr)
	}
	actual := decodeAudit(t, stdout)
	for _, key := range []string{"chats", "messages"} {
		if actual[key] != dry[key] {
			t.Fatalf("dry-run/actual mismatch %s: dry=%#v actual=%#v", key, dry, actual)
		}
	}
	if actual["dry_run"] != false {
		t.Fatalf("actual export did not mark dry_run false: %#v", actual)
	}
	assertAbsent(t, stdout+stderr, sessionSentinel, dataDir, outPath, "chat1@s.whatsapp.net", "hello two")
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected one JSONL row, got %d: %q", len(lines), raw)
	}
	var exported map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &exported); err != nil {
		t.Fatal(err)
	}
	if exported["id"] != "m2" || exported["content"] != "hello two" || exported["timestamp"] != "2026-01-01T11:00:00Z" {
		t.Fatalf("unexpected export row: %#v", exported)
	}
	info, err := os.Stat(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("export mode = %o", info.Mode().Perm())
	}
	if strings.Contains(string(raw), sessionSentinel) {
		t.Fatal("export copied the session database sentinel")
	}
}

func TestExportRefusals(t *testing.T) {
	dataDir := newSyntheticDataDir(t)
	inside := filepath.Join(dataDir, "export.jsonl")
	code, _, stderr := runCLI(t, "export", "--data-dir", dataDir, "--output", inside)
	if code == 0 {
		t.Fatal("export inside data dir unexpectedly succeeded")
	}
	if _, err := os.Stat(inside); !os.IsNotExist(err) {
		t.Fatalf("refused export created a file: %v", err)
	}
	assertAbsent(t, stderr, sessionSentinel, dataDir, inside)

	existing := filepath.Join(t.TempDir(), "existing.jsonl")
	if err := os.WriteFile(existing, []byte("keep me"), 0600); err != nil {
		t.Fatal(err)
	}
	code, _, stderr = runCLI(t, "export", "--data-dir", dataDir, "--output", existing)
	if code == 0 {
		t.Fatal("export overwrote an existing file")
	}
	raw, err := os.ReadFile(existing)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "keep me" {
		t.Fatalf("existing file changed: %q", raw)
	}
	assertAbsent(t, stderr, sessionSentinel, dataDir, existing)

	code, _, _ = runCLI(t, "export", "--data-dir", dataDir)
	if code == 0 {
		t.Fatal("export without output unexpectedly succeeded")
	}
}

func TestPruneMediaDryRunApplyParity(t *testing.T) {
	dataDir := t.TempDir()
	mediaDir := filepath.Join(dataDir, "media")
	oldPath := filepath.Join(mediaDir, "chatA", "messageOld", "old.bin")
	newPath := filepath.Join(mediaDir, "chatA", "messageNew", "new.bin")
	olderPath := filepath.Join(mediaDir, "chatB", "message2", "older.bin")
	for _, path := range []string{oldPath, newPath, olderPath} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(oldPath, bytes.Repeat([]byte("a"), 100), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newPath, bytes.Repeat([]byte("b"), 200), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(olderPath, bytes.Repeat([]byte("c"), 300), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := os.Chtimes(oldPath, now.Add(-48*time.Hour), now.Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(olderPath, now.Add(-72*time.Hour), now.Add(-72*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "messages.db"), []byte("not a database"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "whatsapp.db"), []byte(sessionSentinel), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"prune-media", "--data-dir", dataDir, "--max-age", "24h"}

	code, stdout, stderr := runCLI(t, args...)
	if code != 0 {
		t.Fatalf("dry-run exit %d, stderr %q", code, stderr)
	}
	dry := decodeAudit(t, stdout)
	if dry["dry_run"] != true || dry["files"] != float64(2) || dry["bytes"] != float64(400) {
		t.Fatalf("unexpected prune dry-run audit: %#v", dry)
	}
	token, ok := dry["confirmation_token"].(string)
	if !ok || token == "" {
		t.Fatalf("missing confirmation token: %#v", dry)
	}
	for _, path := range []string{oldPath, newPath, olderPath} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("dry-run removed %s: %v", path, err)
		}
	}
	assertAbsent(t, stdout+stderr, sessionSentinel, dataDir, "old.bin", "new.bin", "older.bin")

	code, stdout, stderr = runCLI(t, append(args, "--apply", "--confirm", "wrong")...)
	if code == 0 {
		t.Fatal("prune accepted a wrong confirmation token")
	}
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatalf("wrong confirmation removed a file: %v", err)
	}
	assertAbsent(t, stdout+stderr, sessionSentinel, dataDir, "old.bin")
	code, _, _ = runCLI(t, append(args, "--apply")...)
	if code == 0 {
		t.Fatal("prune applied without a confirmation token")
	}
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatalf("missing confirmation removed a file: %v", err)
	}

	code, stdout, stderr = runCLI(t, append(args, "--apply", "--confirm", token)...)
	if code != 0 {
		t.Fatalf("apply exit %d, stderr %q", code, stderr)
	}
	actual := decodeAudit(t, stdout)
	if actual["dry_run"] != false || actual["applied"] != true {
		t.Fatalf("unexpected apply audit: %#v", actual)
	}
	for _, key := range []string{"files", "bytes"} {
		if actual[key] != dry[key] {
			t.Fatalf("plan parity mismatch %s: dry=%#v actual=%#v", key, dry, actual)
		}
	}
	if actual["removed_files"] != float64(2) || actual["removed_bytes"] != float64(400) {
		t.Fatalf("unexpected removed counts: %#v", actual)
	}
	for _, path := range []string{oldPath, olderPath} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expected %s removed, got %v", path, err)
		}
	}
	if _, err := os.Stat(newPath); err != nil {
		t.Fatalf("new file was removed: %v", err)
	}
	for _, path := range []string{
		filepath.Join(mediaDir, "chatA", "messageOld"),
		filepath.Join(mediaDir, "chatB", "message2"),
		filepath.Join(mediaDir, "chatB"),
	} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expected empty directory %s removed, got %v", path, err)
		}
	}
	for _, path := range []string{
		filepath.Join(mediaDir, "chatA"),
		filepath.Join(mediaDir, "chatA", "messageNew"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("expected non-empty directory %s to remain: %v", path, err)
		}
	}
	for _, name := range []string{"messages.db", "whatsapp.db"} {
		if _, err := os.Stat(filepath.Join(dataDir, name)); err != nil {
			t.Fatalf("%s was touched: %v", name, err)
		}
	}
	assertAbsent(t, stdout+stderr, sessionSentinel, dataDir, "old.bin", "older.bin")
}

func TestPruneMediaMaxBytesUsesOldestFirst(t *testing.T) {
	dataDir := t.TempDir()
	mediaDir := filepath.Join(dataDir, "media", "chat")
	if err := os.MkdirAll(mediaDir, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	paths := []string{
		filepath.Join(mediaDir, "a.bin"),
		filepath.Join(mediaDir, "b.bin"),
		filepath.Join(mediaDir, "c.bin"),
	}
	sizes := []int{100, 200, 300}
	for i, path := range paths {
		if err := os.WriteFile(path, bytes.Repeat([]byte("x"), sizes[i]), 0600); err != nil {
			t.Fatal(err)
		}
		when := now.Add(time.Duration(i-3) * time.Hour)
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"prune-media", "--data-dir", dataDir, "--max-bytes", "350"}
	code, stdout, stderr := runCLI(t, args...)
	if code != 0 {
		t.Fatalf("dry-run exit %d, stderr %q", code, stderr)
	}
	dry := decodeAudit(t, stdout)
	if dry["files"] != float64(2) || dry["bytes"] != float64(300) {
		t.Fatalf("unexpected cap plan: %#v", dry)
	}
	token := dry["confirmation_token"].(string)
	code, stdout, stderr = runCLI(t, append(args, "--apply", "--confirm", token)...)
	if code != 0 {
		t.Fatalf("apply exit %d, stderr %q", code, stderr)
	}
	actual := decodeAudit(t, stdout)
	if actual["removed_files"] != float64(2) || actual["removed_bytes"] != float64(300) {
		t.Fatalf("unexpected cap result: %#v", actual)
	}
	if _, err := os.Stat(paths[0]); !os.IsNotExist(err) {
		t.Fatal("oldest file survived max-bytes pruning")
	}
	if _, err := os.Stat(paths[1]); !os.IsNotExist(err) {
		t.Fatal("second-oldest file survived max-bytes pruning")
	}
	if info, err := os.Stat(paths[2]); err != nil || info.Size() != 300 {
		t.Fatalf("newest file should remain: info=%v err=%v", info, err)
	}
	assertAbsent(t, stdout+stderr, sessionSentinel, dataDir, "a.bin", "b.bin")
}

func TestPruneMediaRefusesSymlinksAndSpecialFiles(t *testing.T) {
	dataDir := t.TempDir()
	mediaDir := filepath.Join(dataDir, "media")
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("do not touch"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(mediaDir, "chat"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(mediaDir, "chat", "escape")); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runCLI(t, "prune-media", "--data-dir", dataDir, "--max-age", "1h", "--apply", "--confirm", "anything")
	if code == 0 {
		t.Fatal("prune followed or ignored a symlink")
	}
	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("outside file changed: %v", err)
	}
	assertAbsent(t, stdout+stderr, outsideFile, "outside.txt", sessionSentinel)

	if err := os.Remove(filepath.Join(mediaDir, "chat", "escape")); err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(mediaDir, "chat", "fifo")
	if err := syscall.Mkfifo(fifoPath, 0600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = runCLI(t, "prune-media", "--data-dir", dataDir, "--max-age", "1h")
	if code == 0 {
		t.Fatal("prune accepted a non-regular file")
	}
	assertAbsent(t, stdout+stderr, "fifo", dataDir, sessionSentinel)
	if _, err := os.Stat(fifoPath); err != nil {
		t.Fatalf("fifo changed: %v", err)
	}
}

func TestBackupAndRestoreVerifyDrill(t *testing.T) {
	dataDir := newSyntheticDataDir(t)
	outDir := t.TempDir()
	backupPath := filepath.Join(outDir, "messages-backup.db")
	code, stdout, stderr := runCLI(t, "backup", "--data-dir", dataDir, "--output", backupPath)
	if code != 0 {
		t.Fatalf("backup exit %d, stderr %q", code, stderr)
	}
	audit := decodeAudit(t, stdout)
	if audit["user_version"] != float64(2) || audit["chats"] != float64(2) ||
		audit["messages"] != float64(3) || audit["session_excluded"] != true {
		t.Fatalf("unexpected backup audit: %#v", audit)
	}
	assertAbsent(t, stdout+stderr, sessionSentinel, dataDir, backupPath, "chat1@s.whatsapp.net", "hello one")
	info, err := os.Stat(backupPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("backup mode = %o", info.Mode().Perm())
	}
	raw, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), sessionSentinel) {
		t.Fatal("backup contains the session database sentinel")
	}
	assertDBRowCount(t, backupPath, 3)

	inside := filepath.Join(dataDir, "backup.db")
	code, _, stderr = runCLI(t, "backup", "--data-dir", dataDir, "--output", inside)
	if code == 0 {
		t.Fatal("backup inside the data directory unexpectedly succeeded")
	}
	if _, err := os.Stat(inside); !os.IsNotExist(err) {
		t.Fatalf("refused backup created a file: %v", err)
	}
	assertAbsent(t, stderr, sessionSentinel, dataDir, inside)

	existing := filepath.Join(outDir, "existing.db")
	if err := os.WriteFile(existing, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	code, _, _ = runCLI(t, "backup", "--data-dir", dataDir, "--output", existing)
	if code == 0 {
		t.Fatal("backup overwrote an existing file")
	}
	if got, err := os.ReadFile(existing); err != nil || string(got) != "keep" {
		t.Fatalf("existing backup changed: %q err=%v", got, err)
	}

	targetDir := filepath.Join(t.TempDir(), "restored")
	code, stdout, stderr = runCLI(t, "restore-verify", "--backup", backupPath, "--target-dir", targetDir, "--source-data-dir", dataDir)
	if code != 0 {
		t.Fatalf("restore exit %d, stderr %q", code, stderr)
	}
	restore := decodeAudit(t, stdout)
	if restore["integrity_ok"] != true || restore["user_version"] != float64(2) ||
		restore["chats"] != float64(2) || restore["messages"] != float64(3) ||
		restore["source_reconciled"] != true || restore["session_excluded"] != true {
		t.Fatalf("unexpected restore audit: %#v", restore)
	}
	assertAbsent(t, stdout+stderr, sessionSentinel, dataDir, backupPath, targetDir, "chat1@s.whatsapp.net", "hello one")
	targetInfo, err := os.Stat(targetDir)
	if err != nil {
		t.Fatal(err)
	}
	if targetInfo.Mode().Perm() != 0700 {
		t.Fatalf("target dir mode = %o", targetInfo.Mode().Perm())
	}
	restoredPath := filepath.Join(targetDir, "messages.db")
	restoredInfo, err := os.Stat(restoredPath)
	if err != nil {
		t.Fatal(err)
	}
	if restoredInfo.Mode().Perm() != 0600 {
		t.Fatalf("restored messages mode = %o", restoredInfo.Mode().Perm())
	}
	assertDBRowCount(t, restoredPath, 3)

	code, _, _ = runCLI(t, "restore-verify", "--backup", backupPath, "--target-dir", targetDir)
	if code == 0 {
		t.Fatal("restore accepted a non-empty target directory")
	}
	if got, err := os.ReadFile(restoredPath); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("non-empty target was modified: err=%v", err)
	}
}

func TestBackupRestoreRejectSourceMismatch(t *testing.T) {
	dataDir := newSyntheticDataDir(t)
	backupPath := filepath.Join(t.TempDir(), "backup.db")
	if code, _, stderr := runCLI(t, "backup", "--data-dir", dataDir, "--output", backupPath); code != 0 {
		t.Fatalf("backup failed: %s", stderr)
	}
	otherDir := newSyntheticDataDir(t)
	db, err := sql.Open("sqlite3", filepath.Join(otherDir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM messages WHERE id = 'm3'"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	code, _, _ := runCLI(t, "restore-verify", "--backup", backupPath, "--target-dir", filepath.Join(t.TempDir(), "target"), "--source-data-dir", otherDir)
	if code == 0 {
		t.Fatal("restore accepted mismatched source row counts")
	}
}

func TestRestoreVerifyAcceptsV1Backup(t *testing.T) {
	dataDir := newSyntheticDataDir(t)
	backupPath := filepath.Join(dataDir, "messages.db")
	db, err := sql.Open("sqlite3", backupPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ALTER TABLE messages DROP COLUMN direct_path; PRAGMA user_version = 1;"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	targetDir := filepath.Join(t.TempDir(), "restored-v1")
	code, stdout, stderr := runCLI(t, "restore-verify", "--backup", backupPath, "--target-dir", targetDir)
	if code != 0 {
		t.Fatalf("v1 restore exit %d, stderr %q", code, stderr)
	}
	audit := decodeAudit(t, stdout)
	if audit["integrity_ok"] != true || audit["user_version"] != float64(1) ||
		audit["chats"] != float64(2) || audit["messages"] != float64(3) {
		t.Fatalf("unexpected v1 restore audit: %#v", audit)
	}
	assertAbsent(t, stdout+stderr, sessionSentinel, dataDir, backupPath, targetDir, "chat1@s.whatsapp.net", "hello one")
}

func TestRestoreVerifyRejectsUnsupportedSchemaVersion(t *testing.T) {
	cases := []struct {
		name   string
		pragma string
	}{
		{"zero", "PRAGMA user_version = 0"},
		{"future", "PRAGMA user_version = 99"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := newSyntheticDataDir(t)
			backupPath := filepath.Join(dataDir, "messages.db")
			db, err := sql.Open("sqlite3", backupPath)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(tc.pragma); err != nil {
				db.Close()
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}

			code, stdout, stderr := runCLI(t, "restore-verify", "--backup", backupPath, "--target-dir", filepath.Join(t.TempDir(), "restored"))
			if code == 0 {
				t.Fatalf("restore accepted unsupported schema version: %s", stdout)
			}
			if !strings.Contains(stderr, "unsupported message schema version") {
				t.Fatalf("unexpected error: %q", stderr)
			}
			assertAbsent(t, stdout+stderr, sessionSentinel, dataDir, backupPath, "chat1@s.whatsapp.net", "hello one")
		})
	}
}

func assertDBRowCount(t *testing.T, path string, want int) {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var got int
	if err := db.QueryRow("SELECT COUNT(*) FROM messages").Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("message count = %d, want %d", got, want)
	}
}

func TestBackupRejectsSymlinkSourceDatabase(t *testing.T) {
	dataDir := newSyntheticDataDir(t)
	outside := filepath.Join(t.TempDir(), "outside.db")
	if err := os.Rename(filepath.Join(dataDir, "messages.db"), outside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dataDir, "messages.db")); err != nil {
		t.Fatal(err)
	}
	backupPath := filepath.Join(t.TempDir(), "backup.db")
	code, _, stderr := runCLI(t, "backup", "--data-dir", dataDir, "--output", backupPath)
	if code == 0 {
		t.Fatal("backup accepted a symlink source database")
	}
	if _, err := os.Stat(backupPath); !os.IsNotExist(err) {
		t.Fatalf("rejected backup created output: %v", err)
	}
	if !strings.Contains(stderr, "unavailable") {
		t.Fatalf("unexpected backup error: %q", stderr)
	}
}

func TestRestoreVerifyRejectsSameCountContentMutation(t *testing.T) {
	dataDir := newSyntheticDataDir(t)
	backupPath := filepath.Join(t.TempDir(), "backup.db")
	if code, _, stderr := runCLI(t, "backup", "--data-dir", dataDir, "--output", backupPath); code != 0 {
		t.Fatalf("backup failed: %s", stderr)
	}
	db, err := sql.Open("sqlite3", filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE messages SET content = 'tampered body' WHERE id = 'm1'"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := runCLI(t, "restore-verify", "--backup", backupPath, "--target-dir", filepath.Join(t.TempDir(), "restore"), "--source-data-dir", dataDir)
	if code == 0 {
		t.Fatal("restore accepted a same-row-count content mutation")
	}
	if !strings.Contains(stderr, "content digest") {
		t.Fatalf("unexpected restore error: %q", stderr)
	}
}

func TestRestoreVerifyRejectsForeignKeyViolation(t *testing.T) {
	dataDir := newSyntheticDataDir(t)
	backupPath := filepath.Join(t.TempDir(), "backup.db")
	if code, _, stderr := runCLI(t, "backup", "--data-dir", dataDir, "--output", backupPath); code != 0 {
		t.Fatalf("backup failed: %s", stderr)
	}
	db, err := sql.Open("sqlite3", backupPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url) VALUES ('bad', 'missing@g.us', 'x', 'bad', '2026-01-01T00:00:00Z', 0, '', '', '')"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := runCLI(t, "restore-verify", "--backup", backupPath, "--target-dir", filepath.Join(t.TempDir(), "restore"))
	if code == 0 {
		t.Fatal("restore accepted a foreign-key violation")
	}
	if !strings.Contains(stderr, "foreign_key_check") {
		t.Fatalf("unexpected restore error: %q", stderr)
	}
}

func TestRestoreVerifyRejectsSymlinkedTargetParent(t *testing.T) {
	dataDir := newSyntheticDataDir(t)
	backupPath := filepath.Join(t.TempDir(), "backup.db")
	if code, _, stderr := runCLI(t, "backup", "--data-dir", dataDir, "--output", backupPath); code != 0 {
		t.Fatalf("backup failed: %s", stderr)
	}
	realParent := t.TempDir()
	linkParent := filepath.Join(t.TempDir(), "linked-parent")
	if err := os.Symlink(realParent, linkParent); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(linkParent, "restore")
	code, _, stderr := runCLI(t, "restore-verify", "--backup", backupPath, "--target-dir", target)
	if code == 0 {
		t.Fatal("restore accepted a symlinked target parent")
	}
	if _, err := os.Stat(filepath.Join(realParent, "restore", "messages.db")); !os.IsNotExist(err) {
		t.Fatalf("restore wrote through a symlinked target parent: %v", err)
	}
	if !strings.Contains(stderr, "symlink") {
		t.Fatalf("unexpected restore error: %q", stderr)
	}
}

func TestPruneMediaRejectsSwappedInode(t *testing.T) {
	dataDir := t.TempDir()
	mediaDir := filepath.Join(dataDir, "media", "chat")
	if err := os.MkdirAll(mediaDir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(mediaDir, "target.bin")
	replacement := filepath.Join(mediaDir, "replacement.bin")
	if err := os.WriteFile(path, bytes.Repeat([]byte("a"), 100), 0600); err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
	args := []string{"prune-media", "--data-dir", dataDir, "--max-age", "1h"}
	code, stdout, stderr := runCLI(t, args...)
	if code != 0 {
		t.Fatalf("dry-run exit %d, stderr %q", code, stderr)
	}
	token := decodeAudit(t, stdout)["confirmation_token"].(string)
	if err := os.WriteFile(replacement, bytes.Repeat([]byte("b"), 100), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(replacement, when, when); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
	code, _, stderr = runCLI(t, append(args, "--apply", "--confirm", token)...)
	if code == 0 {
		t.Fatal("prune accepted a swapped-inode media file")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("swapped file was removed: %v", err)
	}
	if stderr == "" {
		t.Fatal("prune did not report rejection of the swapped file")
	}
}

func TestRestoreVerifyRejectsDirectPathMutation(t *testing.T) {
	dataDir := newSyntheticDataDir(t)
	backupPath := filepath.Join(t.TempDir(), "backup.db")
	if code, _, stderr := runCLI(t, "backup", "--data-dir", dataDir, "--output", backupPath); code != 0 {
		t.Fatalf("backup failed: %s", stderr)
	}
	db, err := sql.Open("sqlite3", backupPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE messages SET direct_path = '/tampered' WHERE id = 'm1'"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := runCLI(t, "restore-verify", "--backup", backupPath, "--target-dir", filepath.Join(t.TempDir(), "restore"), "--source-data-dir", dataDir)
	if code == 0 {
		t.Fatal("restore accepted a direct_path-only mutation")
	}
	if !strings.Contains(stderr, "content digest") {
		t.Fatalf("unexpected restore error: %q", stderr)
	}
}
