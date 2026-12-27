package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

var (
	errInvalidFlags = errors.New("invalid command flags")
	errUnavailable  = errors.New("the requested data is unavailable")
	errOutput       = errors.New("the output path is not writable")
	errUnsafeMedia  = errors.New("media contains a symlink or non-regular file")
	errPlanChanged  = errors.New("media changed after the dry run; run it again")
	errConfirm      = errors.New("confirmation token does not match")
	errRestore      = errors.New("restore verification failed")
)

type exportFilters struct {
	chatJID string
	after   *time.Time
	before  *time.Time
}

type exportMessage struct {
	ID            string `json:"id"`
	ChatJID       string `json:"chat_jid"`
	Sender        string `json:"sender,omitempty"`
	Content       string `json:"content"`
	Timestamp     string `json:"timestamp"`
	IsFromMe      bool   `json:"is_from_me"`
	MediaType     string `json:"media_type,omitempty"`
	Filename      string `json:"filename,omitempty"`
	URL           string `json:"url,omitempty"`
	MediaKey      []byte `json:"media_key,omitempty"`
	FileSHA256    []byte `json:"file_sha256,omitempty"`
	FileEncSHA256 []byte `json:"file_enc_sha256,omitempty"`
	FileLength    int64  `json:"file_length,omitempty"`
	DirectPath    string `json:"direct_path,omitempty"`
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "whatsapp-ops: missing command")
		return 2
	}
	var err error
	switch args[0] {
	case "export":
		err = runExport(args[1:], stdout)
	case "prune-media":
		err = runPruneMedia(args[1:], stdout)
	case "backup":
		err = runBackup(args[1:], stdout)
	case "restore-verify":
		err = runRestoreVerify(args[1:], stdout)
	case "policy":
		err = runPolicy(args[1:], stdout)
	case "pending":
		err = runPending(args[1:], stdout)
	case "approve":
		err = runApprove(args[1:], stdout)
	case "deny":
		err = runDeny(args[1:], stdout)
	case "doctor":
		err = runDoctor(args[1:], stdout)
	default:
		err = errors.New("unknown command")
	}
	if err != nil {
		fmt.Fprintf(stderr, "whatsapp-ops: %v\n", err)
		return 1
	}
	return 0
}

func newFlagSet(name string) *flag.FlagSet {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	return flags
}

func decodeTimeBound(value string) (*time.Time, error) {
	if value == "" {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return nil, errors.New("time bounds must be RFC3339")
	}
	parsed = parsed.UTC()
	return &parsed, nil
}

func resolveDataDir(value string) (string, error) {
	if value == "" {
		value = os.Getenv("WHATSAPP_MCP_DATA_DIR")
	}
	if value == "" {
		return "", errors.New("data directory is required (--data-dir or WHATSAPP_MCP_DATA_DIR)")
	}
	absolute, err := filepath.Abs(value)
	if err != nil {
		return "", errUnavailable
	}
	info, err := os.Lstat(absolute)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errUnavailable
	}
	return absolute, nil
}

func sqliteFileURI(path, query string) string {
	absolute, _ := filepath.Abs(path)
	parsed := url.URL{Path: filepath.ToSlash(absolute), RawQuery: query}
	return "file:" + parsed.EscapedPath() + "?" + parsed.RawQuery
}

func openReadOnlyDB(path string) (*sql.DB, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errUnavailable
	}
	db, err := sql.Open("sqlite3", sqliteFileURI(path, "mode=ro&_busy_timeout=5000"))
	if err != nil {
		return nil, errUnavailable
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, errUnavailable
	}
	return db, nil
}

func writeAudit(w io.Writer, value any) error {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return errors.New("could not write audit summary")
	}
	return nil
}

func isWithin(path, dir string) bool {
	relative, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return relative != ".." && !strings.HasPrefix(relative, ".."+string(os.PathSeparator))
}

