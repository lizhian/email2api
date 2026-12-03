package store

import (
	"database/sql"
	"fmt"
)

const schemaVersion = 9

const schema = `
CREATE TABLE IF NOT EXISTS settings (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  max_messages_per_account INTEGER NOT NULL DEFAULT 100 CHECK (max_messages_per_account BETWEEN 1 AND 10000),
  poll_interval_seconds INTEGER NOT NULL DEFAULT 10 CHECK (poll_interval_seconds BETWEEN 5 AND 3600),
  page_size INTEGER NOT NULL DEFAULT 100 CHECK (page_size BETWEEN 10 AND 100),
  max_concurrent_downloads INTEGER NOT NULL DEFAULT 3 CHECK (max_concurrent_downloads BETWEEN 1 AND 10),
  max_attachment_size_mb INTEGER NOT NULL DEFAULT 100 CHECK (max_attachment_size_mb BETWEEN 1 AND 1024),
  auto_load_remote_images INTEGER NOT NULL DEFAULT 0 CHECK (auto_load_remote_images IN (0, 1)),
  remote_image_allowlist_enc BLOB,
  default_sender_name_enc BLOB
);
CREATE TABLE IF NOT EXISTS accounts (
  id TEXT PRIMARY KEY,
  email_hash TEXT NOT NULL UNIQUE,
  config_enc BLOB NOT NULL,
  credential_enc BLOB NOT NULL,
  status TEXT NOT NULL DEFAULT 'pending',
  sync_mode TEXT CHECK (sync_mode IS NULL OR sync_mode IN ('idle', 'polling')),
  last_sync_at TEXT,
  error_enc BLOB,
  sort_order INTEGER NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
` + mailboxSchema + messageIndexes

const mailboxSchema = `
CREATE TABLE IF NOT EXISTS folders (
  account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  mailbox_key TEXT NOT NULL,
  kind TEXT NOT NULL CHECK (kind IN ('inbox', 'junk', 'custom')),
  path_enc BLOB NOT NULL,
  uid_validity TEXT NOT NULL,
  synced_at TEXT NOT NULL,
  PRIMARY KEY (account_id, mailbox_key)
);
CREATE TABLE IF NOT EXISTS messages (
  id TEXT PRIMARY KEY,
  account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  folder_kind TEXT NOT NULL CHECK (folder_kind IN ('inbox', 'junk')),
  mailbox_key TEXT NOT NULL,
  mailbox_path_enc BLOB NOT NULL,
  uid INTEGER NOT NULL,
  uid_validity TEXT NOT NULL,
  is_read INTEGER NOT NULL DEFAULT 0,
  display_time TEXT NOT NULL,
  has_attachments INTEGER NOT NULL DEFAULT 0,
  content_enc BLOB NOT NULL,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  UNIQUE(account_id, mailbox_key, uid_validity, uid)
);
`

const messageIndexes = `
CREATE INDEX IF NOT EXISTS messages_list_idx ON messages(display_time DESC, id DESC);
CREATE INDEX IF NOT EXISTS messages_account_idx ON messages(account_id, display_time DESC, id DESC);
CREATE INDEX IF NOT EXISTS messages_view_idx ON messages(folder_kind, is_read, display_time DESC);
`

