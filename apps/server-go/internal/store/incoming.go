package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/lizhian/email2api/apps/server-go/internal/mailcontent"
)

type MessageChange struct {
	AccountID  string   `json:"accountId"`
	Folder     string   `json:"folder"`
	AddedIDs   []string `json:"addedIds"`
	UpdatedIDs []string `json:"updatedIds"`
	DeletedIDs []string `json:"deletedIds"`
}

func (c MessageChange) WithArrays() MessageChange {
	if c.AddedIDs == nil {
		c.AddedIDs = []string{}
	}
	if c.UpdatedIDs == nil {
		c.UpdatedIDs = []string{}
	}
	if c.DeletedIDs == nil {
		c.DeletedIDs = []string{}
	}
	return c
}

func changeFor(changes *[]MessageChange, account, folder string) *MessageChange {
	for i := range *changes {
		change := &(*changes)[i]
		if change.AccountID == account && change.Folder == folder {
			return change
		}
	}
	*changes = append(*changes, MessageChange{AccountID: account, Folder: folder})
	return &(*changes)[len(*changes)-1]
}

type CachedVersions struct {
	DisplayTime    string `json:"-"`
	HTML           int    `json:"htmlPolicyVersion"`
	Attachments    int    `json:"attachmentMetadataVersion"`
	Classification int    `json:"classificationVersion"`
	CorruptBody    bool   `json:"-"`
}

