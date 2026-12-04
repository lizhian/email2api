package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

func importLegacy(app core.App, path, token string, interval int) (databaseCrypto, bool, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return databaseCrypto{}, false, nil
	} else if err != nil {
		return databaseCrypto{}, false, err
	}
	legacy := sqliteFileURI(path)
	legacy.RawQuery = "mode=ro&_pragma=busy_timeout(5000)"
	source, err := sql.Open("sqlite", legacy.String())
	if err != nil {
		return databaseCrypto{}, false, err
	}
	defer source.Close()
	tempDir := filepath.Join(app.DataDir(), core.LocalTempDirName)
	if err := os.MkdirAll(tempDir, 0700); err != nil {
		return databaseCrypto{}, false, err
	}
	work, err := os.MkdirTemp(tempDir, "legacy-import-")
	if err != nil {
		return databaseCrypto{}, false, err
	}
	defer os.RemoveAll(work)
	snapshotPath := filepath.Join(work, "legacy.db")
	// SQLite includes committed WAL records in its snapshot. Old schema upgrades only touch that copy.
	if _, err := source.Exec("VACUUM INTO ?", snapshotPath); err != nil {
		return databaseCrypto{}, false, fmt.Errorf("snapshot legacy database: %w", err)
	}
	uri := sqliteFileURI(snapshotPath)
	uri.RawQuery = "_pragma=foreign_keys(1)"
	snapshot, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return databaseCrypto{}, false, err
	}
	defer snapshot.Close()
	keys, err := initializeLegacy(snapshot, token, interval)
	if err != nil {
		return databaseCrypto{}, false, err
	}
	for _, table := range []struct{ collection, query string }{
		{metaCollection, "SELECT key AS id, value FROM meta WHERE key IN ('encryption_salt', 'key_check')"},
		{"settings", `SELECT id, max_messages_per_account, poll_interval_seconds, page_size, max_concurrent_downloads,
			max_attachment_size_mb, auto_load_remote_images, remote_image_allowlist_enc, default_sender_name_enc FROM settings`},
		{"accounts", `SELECT id, email_hash, config_enc, credential_enc, status, sync_mode, last_sync_at, error_enc,
			sort_order, created_at, updated_at FROM accounts`},
		{"folders", "SELECT account_id, mailbox_key, kind, path_enc, uid_validity, synced_at FROM folders"},
		{"messages", `SELECT id, account_id, folder_kind, mailbox_key, mailbox_path_enc, uid, uid_validity, is_read,
			display_time, has_attachments, content_enc, created_at, updated_at FROM messages`},
	} {
		if err := importRecords(app, snapshot, table.collection, table.query); err != nil {
			return databaseCrypto{}, false, fmt.Errorf("import legacy %s: %w", table.collection, err)
		}
	}
	return keys, true, nil
}

func importRecords(app core.App, source *sql.DB, collection, statement string) error {
	rows, err := source.Query(statement)
	if err != nil {
		return err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return err
	}
	values := make([]any, len(columns))
	dest := make([]any, len(columns))
	for i := range dest {
		dest[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		record := make(dbx.Params, len(columns))
		for i, column := range columns {
			switch value := values[i].(type) {
			case nil:
				record[column] = ""
			case []byte:
				record[column] = ciphertext(value)
			default:
				record[column] = value
			}
		}
		if _, err := app.DB().Insert(collection, record).Execute(); err != nil {
			return err
		}
	}
	return rows.Err()
}
