package store

import (
	"context"
	"errors"
	"slices"
)

var ErrSyncConfigChanged = errors.New("IMAP configuration changed during sync")

func (s *Store) RemoveMissingJunk(ctx context.Context, expected StoredAccount) ([]MessageChange, error) {
	tx, err := s.begin(ctx, false)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := s.currentSyncAccount(ctx, tx, expected); err != nil {
		return nil, err
	}
	var changes []MessageChange
	if err := deletedMessages(ctx, tx, &changes, "account_id = ? AND folder_kind = 'junk'", expected.ID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM folders WHERE account_id = ? AND kind = 'junk'", expected.ID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return changes, nil
}

type AccountSyncState struct {
	AccountID    string  `json:"accountId"`
	Status       string  `json:"status"`
	SyncMode     *string `json:"syncMode"`
	LastSyncedAt *string `json:"lastSyncedAt"`
}

func (s *Store) SetAccountSyncState(ctx context.Context, account StoredAccount, status string, mode *string, problem string, synced bool) (AccountSyncState, error) {
	var state AccountSyncState
	var encrypted ciphertext
	var err error
	if problem != "" {
		encrypted, err = s.crypto.encrypt(problem)
		if err != nil {
			return state, err
		}
	}
	tx, err := s.begin(ctx, false)
	if err != nil {
		return state, err
	}
	defer tx.Rollback()
	if _, err := s.currentSyncAccount(ctx, tx, account); err != nil {
		return state, err
	}
	now := accountTimestamp()
	err = tx.QueryRowContext(ctx, `UPDATE accounts SET status = ?, sync_mode = COALESCE(?, ''), error_enc = ?,
		last_sync_at = CASE WHEN ? THEN ? ELSE last_sync_at END, updated_at = ? WHERE id = ?
		RETURNING id, status, NULLIF(sync_mode, ''), NULLIF(last_sync_at, '')`, status, mode, encrypted, synced, now, now, account.ID).
		Scan(&state.AccountID, &state.Status, &state.SyncMode, &state.LastSyncedAt)
	if err != nil {
		return state, err
	}
	return state, tx.Commit()
}

func (s *Store) currentSyncAccount(ctx context.Context, tx transaction, expected StoredAccount) (StoredAccount, error) {
	current, err := s.getStoredAccount(ctx, tx.database, expected.ID)
	if err != nil {
		return current, err
	}
	if current.Email != expected.Email || current.Password != expected.Password || current.IMAP != expected.IMAP ||
		!slices.Equal(current.SyncFolders, expected.SyncFolders) {
		return current, ErrSyncConfigChanged
	}
	return current, nil
}

func (s *Store) MailboxCounts(ctx context.Context, accountID string, paths []string) ([]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT mailbox_key, COUNT(*) FROM messages WHERE account_id = ? GROUP BY mailbox_key`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make(map[string]int)
	for rows.Next() {
		var key string
		var count int
		if err := rows.Scan(&key, &count); err != nil {
			return nil, err
		}
		counts[key] = count
	}
	result := make([]int, len(paths))
	for i, path := range paths {
		result[i] = counts[s.crypto.mailboxKey(path)]
	}
	return result, rows.Err()
}

func (s *Store) UpdateSyncFolders(ctx context.Context, expected StoredAccount, folders []SyncFolder) (Account, []MessageChange, error) {
	tx, err := s.begin(ctx, false)
	if err != nil {
		return Account{}, nil, err
	}
	defer tx.Rollback()
	current, err := s.currentSyncAccount(ctx, tx, expected)
	if err != nil {
		return Account{}, nil, err
	}
	config := accountConfig{current.Email, current.Aliases, current.IMAP, smtpInput(current.SMTP), current.DefaultSenderName, folders}
	encrypted, err := s.crypto.encrypt(config)
	if err != nil {
		return Account{}, nil, err
	}
	var changes []MessageChange
	for _, previous := range current.SyncFolders {
		if slices.ContainsFunc(folders, func(folder SyncFolder) bool { return folder.Path == previous.Path }) {
			continue
		}
		key := s.crypto.mailboxKey(previous.Path)
		if err := deleteMailbox(ctx, tx, current.ID, key, &changes); err != nil {
			return Account{}, nil, err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE accounts SET config_enc = ?, status = 'pending', sync_mode = '',
		error_enc = '', updated_at = ? WHERE id = ?`, encrypted, accountTimestamp(), current.ID)
	if err != nil {
		return Account{}, nil, err
	}
	account, err := s.scanPublicAccount(tx.QueryRowContext(ctx, publicAccountSelect+" WHERE id = ?", current.ID))
	if err != nil {
		return Account{}, nil, err
	}
	return account, changes, tx.Commit()
}