func (s *Store) MailboxVersions(ctx context.Context, accountID, path string, validity uint32) (map[uint32]CachedVersions, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT uid, display_time, content_enc FROM messages WHERE account_id = ? AND mailbox_key = ? AND uid_validity = ?`,
		accountID, s.crypto.mailboxKey(path), strconv.FormatUint(uint64(validity), 10))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[uint32]CachedVersions)
	for rows.Next() {
		var uid uint32
		var encrypted ciphertext
		var displayTime string
		if err := rows.Scan(&uid, &displayTime, &encrypted); err != nil {
			return nil, err
		}
		var cached struct {
			HTML           int     `json:"htmlPolicyVersion"`
			Attachments    int     `json:"attachmentMetadataVersion"`
			Classification int     `json:"classificationVersion"`
			Text           string  `json:"text"`
			HTMLBody       *string `json:"html"`
		}
		if err := s.crypto.decrypt(encrypted, &cached); err != nil {
			return nil, err
		}
		result[uid] = CachedVersions{
			DisplayTime:    displayTime,
			HTML:           cached.HTML,
			Attachments:    cached.Attachments,
			Classification: cached.Classification,
			CorruptBody:    strings.ContainsRune(cached.Text, 0) || (cached.HTMLBody != nil && strings.ContainsRune(*cached.HTMLBody, 0)),
		}
	}
	return result, rows.Err()
}

type MailboxWindow struct {
	Path, Kind string
	Validity   uint32
	Messages   []IncomingMessage
	Partial    bool
	bodies     *mailboxBodies
}

type IncomingMessage struct {
	UID         uint32
	Read        bool
	DisplayTime string
	Content     *mailcontent.Content
	Attachments []mailcontent.Attachment
	Headers     []byte
	Omit        bool
	bodyOffset  int64
	bodySize    int
}

func (w MailboxWindow) Folder() string {
	if w.Kind == "junk" {
		return "junk"
	}
	return "inbox"
}

func (s *Store) SaveMailboxWindow(ctx context.Context, expected StoredAccount, window MailboxWindow) ([]MessageChange, error) {
	tx, err := s.begin(ctx, false)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	account, err := s.currentSyncAccount(ctx, tx, expected)
	if err != nil {
		return nil, err
	}
	var changes []MessageChange
	if err := s.saveMailbox(ctx, tx, account, window, &changes); err != nil {
		return nil, err
	}
	if !window.Partial && (window.Kind == "inbox" || window.Kind == "junk") {
		// Replace an old system path only after the new window has succeeded.
		var stale []string
		rows, err := tx.QueryContext(ctx, `SELECT mailbox_key FROM folders WHERE account_id = ? AND kind = ? AND mailbox_key != ?`,
			account.ID, window.Kind, s.crypto.mailboxKey(window.Path))
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				rows.Close()
				return nil, err
			}
			stale = append(stale, key)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		for _, key := range stale {
			if err := deleteMailbox(ctx, tx, account.ID, key, &changes); err != nil {
				return nil, err
			}
		}
	}
	if err := s.enforceAccountRetention(ctx, tx, account.ID, &changes); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return changes, nil
}

func (s *Store) saveMailbox(ctx context.Context, tx transaction, account StoredAccount, window MailboxWindow, changes *[]MessageChange) error {
	validity := strconv.FormatUint(uint64(window.Validity), 10)
	key := s.crypto.mailboxKey(window.Path)
	path, err := s.crypto.encrypt(window.Path)
	if err != nil {
		return err
	}
	now := accountTimestamp()
	var args []any
	args = append(args, account.ID, key, validity)
	for _, message := range window.Messages {
		args = append(args, message.UID)
	}
	if err := deletedMessages(ctx, tx, changes, `account_id = ? AND mailbox_key = ? AND
		(uid_validity != ? OR uid NOT IN (`+strings.Repeat("?,", len(window.Messages))+"0))", args...); err != nil {
		return err
	}
	for _, message := range window.Messages {
		if message.Omit {
			continue
		}
		var id, folder string
		var read bool
		var encrypted ciphertext
		err := tx.QueryRowContext(ctx, `SELECT id, folder_kind, is_read, content_enc FROM messages
			WHERE account_id = ? AND mailbox_key = ? AND uid_validity = ? AND uid = ?`,
			account.ID, key, validity, message.UID).Scan(&id, &folder, &read, &encrypted)
		exists := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if message.bodySize != 0 {
			content, err := s.readMailboxBody(window.bodies, message)
			if err != nil {
				return err
			}
			message.Content = content
		}
		if !exists && message.Content == nil {
			// A settings update can evict a previously cached UID while FETCH is in flight.
			continue
		}
		var hasAttachments *bool
		contentChanged := false
		if message.Content != nil {
			content := *message.Content
			content.Classification = mailcontent.Classify(account.Email, account.Aliases, content.ClassificationInput(), message.Headers, mailcontent.Forwarding{})
			encrypted, err = s.crypto.encrypt(content)
			has := len(content.Attachments) != 0
			hasAttachments, contentChanged = &has, true
		} else if message.Attachments != nil || message.Headers != nil {
			var content map[string]json.RawMessage
			if err := s.crypto.decrypt(encrypted, &content); err != nil {
				return err
			}
			if message.Attachments != nil {
				content["attachments"], err = json.Marshal(message.Attachments)
				content["attachmentMetadataVersion"] = json.RawMessage(strconv.Itoa(mailcontent.AttachmentMetadataVersion))
				has := len(message.Attachments) != 0
				hasAttachments, contentChanged = &has, true
			}
			if err == nil && message.Headers != nil {
				var reclassified bool
				reclassified, err = reclassify(content, account, message.Headers)
				contentChanged = contentChanged || reclassified
			}
			if err == nil {
				encrypted, err = s.crypto.encrypt(content)
			}
		}
		if err != nil {
			return err
		}
		nextFolder := window.Folder()
		if exists {
			if read == message.Read && folder == nextFolder && !contentChanged && message.Headers == nil {
				continue
			}
			_, err = tx.ExecContext(ctx, `UPDATE messages SET folder_kind = ?, is_read = ?, content_enc = ?,
				display_time = ?, has_attachments = COALESCE(?, has_attachments), updated_at = ? WHERE id = ?`,
				nextFolder, message.Read, encrypted, message.DisplayTime, hasAttachments, now, id)
			if folder != nextFolder {
				old := changeFor(changes, account.ID, folder)
				old.DeletedIDs = append(old.DeletedIDs, id)
				change := changeFor(changes, account.ID, nextFolder)
				change.AddedIDs = append(change.AddedIDs, id)
			} else if contentChanged || read != message.Read {
				change := changeFor(changes, account.ID, nextFolder)
				change.UpdatedIDs = append(change.UpdatedIDs, id)
			}
		} else {
			id = uuid.NewString()
			_, err = tx.ExecContext(ctx, `INSERT INTO messages(id, account_id, folder_kind, mailbox_key, mailbox_path_enc, uid,
				uid_validity, is_read, display_time, has_attachments, content_enc, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, account.ID, nextFolder, key, path, message.UID,
				validity, message.Read, message.DisplayTime, hasAttachments != nil && *hasAttachments, encrypted, now, now)
			change := changeFor(changes, account.ID, nextFolder)
			change.AddedIDs = append(change.AddedIDs, id)
		}
		if err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO folders(account_id, mailbox_key, kind, path_enc, uid_validity, synced_at)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(account_id, mailbox_key) DO UPDATE SET
		kind = excluded.kind, path_enc = excluded.path_enc, uid_validity = excluded.uid_validity, synced_at = excluded.synced_at`,
		account.ID, key, window.Kind, path, validity, now)
	return err
}

func deleteMailbox(ctx context.Context, tx transaction, account, key string, changes *[]MessageChange) error {
	if err := deletedMessages(ctx, tx, changes, "account_id = ? AND mailbox_key = ?", account, key); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM folders WHERE account_id = ? AND mailbox_key = ?", account, key)
	return err
}

func deletedMessages(ctx context.Context, tx transaction, changes *[]MessageChange, where string, args ...any) error {
	rows, err := tx.QueryContext(ctx, "DELETE FROM messages WHERE "+where+" RETURNING account_id, folder_kind, id", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var account, folder, id string
		if err := rows.Scan(&account, &folder, &id); err != nil {
			return err
		}
		change := changeFor(changes, account, folder)
		change.DeletedIDs = append(change.DeletedIDs, id)
	}
	return rows.Err()
}

func (s *Store) enforceAccountRetention(ctx context.Context, tx transaction, account string, changes *[]MessageChange) error {
	settings, err := s.readSettings(ctx, tx.database)
	if err != nil {
		return err
	}
	var drops []MessageChange
	err = deletedMessages(ctx, tx, &drops, `id IN (SELECT id FROM messages WHERE account_id = ?
		ORDER BY `+retentionOrder+` LIMIT -1 OFFSET ?)`,
		account, settings.MaxMessagesPerAccount)
	if err != nil {
		return err
	}
	for _, drop := range drops {
		change := changeFor(changes, account, drop.Folder)
		added := make(map[string]bool, len(change.AddedIDs))
		for _, id := range change.AddedIDs {
			added[id] = true
		}
		removed := make(map[string]bool, len(drop.DeletedIDs))
		for _, id := range drop.DeletedIDs {
			removed[id] = true
			if !added[id] {
				change.DeletedIDs = append(change.DeletedIDs, id)
			}
		}
		change.AddedIDs = slices.DeleteFunc(change.AddedIDs, func(id string) bool { return removed[id] })
		change.UpdatedIDs = slices.DeleteFunc(change.UpdatedIDs, func(id string) bool { return removed[id] })
	}
	return nil
}

func reclassify(content map[string]json.RawMessage, account StoredAccount, headers []byte) (bool, error) {
	if content == nil {
		return false, errors.New("invalid cached message content")
	}
	var input mailcontent.ClassificationInput
	for name, dest := range map[string]any{"to": &input.To, "cc": &input.CC, "text": &input.Text, "html": &input.HTML} {
		if raw, ok := content[name]; ok {
			if err := json.Unmarshal(raw, dest); err != nil {
				return false, err
			}
		}
	}
	var previous mailcontent.Classification
	raw, err := json.Marshal(content)
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(raw, &previous); err != nil {
		return false, err
	}
	var preserved mailcontent.Forwarding
	if previous.ForwardedVia != nil && previous.ForwardedViaSource != nil && *previous.ForwardedViaSource != "recipient" {
		preserved = mailcontent.Forwarding{Address: *previous.ForwardedVia, Source: *previous.ForwardedViaSource}
	}
	next := mailcontent.Classify(account.Email, account.Aliases, input, headers, preserved)
	raw, err = json.Marshal(next)
	if err != nil {
		return false, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return false, err
	}
	maps.Copy(content, fields)
	previous.ClassificationVersion = next.ClassificationVersion
	if len(previous.Labels) == 0 {
		previous.Labels = next.Labels[:0]
	}
	return !reflect.DeepEqual(previous, next), nil
}

func (s *Store) reclassifyAccountMessages(ctx context.Context, tx transaction, account StoredAccount) ([]MessageChange, error) {
	type row struct {
		id, folder string
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, folder_kind FROM messages WHERE account_id = ?`, account.ID)
	if err != nil {
		return nil, err
	}
	var messages []row
	for rows.Next() {
		var message row
		if err := rows.Scan(&message.id, &message.folder); err != nil {
			rows.Close()
			return nil, err
		}
		messages = append(messages, message)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var changes []MessageChange
	now := accountTimestamp()
	for _, message := range messages {
		var cached ciphertext
		if err := tx.QueryRowContext(ctx, `SELECT content_enc FROM messages WHERE id = ?`, message.id).Scan(&cached); err != nil {
			return nil, err
		}
		var content map[string]json.RawMessage
		if err := s.crypto.decrypt(cached, &content); err != nil {
			return nil, err
		}
		changed, err := reclassify(content, account, nil)
		if err != nil {
			return nil, err
		}
		encrypted, err := s.crypto.encrypt(content)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET content_enc = ?, updated_at = ? WHERE id = ?`,
			encrypted, now, message.id); err != nil {
			return nil, err
		}
		if changed {
			change := changeFor(&changes, account.ID, message.folder)
			change.UpdatedIDs = append(change.UpdatedIDs, message.id)
		}
	}
	return changes, nil
}
