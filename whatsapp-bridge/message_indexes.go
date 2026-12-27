package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

const (
	messageIndexObjectName  = "idx_messages_chat_timestamp_id"
	messageChangesTableName = "mcp_changes_v1"
)

var (
	errMessageIndexSetup  = errors.New("message index schema setup failed")
	errMessageIndexSchema = errors.New("message index schema is incompatible")
)

const messageChangesTableSQL = `CREATE TABLE IF NOT EXISTS mcp_changes_v1 (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	chat_jid TEXT,
	message_id TEXT,
	nonce INTEGER NOT NULL DEFAULT(random())
)`

const messageIndexSQL = `CREATE INDEX IF NOT EXISTS idx_messages_chat_timestamp_id ON messages(chat_jid, timestamp, id)`

const mcpMsgInsertTriggerSQL = `CREATE TRIGGER IF NOT EXISTS mcp_msg_ai AFTER INSERT ON messages
BEGIN
	INSERT INTO mcp_changes_v1(chat_jid, message_id) VALUES (NEW.chat_jid, NEW.id);
END`

const mcpMsgUpdateTriggerSQL = `CREATE TRIGGER IF NOT EXISTS mcp_msg_au AFTER UPDATE ON messages
BEGIN
	INSERT INTO mcp_changes_v1(chat_jid, message_id) VALUES (OLD.chat_jid, OLD.id);
	INSERT INTO mcp_changes_v1(chat_jid, message_id) VALUES (NEW.chat_jid, NEW.id);
END`

const mcpMsgDeleteTriggerSQL = `CREATE TRIGGER IF NOT EXISTS mcp_msg_ad AFTER DELETE ON messages
BEGIN
	INSERT INTO mcp_changes_v1(chat_jid, message_id) VALUES (OLD.chat_jid, OLD.id);
END`

const mcpChatInsertTriggerSQL = `CREATE TRIGGER IF NOT EXISTS mcp_chat_ai AFTER INSERT ON chats
BEGIN
	INSERT INTO mcp_changes_v1(chat_jid, message_id) VALUES (NULL, NULL);
END`

const mcpChatUpdateTriggerSQL = `CREATE TRIGGER IF NOT EXISTS mcp_chat_au AFTER UPDATE ON chats
WHEN OLD.name IS NOT NEW.name OR OLD.jid IS NOT NEW.jid
BEGIN
	INSERT INTO mcp_changes_v1(chat_jid, message_id) VALUES (NULL, NULL);
END`

const mcpChatDeleteTriggerSQL = `CREATE TRIGGER IF NOT EXISTS mcp_chat_ad AFTER DELETE ON chats
BEGIN
	INSERT INTO mcp_changes_v1(chat_jid, message_id) VALUES (NULL, NULL);
END`

const mcpTrimTriggerSQL = `CREATE TRIGGER IF NOT EXISTS mcp_trim_ai AFTER INSERT ON mcp_changes_v1
WHEN NEW.seq % 256 = 0
BEGIN
	DELETE FROM mcp_changes_v1 WHERE seq <= NEW.seq - 4096;
END`

type messageIndexTriggerSpec struct {
	name       string
	table      string
	definition string
}

var messageIndexTriggers = []messageIndexTriggerSpec{
	{name: "mcp_msg_ai", table: "messages", definition: mcpMsgInsertTriggerSQL},
	{name: "mcp_msg_au", table: "messages", definition: mcpMsgUpdateTriggerSQL},
	{name: "mcp_msg_ad", table: "messages", definition: mcpMsgDeleteTriggerSQL},
	{name: "mcp_chat_ai", table: "chats", definition: mcpChatInsertTriggerSQL},
	{name: "mcp_chat_au", table: "chats", definition: mcpChatUpdateTriggerSQL},
	{name: "mcp_chat_ad", table: "chats", definition: mcpChatDeleteTriggerSQL},
	{name: "mcp_trim_ai", table: messageChangesTableName, definition: mcpTrimTriggerSQL},
}