func validateOutputPath(dataDir, output string) (string, error) {
	if output == "" {
		return "", errors.New("--output is required")
	}
	absolute, err := filepath.Abs(output)
	if err != nil {
		return "", errOutput
	}
	if _, err := os.Lstat(absolute); err == nil {
		return "", errors.New("output already exists")
	} else if !os.IsNotExist(err) {
		return "", errOutput
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(absolute))
	if err != nil {
		return "", errOutput
	}
	parentInfo, err := os.Stat(parent)
	if err != nil || !parentInfo.IsDir() {
		return "", errOutput
	}
	canonical := filepath.Join(parent, filepath.Base(absolute))
	resolvedDataDir, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return "", errUnavailable
	}
	if isWithin(canonical, resolvedDataDir) {
		return "", errors.New("output must be outside the source data directory")
	}
	return canonical, nil
}

func runExport(args []string, stdout io.Writer) error {
	flags := newFlagSet("export")
	dataDirFlag := flags.String("data-dir", "", "source data directory")
	outputFlag := flags.String("output", "", "JSONL output path")
	chatJIDFlag := flags.String("chat-jid", "", "optional chat JID filter")
	afterFlag := flags.String("after", "", "optional inclusive RFC3339 lower bound")
	beforeFlag := flags.String("before", "", "optional exclusive RFC3339 upper bound")
	dryRunFlag := flags.Bool("dry-run", false, "count without writing")
	if err := flags.Parse(args); err != nil {
		return errInvalidFlags
	}
	if flags.NArg() != 0 {
		return errInvalidFlags
	}
	if !*dryRunFlag && *outputFlag == "" {
		return errors.New("--output is required unless --dry-run is set")
	}
	after, err := decodeTimeBound(*afterFlag)
	if err != nil {
		return err
	}
	before, err := decodeTimeBound(*beforeFlag)
	if err != nil {
		return err
	}
	if after != nil && before != nil && after.After(*before) {
		return errors.New("--after must not be later than --before")
	}
	dataDir, err := resolveDataDir(*dataDirFlag)
	if err != nil {
		return err
	}
	outputPath := ""
	if !*dryRunFlag {
		outputPath, err = validateOutputPath(dataDir, *outputFlag)
		if err != nil {
			return err
		}
	}

	db, err := openReadOnlyDB(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	filters := exportFilters{chatJID: *chatJIDFlag, after: after, before: before}

	if *dryRunFlag {
		counts, err := exportMessages(context.Background(), db, filters, nil)
		if err != nil {
			return err
		}
		return writeAudit(stdout, struct {
			Command         string `json:"command"`
			DryRun          bool   `json:"dry_run"`
			Chats           int    `json:"chats"`
			Messages        int    `json:"messages"`
			SessionExcluded bool   `json:"session_excluded"`
		}{"export", true, counts.chats, counts.messages, true})
	}

	temp, err := os.CreateTemp(filepath.Dir(outputPath), ".whatsapp-ops-export-*")
	if err != nil {
		return errOutput
	}
	tempPath := temp.Name()
	cleanup := func() {
		_ = temp.Close()
		_ = os.Remove(tempPath)
	}
	defer cleanup()

	encoder := json.NewEncoder(temp)
	encoder.SetEscapeHTML(false)
	counts, err := exportMessages(context.Background(), db, filters, func(message exportMessage) error {
		return encoder.Encode(message)
	})
	if err != nil {
		return err
	}
	if err := temp.Chmod(0600); err != nil {
		return errOutput
	}
	if err := temp.Sync(); err != nil {
		return errOutput
	}
	if err := temp.Close(); err != nil {
		return errOutput
	}
	if err := os.Link(tempPath, outputPath); err != nil {
		return errors.New("could not create the output file")
	}
	if err := syncDir(filepath.Dir(outputPath)); err != nil {
		return errOutput
	}
	if err := os.Remove(tempPath); err != nil {
		return errOutput
	}
	return writeAudit(stdout, struct {
		Command         string `json:"command"`
		DryRun          bool   `json:"dry_run"`
		Chats           int    `json:"chats"`
		Messages        int    `json:"messages"`
		SessionExcluded bool   `json:"session_excluded"`
	}{"export", false, counts.chats, counts.messages, true})
}

type exportCounts struct {
	chats    int
	messages int
}

func exportMessages(ctx context.Context, db *sql.DB, filters exportFilters, emit func(exportMessage) error) (exportCounts, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, chat_jid, sender, content, timestamp,
		is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256,
		file_length, direct_path FROM messages ORDER BY timestamp, chat_jid, id`)
	if err != nil {
		return exportCounts{}, errUnavailable
	}
	defer rows.Close()
	counts := exportCounts{}
	seenChats := make(map[string]struct{})
	for rows.Next() {
		var (
			id, chatJID, sender, content, timestamp sql.NullString
			isFromMe                                sql.NullBool
			mediaType, filename, url, directPath    sql.NullString
			mediaKey, fileSHA256, fileEncSHA256     []byte
			fileLength                              sql.NullInt64
		)
		if err := rows.Scan(&id, &chatJID, &sender, &content, &timestamp, &isFromMe,
			&mediaType, &filename, &url, &mediaKey, &fileSHA256, &fileEncSHA256,
			&fileLength, &directPath); err != nil {
			return exportCounts{}, errors.New("could not read messages")
		}
		if !id.Valid || !chatJID.Valid || !timestamp.Valid {
			return exportCounts{}, errors.New("message row is missing required fields")
		}
		if filters.chatJID != "" && chatJID.String != filters.chatJID {
			continue
		}
		parsed, err := parseStoredTimestamp(timestamp.String)
		if err != nil {
			return exportCounts{}, errors.New("stored message timestamp is invalid")
		}
		if filters.after != nil && parsed.Before(*filters.after) {
			continue
		}
		if filters.before != nil && !parsed.Before(*filters.before) {
			continue
		}
		message := exportMessage{
			ID:            id.String,
			ChatJID:       chatJID.String,
			Sender:        sender.String,
			Content:       content.String,
			Timestamp:     parsed.Format(time.RFC3339Nano),
			IsFromMe:      isFromMe.Bool,
			MediaType:     mediaType.String,
			Filename:      filename.String,
			URL:           url.String,
			MediaKey:      mediaKey,
			FileSHA256:    fileSHA256,
			FileEncSHA256: fileEncSHA256,
			FileLength:    fileLength.Int64,
			DirectPath:    directPath.String,
		}
		if emit != nil {
			if err := emit(message); err != nil {
				return exportCounts{}, errors.New("could not write export")
			}
		}
		counts.messages++
		seenChats[chatJID.String] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return exportCounts{}, errUnavailable
	}
	counts.chats = len(seenChats)
	return counts, nil
}

func parseStoredTimestamp(value string) (time.Time, error) {
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05 -0700 MST",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed.UTC(), nil
		}
	}
	return time.Time{}, errors.New("invalid timestamp")
}

type pruneFile struct {
	relative string
	size     int64
	mtime    time.Time
	inode    uint64
}

func fileInode(info os.FileInfo) (uint64, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(stat.Ino), true
}

type pruneAudit struct {
	Command           string `json:"command"`
	DryRun            bool   `json:"dry_run"`
	Applied           bool   `json:"applied"`
	Files             int    `json:"files"`
	Bytes             int64  `json:"bytes"`
	ConfirmationToken string `json:"confirmation_token,omitempty"`
	RemovedFiles      int    `json:"removed_files"`
	RemovedBytes      int64  `json:"removed_bytes"`
	RemovedDirs       int    `json:"removed_dirs"`
	SessionExcluded   bool   `json:"session_excluded"`
}

func runPruneMedia(args []string, stdout io.Writer) error {
	flags := newFlagSet("prune-media")
	dataDirFlag := flags.String("data-dir", "", "source data directory")
	maxAgeFlag := flags.Duration("max-age", 0, "delete files older than this duration")
	maxBytesFlag := flags.Int64("max-bytes", 0, "keep at most this many bytes")
	applyFlag := flags.Bool("apply", false, "delete the planned files")
	confirmFlag := flags.String("confirm", "", "confirmation token from the dry run")
	if err := flags.Parse(args); err != nil {
		return errInvalidFlags
	}
	if flags.NArg() != 0 {
		return errInvalidFlags
	}
	if *maxAgeFlag < 0 || *maxBytesFlag < 0 {
		return errors.New("retention bounds must not be negative")
	}
	if *maxAgeFlag == 0 && *maxBytesFlag == 0 {
		return errors.New("set --max-age or --max-bytes")
	}
	dataDir, err := resolveDataDir(*dataDirFlag)
	if err != nil {
		return err
	}
	root, err := openMediaRoot(dataDir)
	if err != nil {
		return err
	}
	defer root.Close()
	files, err := scanMedia(root)
	if err != nil {
		return err
	}
	plan, totalBytes := selectPrunePlan(files, *maxAgeFlag, *maxBytesFlag, time.Now())
	token := pruneToken(root.Name(), plan, totalBytes)
	audit := pruneAudit{
		Command: "prune-media", DryRun: !*applyFlag, Applied: false,
		Files: len(plan), Bytes: totalBytes, ConfirmationToken: token,
		SessionExcluded: true,
	}
	if !*applyFlag {
		return writeAudit(stdout, audit)
	}
	if *confirmFlag == "" || subtle.ConstantTimeCompare([]byte(token), []byte(*confirmFlag)) != 1 {
		return errConfirm
	}
	for _, file := range plan {
		info, err := root.Lstat(file.relative)
		if err != nil {
			return errPlanChanged
		}
		currentInode, ok := fileInode(info)
		if !ok || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() ||
			info.Size() != file.size || !info.ModTime().Equal(file.mtime) ||
			currentInode != file.inode {
			return errPlanChanged
		}
	}
	for _, file := range plan {
		if err := root.Remove(file.relative); err != nil {
			return errors.New("could not remove a planned media file")
		}
		audit.RemovedFiles++
		audit.RemovedBytes += file.size
	}
	audit.RemovedDirs = removeEmptyMediaDirs(root, plan)
	audit.DryRun = false
	audit.Applied = true
	if audit.RemovedFiles != audit.Files || audit.RemovedBytes != audit.Bytes {
		return errors.New("prune result does not match the dry-run plan")
	}
	return writeAudit(stdout, audit)
}

func openMediaRoot(dataDir string) (*os.Root, error) {
	mediaPath := filepath.Join(dataDir, "media")
	info, err := os.Lstat(mediaPath)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("media directory is unavailable")
	}
	root, err := os.OpenRoot(mediaPath)
	if err != nil {
		return nil, errors.New("media directory is unavailable")
	}
	return root, nil
}

func scanMedia(root *os.Root) ([]pruneFile, error) {
	files := make([]pruneFile, 0)
	err := fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return errUnsafeMedia
		}
		if path == "." {
			return nil
		}
		info, err := root.Lstat(path)
		if err != nil {
			return errUnsafeMedia
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errUnsafeMedia
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return errUnsafeMedia
		}
		inode, ok := fileInode(info)
		if !ok {
			return errUnsafeMedia
		}
		files = append(files, pruneFile{relative: path, size: info.Size(), mtime: info.ModTime(), inode: inode})
		return nil
	})
	if err != nil {
		return nil, errUnsafeMedia
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].mtime.Equal(files[j].mtime) {
			return files[i].relative < files[j].relative
		}
		return files[i].mtime.Before(files[j].mtime)
	})
	return files, nil
}

func selectPrunePlan(files []pruneFile, maxAge time.Duration, maxBytes int64, now time.Time) ([]pruneFile, int64) {
	selected := make([]pruneFile, 0)
	remaining := make([]pruneFile, 0, len(files))
	cutoff := now.Add(-maxAge)
	for _, file := range files {
		if maxAge > 0 && file.mtime.Before(cutoff) {
			selected = append(selected, file)
			continue
		}
		remaining = append(remaining, file)
	}
	var remainingBytes int64
	for _, file := range remaining {
		remainingBytes += file.size
	}
	if maxBytes > 0 {
		for _, file := range remaining {
			if remainingBytes <= maxBytes {
				break
			}
			selected = append(selected, file)
			remainingBytes -= file.size
		}
	}
	var total int64
	for _, file := range selected {
		total += file.size
	}
	return selected, total
}

func pruneToken(scope string, plan []pruneFile, totalBytes int64) string {
	hash := sha256.New()
	fmt.Fprintf(hash, "prune-media-v2\x00%s\x00%d\x00%d\x00", scope, len(plan), totalBytes)
	for _, file := range plan {
		fmt.Fprintf(hash, "%s\x00%d\x00%d\x00%d\x00", filepath.ToSlash(file.relative), file.size, file.mtime.UnixNano(), file.inode)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func removeEmptyMediaDirs(root *os.Root, plan []pruneFile) int {
	seen := make(map[string]struct{})
	for _, file := range plan {
		dir := filepath.Dir(file.relative)
		for dir != "." && dir != string(os.PathSeparator) {
			seen[dir] = struct{}{}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	dirs := make([]string, 0, len(seen))
	for dir := range seen {
		dirs = append(dirs, dir)
	}
	sort.Slice(dirs, func(i, j int) bool {
		return strings.Count(dirs[i], string(os.PathSeparator)) > strings.Count(dirs[j], string(os.PathSeparator))
	})
	removed := 0
	for _, dir := range dirs {
		if err := root.Remove(dir); err == nil {
			removed++
		}
	}
	return removed
}

type dbSummary struct {
	userVersion int
	chats       int
	messages    int
}

func readDBSummary(path string) (dbSummary, error) {
	db, err := openReadOnlyDB(path)
	if err != nil {
		return dbSummary{}, err
	}
	defer db.Close()
	var summary dbSummary
	if err := db.QueryRow("PRAGMA user_version").Scan(&summary.userVersion); err != nil {
		return dbSummary{}, errUnavailable
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM chats").Scan(&summary.chats); err != nil {
		return dbSummary{}, errUnavailable
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM messages").Scan(&summary.messages); err != nil {
		return dbSummary{}, errUnavailable
	}
	return summary, nil
}

func runBackup(args []string, stdout io.Writer) error {
	flags := newFlagSet("backup")
	dataDirFlag := flags.String("data-dir", "", "source data directory")
	outputFlag := flags.String("output", "", "backup output path")
	if err := flags.Parse(args); err != nil {
		return errInvalidFlags
	}
	if flags.NArg() != 0 {
		return errInvalidFlags
	}
	if *outputFlag == "" {
		return errors.New("--output is required")
	}
	dataDir, err := resolveDataDir(*dataDirFlag)
	if err != nil {
		return err
	}
	outputPath, err := validateOutputPath(dataDir, *outputFlag)
	if err != nil {
		return err
	}
	sourcePath := filepath.Join(dataDir, "messages.db")
	info, err := os.Lstat(sourcePath)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return errUnavailable
	}
	tempDir, err := os.MkdirTemp(filepath.Dir(outputPath), ".whatsapp-ops-backup-*")
	if err != nil {
		return errOutput
	}
	defer func() { _ = os.RemoveAll(tempDir) }()
	if err := os.Chmod(tempDir, 0700); err != nil {
		return errOutput
	}
	tempPath := filepath.Join(tempDir, "messages.db")
	if err := vacuumInto(sourcePath, tempPath); err != nil {
		return err
	}
	if err := os.Chmod(tempPath, 0600); err != nil {
		return errOutput
	}
	if err := syncFile(tempPath); err != nil {
		return errOutput
	}
	summary, err := readDBSummary(tempPath)
	if err != nil {
		return err
	}
	if err := os.Link(tempPath, outputPath); err != nil {
		return errors.New("could not create the backup file")
	}
	if err := syncDir(filepath.Dir(outputPath)); err != nil {
		return errOutput
	}
	return writeAudit(stdout, struct {
		Command         string `json:"command"`
		UserVersion     int    `json:"user_version"`
		Chats           int    `json:"chats"`
		Messages        int    `json:"messages"`
		SessionExcluded bool   `json:"session_excluded"`
	}{"backup", summary.userVersion, summary.chats, summary.messages, true})
}

func vacuumInto(sourcePath, destinationPath string) error {
	db, err := openReadOnlyDB(sourcePath)
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.ExecContext(context.Background(), "VACUUM INTO ?", destinationPath); err != nil {
		return errors.New("could not create a consistent messages backup")
	}
	return nil
}

func syncFile(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	return file.Sync()
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func runRestoreVerify(args []string, stdout io.Writer) error {
	flags := newFlagSet("restore-verify")
	backupFlag := flags.String("backup", "", "backup messages database")
	targetFlag := flags.String("target-dir", "", "fresh or empty restore target")
	sourceFlag := flags.String("source-data-dir", "", "optional source data directory to reconcile")
	if err := flags.Parse(args); err != nil {
		return errInvalidFlags
	}
	if flags.NArg() != 0 {
		return errInvalidFlags
	}
	if *backupFlag == "" || *targetFlag == "" {
		return errors.New("--backup and --target-dir are required")
	}
	backupPath, err := filepath.Abs(*backupFlag)
	if err != nil {
		return errUnavailable
	}
	info, err := os.Lstat(backupPath)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return errUnavailable
	}
	targetDir, err := filepath.Abs(*targetFlag)
	if err != nil {
		return errUnavailable
	}
	if err := prepareEmptyTarget(targetDir); err != nil {
		return err
	}
	targetRoot, err := os.OpenRoot(targetDir)
	if err != nil {
		return errRestore
	}
	defer targetRoot.Close()
	restoredPath := filepath.Join(targetDir, "messages.db")
	if err := copyRegularFile(backupPath, targetRoot, "messages.db"); err != nil {
		return err
	}
	if err := syncDir(targetDir); err != nil {
		return errRestore
	}
	if err := checkIntegrity(restoredPath); err != nil {
		return err
	}
	summary, err := readDBSummary(restoredPath)
	if err != nil {
		return errRestore
	}
	if summary.userVersion != 1 && summary.userVersion != 2 {
		return errors.New("backup uses an unsupported message schema version")
	}
	sourceReconciled := false
	if *sourceFlag != "" {
		sourceDataDir, err := resolveDataDir(*sourceFlag)
		if err != nil {
			return err
		}
		sourceSummary, err := readDBSummary(filepath.Join(sourceDataDir, "messages.db"))
		if err != nil {
			return err
		}
		if sourceSummary.chats != summary.chats || sourceSummary.messages != summary.messages {
			return errors.New("restored row counts do not match the source")
		}
		sourcePath := filepath.Join(sourceDataDir, "messages.db")
		sourceDigest, err := contentDigest(sourcePath)
		if err != nil {
			return err
		}
		restoredDigest, err := contentDigest(restoredPath)
		if err != nil {
			return err
		}
		if sourceDigest != restoredDigest {
			return errors.New("restored content digest does not match the source")
		}
		sourceReconciled = true
	}
	return writeAudit(stdout, struct {
		Command          string `json:"command"`
		IntegrityOK      bool   `json:"integrity_ok"`
		UserVersion      int    `json:"user_version"`
		Chats            int    `json:"chats"`
		Messages         int    `json:"messages"`
		SourceReconciled bool   `json:"source_reconciled"`
		SessionExcluded  bool   `json:"session_excluded"`
	}{"restore-verify", true, summary.userVersion, summary.chats, summary.messages, sourceReconciled, true})
}

func rejectSymlinkComponents(target string) error {
	clean := filepath.Clean(target)
	for current := clean; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return errors.New("target must not use a symlink path")
			}
		} else if !os.IsNotExist(err) {
			return errUnavailable
		}
		parent := filepath.Dir(current)
		if parent == current {
			return nil
		}
	}
}

func prepareEmptyTarget(target string) error {
	if err := rejectSymlinkComponents(target); err != nil {
		return err
	}
	info, err := os.Lstat(target)
	if err == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("target must be a directory")
		}
		entries, err := os.ReadDir(target)
		if err != nil {
			return errUnavailable
		}
		if len(entries) != 0 {
			return errors.New("target directory must be empty")
		}
		if err := os.Chmod(target, 0700); err != nil {
			return errRestore
		}
		return nil
	}
	if !os.IsNotExist(err) {
		return errUnavailable
	}
	if err := os.MkdirAll(target, 0700); err != nil {
		return errUnavailable
	}
	if err := os.Chmod(target, 0700); err != nil {
		return errRestore
	}
	return nil
}

func copyRegularFile(source string, root *os.Root, destination string) error {
	sourceFile, err := os.Open(source)
	if err != nil {
		return errUnavailable
	}
	defer sourceFile.Close()
	destinationFile, err := root.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errRestore
	}
	success := false
	defer func() {
		_ = destinationFile.Close()
		if !success {
			_ = root.Remove(destination)
		}
	}()
	if _, err := io.Copy(destinationFile, sourceFile); err != nil {
		return errRestore
	}
	if err := destinationFile.Chmod(0600); err != nil {
		return errRestore
	}
	if err := destinationFile.Sync(); err != nil {
		return errRestore
	}
	if err := destinationFile.Close(); err != nil {
		return errRestore
	}
	success = true
	return nil
}

func checkIntegrity(path string) error {
	db, err := openReadOnlyDB(path)
	if err != nil {
		return errRestore
	}
	defer db.Close()
	rows, err := db.Query("PRAGMA integrity_check")
	if err != nil {
		return errRestore
	}
	checked := 0
	for rows.Next() {
		var result string
		if err := rows.Scan(&result); err != nil || result != "ok" {
			rows.Close()
			return errors.New("restored database failed integrity_check")
		}
		checked++
	}
	if err := rows.Err(); err != nil || checked == 0 {
		rows.Close()
		return errors.New("restored database failed integrity_check")
	}
	if err := rows.Close(); err != nil {
		return errRestore
	}

	foreignRows, err := db.Query("PRAGMA foreign_key_check")
	if err != nil {
		return errRestore
	}
	defer foreignRows.Close()
	if foreignRows.Next() {
		return errors.New("restored database failed foreign_key_check")
	}
	if err := foreignRows.Err(); err != nil {
		return errRestore
	}
	return nil
}

func writeDigestValue(w io.Writer, value any) error {
	switch v := value.(type) {
	case nil:
		_, err := io.WriteString(w, "n;")
		return err
	case []byte:
		if _, err := fmt.Fprintf(w, "b%d:", len(v)); err != nil {
			return err
		}
		_, err := w.Write(v)
		return err
	case string:
		if _, err := fmt.Fprintf(w, "s%d:", len(v)); err != nil {
			return err
		}
		_, err := io.WriteString(w, v)
		return err
	default:
		_, err := fmt.Fprintf(w, "%T:%v;", v, v)
		return err
	}
}

func digestTable(db *sql.DB, w io.Writer, label, query string) error {
	rows, err := db.Query(query)
	if err != nil {
		return errUnavailable
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return errUnavailable
	}
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return errUnavailable
		}
		if _, err := fmt.Fprintf(w, "%s:%d;", label, len(columns)); err != nil {
			return err
		}
		for _, value := range values {
			if err := writeDigestValue(w, value); err != nil {
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return errUnavailable
	}
	return nil
}

func contentDigest(path string) (string, error) {
	db, err := openReadOnlyDB(path)
	if err != nil {
		return "", err
	}
	defer db.Close()
	var userVersion int
	if err := db.QueryRow("PRAGMA user_version").Scan(&userVersion); err != nil {
		return "", errUnavailable
	}
	messageColumns := "id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length"
	if userVersion >= 2 {
		messageColumns += ", direct_path"
	}
	digest := sha256.New()
	if err := digestTable(db, digest, "chats", "SELECT jid, name, last_message_time FROM chats ORDER BY jid"); err != nil {
		return "", err
	}
	if err := digestTable(db, digest,
		"messages",
		"SELECT "+messageColumns+" FROM messages ORDER BY chat_jid, id",
	); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}
