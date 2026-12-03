package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/lizhian/email2api/apps/server-go/internal/mailcontent"
)

var ErrAttachmentNotFound = errors.New("附件不存在")

type MessageLocation struct {
	ID, Path, Folder, Validity string
	UID                        uint32
}

func (s *Store) MessageLocation(ctx context.Context, id string) (StoredAccount, MessageLocation, error) {
	return s.messageLocation(ctx, id, nil)
}

func (s *Store) AttachmentLocation(ctx context.Context, messageID, attachmentID string) (StoredAccount, MessageLocation, mailcontent.Attachment, error) {
	var content []byte
	var attachment mailcontent.Attachment
	account, location, err := s.messageLocation(ctx, messageID, &content)
	if err != nil {
		return account, location, attachment, err
	}
	var decoded struct{ Attachments []json.RawMessage }
	if err := s.crypto.decrypt(content, &decoded); err != nil {
		return account, location, attachment, err
	}
	for _, raw := range decoded.Attachments {
		public, err := publicAttachment(raw)
		if err != nil {
			return account, location, attachment, err
		}
		if public.ID != nil && *public.ID == attachmentID {
			err := json.Unmarshal(raw, &attachment)
			return account, location, attachment, err
		}
	}
	return account, location, attachment, ErrAttachmentNotFound
}

func (s *Store) messageLocation(ctx context.Context, id string, content *[]byte) (StoredAccount, MessageLocation, error) {
	var account StoredAccount
	var location MessageLocation
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return account, location, err
	}
	defer tx.Rollback()
	var accountID string
	var path []byte
	columns := "account_id, folder_kind, mailbox_path_enc, uid, uid_validity"
	dest := []any{&accountID, &location.Folder, &path, &location.UID, &location.Validity}
	if content != nil {
		columns += ", content_enc"
		dest = append(dest, content)
	}
	err = tx.QueryRowContext(ctx, "SELECT "+columns+" FROM messages WHERE id = ?", id).Scan(dest...)
	if errors.Is(err, sql.ErrNoRows) {
		return account, location, ErrMessageNotFound
	}
	if err != nil {
		return account, location, err
	}
	if err := s.crypto.decrypt(path, &location.Path); err != nil {
		return account, location, err
	}
	location.ID = id
	account, err = s.getStoredAccount(ctx, tx, accountID)
	return account, location, err
}

func (s *Store) UnreadMessageLocations(ctx context.Context, accountID string) (StoredAccount, []MessageLocation, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return StoredAccount{}, nil, err
	}
	defer tx.Rollback()
	account, err := s.getStoredAccount(ctx, tx, accountID)
	if err != nil {
		return account, nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, folder_kind, mailbox_path_enc, uid, uid_validity FROM messages
		WHERE account_id = ? AND is_read = 0 ORDER BY folder_kind, mailbox_key, uid_validity, uid`, accountID)
	if err != nil {
		return account, nil, err
	}
	defer rows.Close()
	var locations []MessageLocation
	for rows.Next() {
		var location MessageLocation
		var path []byte
		if err := rows.Scan(&location.ID, &location.Folder, &path, &location.UID, &location.Validity); err != nil {
			return account, nil, err
		}
		if err := s.crypto.decrypt(path, &location.Path); err != nil {
			return account, nil, err
		}
		locations = append(locations, location)
	}
	return account, locations, rows.Err()
}

func (s *Store) CheckMessageLocation(ctx context.Context, account StoredAccount, location *MessageLocation) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := s.currentSyncAccount(ctx, tx, account); err != nil || location == nil {
		return err
	}
	var found int
	err = tx.QueryRowContext(ctx, "SELECT 1 FROM messages WHERE "+messageLocationWhere,
		location.ID, account.ID, s.crypto.mailboxKey(location.Path), location.UID, location.Validity).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrMessageNotFound
	}
	return err
}

const messageLocationWhere = "id = ? AND account_id = ? AND mailbox_key = ? AND uid = ? AND uid_validity = ?"

func (s *Store) UpdateMessageRead(ctx context.Context, account StoredAccount, locations []MessageLocation, read bool) ([]MessageChange, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := s.currentSyncAccount(ctx, tx, account); err != nil {
		return nil, err
	}
	var changes []MessageChange
	now := accountTimestamp()
	for _, location := range locations {
		var folder string
		err := tx.QueryRowContext(ctx, "UPDATE messages SET is_read = ?, updated_at = ? WHERE "+messageLocationWhere+" RETURNING folder_kind",
			read, now, location.ID, account.ID, s.crypto.mailboxKey(location.Path), location.UID, location.Validity).Scan(&folder)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		change := changeFor(&changes, account.ID, folder)
		change.UpdatedIDs = append(change.UpdatedIDs, location.ID)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return changes, nil
}