// initMessageIndexes adds the chat-context index and source-change journal
// without changing the base v2 message schema or PRAGMA user_version. All DDL
// runs in one transaction so a conflicting object leaves no partial objects.
func initMessageIndexes(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return fmt.Errorf("%w: nil database", errMessageIndexSetup)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%w: begin transaction", errMessageIndexSetup)
	}
	defer tx.Rollback()

	for _, table := range []string{"messages", "chats"} {
		if err := requireMessageIndexBaseTable(ctx, tx, table); err != nil {
			return err
		}
	}
	if err := ensureMessageChangesTable(ctx, tx); err != nil {
		return err
	}
	if err := ensureMessageIndex(ctx, tx); err != nil {
		return err
	}
	for _, trigger := range messageIndexTriggers {
		if err := ensureMessageIndexTrigger(ctx, tx, trigger); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%w: commit", errMessageIndexSetup)
	}
	return nil
}

func messageIndexSetupError(object string) error {
	return fmt.Errorf("%w: %s", errMessageIndexSetup, object)
}

func messageIndexSchemaError(object string) error {
	return fmt.Errorf("%w: %s", errMessageIndexSchema, object)
}

func requireMessageIndexBaseTable(ctx context.Context, tx *sql.Tx, table string) error {
	var kind sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT type FROM sqlite_schema WHERE name = ?`, table).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return messageIndexSchemaError(table)
	}
	if err != nil {
		return messageIndexSetupError(table)
	}
	if kind.String != "table" {
		return messageIndexSchemaError(table)
	}
	return nil
}

func queryMessageIndexObject(ctx context.Context, tx *sql.Tx, name string) (kind, table, statement string, found bool, err error) {
	var kindNS, tableNS, statementNS sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT type, tbl_name, sql FROM sqlite_schema WHERE name = ?`, name).Scan(&kindNS, &tableNS, &statementNS)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", false, nil
	}
	if err != nil {
		return "", "", "", false, err
	}
	return kindNS.String, tableNS.String, statementNS.String, true, nil
}