func migrate(tx *sql.Tx, keys databaseCrypto, pollIntervalSeconds int) error {
	var version int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version > schemaVersion {
		return fmt.Errorf("unsupported email2api schema version %d", version)
	}
	if _, err := tx.Exec(schema); err != nil {
		return err
	}

	settings, err := tableColumns(tx, "settings")
	if err != nil {
		return err
	}
	for _, column := range []struct{ name, definition string }{
		{"poll_interval_seconds", "INTEGER NOT NULL DEFAULT 10 CHECK (poll_interval_seconds BETWEEN 5 AND 3600)"},
		{"page_size", "INTEGER NOT NULL DEFAULT 100 CHECK (page_size BETWEEN 10 AND 100)"},
		{"max_concurrent_downloads", "INTEGER NOT NULL DEFAULT 3 CHECK (max_concurrent_downloads BETWEEN 1 AND 10)"},
		{"max_attachment_size_mb", "INTEGER NOT NULL DEFAULT 100 CHECK (max_attachment_size_mb BETWEEN 1 AND 1024)"},
		{"auto_load_remote_images", "INTEGER NOT NULL DEFAULT 0 CHECK (auto_load_remote_images IN (0, 1))"},
		{"remote_image_allowlist_enc", "BLOB"},
		{"default_sender_name_enc", "BLOB"},
	} {
		if !settings[column.name] {
			if _, err := tx.Exec("ALTER TABLE settings ADD COLUMN " + column.name + " " + column.definition); err != nil {
				return err
			}
		}
	}
	accounts, err := tableColumns(tx, "accounts")
	if err != nil {
		return err
	}
	if !accounts["sync_mode"] {
		if _, err := tx.Exec(`ALTER TABLE accounts ADD COLUMN sync_mode TEXT CHECK (sync_mode IS NULL OR sync_mode IN ('idle', 'polling'))`); err != nil {
			return err
		}
	}
	if !accounts["sort_order"] {
		if _, err := tx.Exec(`
			ALTER TABLE accounts ADD COLUMN sort_order INTEGER NOT NULL DEFAULT 0;
			WITH ordered AS (SELECT id, row_number() OVER (ORDER BY created_at, id) - 1 AS position FROM accounts)
			UPDATE accounts SET sort_order = ordered.position FROM ordered WHERE ordered.id = accounts.id;
		`); err != nil {
			return err
		}
	}
	messages, err := tableColumns(tx, "messages")
	if err != nil {
		return err
	}
	if !messages["mailbox_key"] {
		if err := migrateMailboxes(tx, keys); err != nil {
			return fmt.Errorf("migrate legacy mailbox schema: %w", err)
		}
	}
	if version != schemaVersion {
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
			return err
		}
	}
	_, err = tx.Exec("INSERT OR IGNORE INTO settings(id, poll_interval_seconds) VALUES (1, ?)", pollIntervalSeconds)
	return err
}

func tableColumns(tx *sql.Tx, table string) (map[string]bool, error) {
	rows, err := tx.Query("SELECT name FROM pragma_table_info(?)", table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		columns[name] = true
	}
	return columns, rows.Err()
}

func migrateMailboxes(tx *sql.Tx, keys databaseCrypto) error {
	if _, err := tx.Exec(`
		ALTER TABLE folders RENAME TO folders_legacy;
		ALTER TABLE messages RENAME TO messages_legacy;
	` + mailboxSchema); err != nil {
		return err
	}
	for _, table := range []struct{ read, copy string }{
		{
			"SELECT rowid, path_enc FROM folders_legacy",
			`INSERT INTO folders(account_id, mailbox_key, kind, path_enc, uid_validity, synced_at)
			SELECT account_id, ?, kind, path_enc, uid_validity, synced_at FROM folders_legacy WHERE rowid = ?`,
		},
		{
			"SELECT rowid, mailbox_path_enc FROM messages_legacy",
			`INSERT INTO messages(id, account_id, folder_kind, mailbox_key, mailbox_path_enc, uid, uid_validity,
				is_read, display_time, has_attachments, content_enc, created_at, updated_at)
			SELECT id, account_id, folder_kind, ?, mailbox_path_enc, uid, uid_validity, is_read, display_time,
				has_attachments, content_enc, created_at, updated_at FROM messages_legacy WHERE rowid = ?`,
		},
	} {
		if err := copyMailboxRows(tx, keys, table.read, table.copy); err != nil {
			return err
		}
	}
	// Dropping the old tables releases their index names for the new tables.
	_, err := tx.Exec("DROP TABLE folders_legacy; DROP TABLE messages_legacy;" + messageIndexes)
	return err
}

func copyMailboxRows(tx *sql.Tx, keys databaseCrypto, read, insert string) error {
	rows, err := tx.Query(read)
	if err != nil {
		return err
	}
	defer rows.Close()
	copyRow, err := tx.Prepare(insert)
	if err != nil {
		return err
	}
	defer copyRow.Close()
	for rows.Next() {
		var rowID int64
		var ciphertext []byte
		if err := rows.Scan(&rowID, &ciphertext); err != nil {
			return err
		}
		var path *string
		if err := keys.decrypt(ciphertext, &path); err != nil {
			return err
		}
		if path == nil {
			return fmt.Errorf("missing encrypted mailbox path")
		}
		if _, err := copyRow.Exec(keys.mailboxKey(*path), rowID); err != nil {
			return err
		}
	}
	return rows.Err()
}
