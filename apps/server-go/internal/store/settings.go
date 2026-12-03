package store

import (
	"context"
	"database/sql"
	"strings"

	"github.com/lizhian/email2api/apps/server-go/internal/jsstring"
)

type Settings struct {
	MaxMessagesPerAccount  int      `json:"maxMessagesPerAccount"`
	PollIntervalSeconds    int      `json:"pollIntervalSeconds"`
	PageSize               int      `json:"pageSize"`
	MaxConcurrentDownloads int      `json:"maxConcurrentDownloads"`
	MaxAttachmentSizeMB    int      `json:"maxAttachmentSizeMb"`
	AutoLoadRemoteImages   bool     `json:"autoLoadRemoteImages"`
	RemoteImageAllowlist   []string `json:"remoteImageAllowlist"`
	DefaultSenderName      string   `json:"defaultSenderName"`
}

type SettingsUpdate struct {
	MaxMessagesPerAccount  *int
	PollIntervalSeconds    *int
	PageSize               *int
	MaxConcurrentDownloads *int
	MaxAttachmentSizeMB    *int
	AutoLoadRemoteImages   *bool
	RemoteImageAllowlist   []string
	DefaultSenderName      *string
}

type SettingsUpdateResult struct {
	Settings                    Settings
	PreviousPollIntervalSeconds int
	Deleted                     []RetentionDeletion
}

type RetentionDeletion struct {
	AccountID, Folder string
	IDs               []string
}

func (s *Store) GetSettings(ctx context.Context) (Settings, error) {
	return s.readSettings(ctx, s.db)
}

func (s *Store) readSettings(ctx context.Context, db rowQuerier) (Settings, error) {
	settings := Settings{RemoteImageAllowlist: []string{}}
	var allowlist, name []byte
	err := db.QueryRowContext(ctx, `SELECT max_messages_per_account, poll_interval_seconds, page_size, max_concurrent_downloads,
		max_attachment_size_mb, auto_load_remote_images, remote_image_allowlist_enc, default_sender_name_enc
		FROM settings WHERE id = 1`).Scan(&settings.MaxMessagesPerAccount, &settings.PollIntervalSeconds, &settings.PageSize,
		&settings.MaxConcurrentDownloads, &settings.MaxAttachmentSizeMB, &settings.AutoLoadRemoteImages, &allowlist, &name)
	if err != nil {
		return Settings{}, err
	}
	if allowlist != nil {
		if err := s.crypto.decrypt(allowlist, &settings.RemoteImageAllowlist); err != nil {
			return Settings{}, err
		}
	}
	if name != nil {
		err = s.crypto.decrypt(name, &settings.DefaultSenderName)
	}
	return settings, err
}

func (s *Store) UpdateSettings(ctx context.Context, input SettingsUpdate) (SettingsUpdateResult, error) {
	var result SettingsUpdateResult
	var allowlist, name []byte
	var err error
	if input.RemoteImageAllowlist != nil {
		seen := make(map[string]bool, len(input.RemoteImageAllowlist))
		addresses := make([]string, 0, len(input.RemoteImageAllowlist))
		for _, address := range input.RemoteImageAllowlist {
			address = strings.ToLower(jsstring.TrimSpace(address))
			if !seen[address] {
				seen[address] = true
				addresses = append(addresses, address)
			}
		}
		allowlist, err = s.crypto.encrypt(addresses)
		if err != nil {
			return result, err
		}
	}
	if value := senderName(input.DefaultSenderName); value != nil {
		name, err = s.crypto.encrypt(*value)
		if err != nil {
			return result, err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	previous, err := s.readSettings(ctx, tx)
	if err != nil {
		return result, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE settings SET
		max_messages_per_account = COALESCE(?, max_messages_per_account), poll_interval_seconds = COALESCE(?, poll_interval_seconds),
		page_size = COALESCE(?, page_size), max_concurrent_downloads = COALESCE(?, max_concurrent_downloads),
		max_attachment_size_mb = COALESCE(?, max_attachment_size_mb), auto_load_remote_images = COALESCE(?, auto_load_remote_images),
		remote_image_allowlist_enc = COALESCE(?, remote_image_allowlist_enc),
		default_sender_name_enc = CASE WHEN ? THEN ? ELSE default_sender_name_enc END WHERE id = 1`,
		input.MaxMessagesPerAccount, input.PollIntervalSeconds, input.PageSize, input.MaxConcurrentDownloads,
		input.MaxAttachmentSizeMB, input.AutoLoadRemoteImages, allowlist, input.DefaultSenderName != nil, name)
	if err != nil {
		return result, err
	}
	next, err := s.readSettings(ctx, tx)
	if err != nil {
		return result, err
	}
	result.Settings = next
	result.PreviousPollIntervalSeconds = previous.PollIntervalSeconds
	if next.MaxMessagesPerAccount != previous.MaxMessagesPerAccount {
		result.Deleted, err = pruneMessages(ctx, tx, next.MaxMessagesPerAccount)
		if err != nil {
			return result, err
		}
	}
	return result, tx.Commit()
}

func pruneMessages(ctx context.Context, tx *sql.Tx, maxMessages int) ([]RetentionDeletion, error) {
	rows, err := tx.QueryContext(ctx, `DELETE FROM messages WHERE id IN (
		SELECT id FROM (
			SELECT id, row_number() OVER (PARTITION BY account_id
				ORDER BY display_time DESC, folder_kind ASC, mailbox_key ASC, uid DESC) AS position
			FROM messages
		) WHERE position > ?
	) RETURNING account_id, folder_kind, id`, maxMessages)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := make(map[[2]string]int)
	var deleted []RetentionDeletion
	for rows.Next() {
		var account, folder, id string
		if err := rows.Scan(&account, &folder, &id); err != nil {
			return nil, err
		}
		key := [2]string{account, folder}
		index, exists := groups[key]
		if !exists {
			index = len(deleted)
			groups[key] = index
			deleted = append(deleted, RetentionDeletion{AccountID: account, Folder: folder})
		}
		deleted[index].IDs = append(deleted[index].IDs, id)
	}
	return deleted, rows.Err()
}