func ensureMessageChangesTable(ctx context.Context, tx *sql.Tx) error {
	kind, _, storedSQL, found, err := queryMessageIndexObject(ctx, tx, messageChangesTableName)
	if err != nil {
		return messageIndexSetupError(messageChangesTableName)
	}
	if !found {
		if _, err := tx.ExecContext(ctx, messageChangesTableSQL); err != nil {
			return messageIndexSetupError(messageChangesTableName)
		}
		return nil
	}
	if kind != "table" {
		return messageIndexSchemaError(messageChangesTableName)
	}

	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(mcp_changes_v1)`)
	if err != nil {
		return messageIndexSetupError(messageChangesTableName)
	}
	type messageChangesColumn struct {
		name         string
		kind         string
		notNull      int
		pk           int
		hasDefault   bool
		defaultValue string
	}
	var columns []messageChangesColumn
	for rows.Next() {
		var cid int
		var column messageChangesColumn
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &column.name, &column.kind, &column.notNull, &defaultValue, &column.pk); err != nil {
			rows.Close()
			return messageIndexSetupError(messageChangesTableName)
		}
		column.hasDefault = defaultValue.Valid
		column.defaultValue = defaultValue.String
		columns = append(columns, column)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return messageIndexSetupError(messageChangesTableName)
	}
	if err := rows.Close(); err != nil {
		return messageIndexSetupError(messageChangesTableName)
	}
	if len(columns) != 4 {
		return messageIndexSchemaError(messageChangesTableName)
	}
	expected := []struct {
		name    string
		kind    string
		notNull int
		pk      int
	}{
		{name: "seq", kind: "INTEGER", notNull: 0, pk: 1},
		{name: "chat_jid", kind: "TEXT", notNull: 0, pk: 0},
		{name: "message_id", kind: "TEXT", notNull: 0, pk: 0},
		{name: "nonce", kind: "INTEGER", notNull: 1, pk: 0},
	}
	for i, want := range expected {
		got := columns[i]
		if got.name != want.name || strings.ToUpper(strings.TrimSpace(got.kind)) != want.kind ||
			got.notNull != want.notNull || got.pk != want.pk {
			return messageIndexSchemaError(messageChangesTableName)
		}
	}
	for i := 0; i < 3; i++ {
		if columns[i].hasDefault && strings.TrimSpace(columns[i].defaultValue) != "" {
			return messageIndexSchemaError(messageChangesTableName)
		}
	}
	if !columns[3].hasDefault || strings.ToLower(strings.TrimSpace(columns[3].defaultValue)) != "random()" {
		return messageIndexSchemaError(messageChangesTableName)
	}
	if !strings.Contains(strings.ToUpper(storedSQL), "AUTOINCREMENT") {
		return messageIndexSchemaError(messageChangesTableName)
	}
	return nil
}

func ensureMessageIndex(ctx context.Context, tx *sql.Tx) error {
	kind, table, _, found, err := queryMessageIndexObject(ctx, tx, messageIndexObjectName)
	if err != nil {
		return messageIndexSetupError(messageIndexObjectName)
	}
	if !found {
		if _, err := tx.ExecContext(ctx, messageIndexSQL); err != nil {
			return messageIndexSetupError(messageIndexObjectName)
		}
		return nil
	}
	if kind != "index" || table != "messages" {
		return messageIndexSchemaError(messageIndexObjectName)
	}

	rows, err := tx.QueryContext(ctx, `PRAGMA index_list(messages)`)
	if err != nil {
		return messageIndexSetupError(messageIndexObjectName)
	}
	foundInList := false
	for rows.Next() {
		var seq, unique, partial int
		var name, origin string
		if err := rows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
			rows.Close()
			return messageIndexSetupError(messageIndexObjectName)
		}
		if name != messageIndexObjectName {
			continue
		}
		foundInList = true
		if unique != 0 || partial != 0 || origin != "c" {
			rows.Close()
			return messageIndexSchemaError(messageIndexObjectName)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return messageIndexSetupError(messageIndexObjectName)
	}
	if err := rows.Close(); err != nil {
		return messageIndexSetupError(messageIndexObjectName)
	}
	if !foundInList {
		return messageIndexSchemaError(messageIndexObjectName)
	}

	rows, err = tx.QueryContext(ctx, `PRAGMA index_info(idx_messages_chat_timestamp_id)`)
	if err != nil {
		return messageIndexSetupError(messageIndexObjectName)
	}
	var indexColumns []string
	for rows.Next() {
		var seqno, cid int
		var name sql.NullString
		if err := rows.Scan(&seqno, &cid, &name); err != nil {
			rows.Close()
			return messageIndexSetupError(messageIndexObjectName)
		}
		if cid < 0 || !name.Valid {
			rows.Close()
			return messageIndexSchemaError(messageIndexObjectName)
		}
		indexColumns = append(indexColumns, name.String)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return messageIndexSetupError(messageIndexObjectName)
	}
	if err := rows.Close(); err != nil {
		return messageIndexSetupError(messageIndexObjectName)
	}
	if len(indexColumns) != 3 || indexColumns[0] != "chat_jid" || indexColumns[1] != "timestamp" || indexColumns[2] != "id" {
		return messageIndexSchemaError(messageIndexObjectName)
	}
	return nil
}

func ensureMessageIndexTrigger(ctx context.Context, tx *sql.Tx, spec messageIndexTriggerSpec) error {
	kind, table, statement, found, err := queryMessageIndexObject(ctx, tx, spec.name)
	if err != nil {
		return messageIndexSetupError(spec.name)
	}
	if !found {
		if _, err := tx.ExecContext(ctx, spec.definition); err != nil {
			return messageIndexSetupError(spec.name)
		}
		return nil
	}
	if kind != "trigger" || table != spec.table ||
		normalizeMessageIndexSQL(statement) != normalizeMessageIndexSQL(spec.definition) {
		return messageIndexSchemaError(spec.name)
	}
	return nil
}

func normalizeMessageIndexSQL(statement string) string {
	upper := strings.ToUpper(statement)
	upper = strings.ReplaceAll(upper, "IF NOT EXISTS", " ")
	return strings.Join(strings.Fields(upper), " ")
}
