package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/lizhian/email2api/apps/server-go/internal/jsstring"
)

var (
	ErrAccountNotFound = errors.New("邮箱账号不存在")
	ErrAccountExists   = errors.New("该邮箱账号已存在")
)

type InputError string

func (err InputError) Error() string { return string(err) }

type Account struct {
	ID                string      `json:"id"`
	Email             string      `json:"email"`
	Aliases           []string    `json:"aliases"`
	Provider          string      `json:"provider"`
	IMAP              IMAPConfig  `json:"imap"`
	SMTP              *MailServer `json:"smtp"`
	DefaultSenderName *string     `json:"defaultSenderName"`
	HasCredential     bool        `json:"hasCredential"`
	Status            string      `json:"status"`
	SyncMode          *string     `json:"syncMode"`
	MessageCount      int         `json:"messageCount"`
	UnreadCount       int         `json:"unreadCount"`
	SyncFolderCount   int         `json:"syncFolderCount"`
	LastSyncedAt      *string     `json:"lastSyncedAt"`
	LastError         *string     `json:"lastError"`
	CreatedAt         string      `json:"createdAt"`
	UpdatedAt         string      `json:"updatedAt"`
}

type SyncFolder struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
}

type accountConfig struct {
	Email             string           `json:"email"`
	Aliases           []string         `json:"aliases"`
	IMAP              IMAPConfig       `json:"imap"`
	SMTP              *MailServerInput `json:"smtp"`
	DefaultSenderName *string          `json:"defaultSenderName"`
	SyncFolders       []SyncFolder     `json:"syncFolders"`
}

type AccountOptions struct {
	Aliases           []string
	IMAP              *IMAPInput
	SMTP              *MailServerInput
	SMTPSet           bool // A set nil SMTP restores the provider preset.
	DefaultSenderName *string
}

type StoredAccount struct {
	ID, Email         string
	Password          string `json:"-"`
	Aliases           []string
	IMAP              IMAPConfig
	SMTP              *MailServer
	DefaultSenderName *string
	SyncFolders       []SyncFolder
}

type AccountUpdateResult struct {
	Account          Account
	RestartIMAP      bool
	AddressesChanged bool
	Reclassified     []MessageChange
}

const publicAccountSelect = `SELECT id, config_enc, status, NULLIF(sync_mode, ''), NULLIF(last_sync_at, ''), error_enc, created_at, updated_at,
	(SELECT COUNT(*) FROM messages WHERE account_id = accounts.id),
	(SELECT COUNT(*) FROM messages WHERE account_id = accounts.id AND is_read = 0)
	FROM accounts`

func (s *Store) ListAccounts(ctx context.Context) ([]Account, error) {
	return s.listAccounts(ctx, s.db)
}

func (s *Store) ListAccountIDs(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id FROM accounts ORDER BY sort_order, created_at, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) listAccounts(ctx context.Context, db database) ([]Account, error) {
	rows, err := db.QueryContext(ctx, publicAccountSelect+" ORDER BY sort_order, created_at, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	accounts := []Account{}
	for rows.Next() {
		account, err := s.scanPublicAccount(rows)
		if err != nil {
			return nil, err
		}
		accounts = append(accounts, account)
	}
	return accounts, rows.Err()
}

func (s *Store) scanPublicAccount(row interface{ Scan(...any) error }) (Account, error) {
	account := Account{HasCredential: true}
	var configEnc, errorEnc ciphertext
	if err := row.Scan(&account.ID, &configEnc, &account.Status, &account.SyncMode, &account.LastSyncedAt, &errorEnc,
		&account.CreatedAt, &account.UpdatedAt, &account.MessageCount, &account.UnreadCount); err != nil {
		return Account{}, err
	}
	config, err := s.readAccountConfig(configEnc)
	if err != nil {
		return Account{}, err
	}
	smtp, err := resolveSMTP(config.IMAP.Provider, config.SMTP)
	if err != nil {
		return Account{}, err
	}
	account.Email, account.Aliases, account.IMAP, account.SMTP = config.Email, config.Aliases, config.IMAP, smtp
	account.Provider, account.DefaultSenderName, account.SyncFolderCount = config.IMAP.Provider, config.DefaultSenderName, len(config.SyncFolders)
	if errorEnc != nil {
		err = s.crypto.decrypt(errorEnc, &account.LastError)
	}
	return account, err
}

func (s *Store) readAccountConfig(encrypted []byte) (accountConfig, error) {
	var config accountConfig
	if err := s.crypto.decrypt(encrypted, &config); err != nil {
		return config, err
	}
	if config.Aliases == nil {
		config.Aliases = []string{}
	}
	if config.SyncFolders == nil {
		config.SyncFolders = []SyncFolder{}
	}
	config.DefaultSenderName = senderName(config.DefaultSenderName)
	return config, nil
}

func (s *Store) CreateAccount(ctx context.Context, email, password string, input AccountOptions) (Account, error) {
	email = strings.ToLower(jsstring.TrimSpace(email))
	aliases, err := normalizeAliases(email, input.Aliases)
	if err != nil {
		return Account{}, err
	}
	var imapInput IMAPInput
	if input.IMAP != nil {
		imapInput = *input.IMAP
	}
	imap, err := resolveIMAP(email, imapInput)
	if err != nil {
		return Account{}, err
	}
	smtp, err := resolveSMTP(imap.Provider, input.SMTP)
	if err != nil {
		return Account{}, err
	}
	config := accountConfig{email, aliases, imap, smtpInput(smtp), senderName(input.DefaultSenderName), []SyncFolder{}}
	configEnc, err := s.crypto.encrypt(config)
	if err != nil {
		return Account{}, err
	}
	credential, err := s.crypto.encrypt(password)
	if err != nil {
		return Account{}, err
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return Account{}, err
	}
	now := accountTimestamp()
	_, err = s.db.ExecContext(ctx, `INSERT INTO accounts(id, email_hash, config_enc, credential_enc, status, sort_order, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'pending', (SELECT COALESCE(MAX(sort_order), -1) + 1 FROM accounts), ?, ?)`,
		id.String(), s.crypto.fingerprint(email), configEnc, credential, now, now)
	if err != nil {
		return Account{}, accountWriteError(err)
	}
	return Account{ID: id.String(), Email: email, Aliases: aliases, Provider: imap.Provider, IMAP: imap, SMTP: smtp,
		DefaultSenderName: config.DefaultSenderName, HasCredential: true, Status: "pending", CreatedAt: now, UpdatedAt: now}, nil
}

func (s *Store) GetStoredAccount(ctx context.Context, id string) (StoredAccount, error) {
	return s.getStoredAccount(ctx, s.db, id)
}

func (s *Store) getStoredAccount(ctx context.Context, db database, id string) (StoredAccount, error) {
	var configEnc, credentialEnc ciphertext
	err := db.QueryRowContext(ctx, "SELECT config_enc, credential_enc FROM accounts WHERE id = ?", id).Scan(&configEnc, &credentialEnc)
	if errors.Is(err, sql.ErrNoRows) {
		return StoredAccount{}, ErrAccountNotFound
	}
	if err != nil {
		return StoredAccount{}, err
	}
	config, err := s.readAccountConfig(configEnc)
	if err != nil {
		return StoredAccount{}, err
	}
	smtp, err := resolveSMTP(config.IMAP.Provider, config.SMTP)
	if err != nil {
		return StoredAccount{}, err
	}
	var password string
	if err := s.crypto.decrypt(credentialEnc, &password); err != nil {
		return StoredAccount{}, err
	}
	return StoredAccount{ID: id, Email: config.Email, Password: password, Aliases: config.Aliases,
		IMAP: config.IMAP, SMTP: smtp, DefaultSenderName: config.DefaultSenderName, SyncFolders: config.SyncFolders}, nil
}

func (s *Store) UpdateAccount(ctx context.Context, id string, email, password *string, input AccountOptions) (AccountUpdateResult, error) {
	var result AccountUpdateResult
	tx, err := s.begin(ctx, false)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	current, err := s.getStoredAccount(ctx, tx.database, id)
	if err != nil {
		return result, err
	}
	nextEmail := current.Email
	if email != nil {
		nextEmail = *email
	}
	nextEmail = strings.ToLower(jsstring.TrimSpace(nextEmail))
	aliases := input.Aliases
	if aliases == nil {
		aliases = current.Aliases
	}
	aliases, err = normalizeAliases(nextEmail, aliases)
	if err != nil {
		return result, err
	}
	imap := current.IMAP
	if input.IMAP != nil {
		imap, err = resolveIMAP(nextEmail, *input.IMAP)
		if err != nil {
			return result, err
		}
	}
	smtp := input.SMTP
	if !input.SMTPSet && imap.Provider == current.IMAP.Provider {
		smtp = smtpInput(current.SMTP)
	}
	resolvedSMTP, err := resolveSMTP(imap.Provider, smtp)
	if err != nil {
		return result, err
	}
	name := current.DefaultSenderName
	if input.DefaultSenderName != nil {
		name = senderName(input.DefaultSenderName)
	}
	config, err := s.crypto.encrypt(accountConfig{nextEmail, aliases, imap, smtpInput(resolvedSMTP), name, current.SyncFolders})
	if err != nil {
		return result, err
	}
	var credential ciphertext
	if password != nil {
		credential, err = s.crypto.encrypt(*password)
		if err != nil {
			return result, err
		}
	}
	restart := email != nil || password != nil || input.IMAP != nil
	_, err = tx.ExecContext(ctx, `UPDATE accounts SET email_hash = ?, config_enc = ?, credential_enc = COALESCE(NULLIF(?, ''), credential_enc),
		status = CASE WHEN ? THEN 'pending' ELSE status END, sync_mode = CASE WHEN ? THEN '' ELSE sync_mode END,
		error_enc = CASE WHEN ? THEN '' ELSE error_enc END, updated_at = ? WHERE id = ?`,
		s.crypto.fingerprint(nextEmail), config, credential, restart, restart, restart, accountTimestamp(), id)
	if err != nil {
		return result, accountWriteError(err)
	}
	account, err := s.scanPublicAccount(tx.QueryRowContext(ctx, publicAccountSelect+" WHERE id = ?", id))
	if err != nil {
		return result, err
	}
	result = AccountUpdateResult{Account: account, RestartIMAP: restart,
		AddressesChanged: current.Email != nextEmail || !slices.Equal(current.Aliases, aliases)}
	if result.AddressesChanged {
		current.Email, current.Aliases = nextEmail, aliases
		result.Reclassified, err = s.reclassifyAccountMessages(ctx, tx, current)
		if err != nil {
			return result, err
		}
	}
	return result, tx.Commit()
}

func (s *Store) ReorderAccounts(ctx context.Context, ids []string) ([]Account, error) {
	const invalidOrder = InputError("账号排序数据无效")
	tx, err := s.begin(ctx, false)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM accounts").Scan(&count); err != nil {
		return nil, err
	}
	if len(ids) != count {
		return nil, invalidOrder
	}
	seen := make(map[string]bool, count)
	for position, id := range ids {
		if seen[id] {
			return nil, invalidOrder
		}
		seen[id] = true
		result, err := tx.ExecContext(ctx, "UPDATE accounts SET sort_order = ? WHERE id = ?", position, id)
		if err != nil {
			return nil, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, invalidOrder
		}
	}
	accounts, err := s.listAccounts(ctx, tx.database)
	if err != nil {
		return nil, err
	}
	return accounts, tx.Commit()
}

func (s *Store) DeleteAccount(ctx context.Context, id string) error {
	tx, err := s.begin(ctx, false)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := s.getStoredAccount(ctx, tx.database, id); err != nil {
		return err
	}
	// PocketBase applies relationship cascades to record deletes, not SQL statements.
	if _, err := tx.ExecContext(ctx, "DELETE FROM messages WHERE account_id = ?", id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM folders WHERE account_id = ?", id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM accounts WHERE id = ?", id); err != nil {
		return err
	}
	return tx.Commit()
}

func smtpInput(server *MailServer) *MailServerInput {
	if server == nil {
		return nil
	}
	return &MailServerInput{Host: server.Host, Port: &server.Port, Secure: &server.Secure}
}

func accountWriteError(err error) error {
	var constraint *sqlite.Error
	if errors.As(err, &constraint) && constraint.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE {
		return ErrAccountExists
	}
	return err
}

func accountTimestamp() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

func senderName(input *string) *string {
	if input == nil {
		return nil
	}
	name := jsstring.TrimSpace(*input)
	if name == "" {
		return nil
	}
	return &name
}

func normalizeAliases(email string, aliases []string) ([]string, error) {
	normalized := make([]string, 0, len(aliases))
	seen := make(map[string]bool, len(aliases))
	for _, alias := range aliases {
		alias = strings.ToLower(jsstring.TrimSpace(alias))
		if alias == email {
			return nil, InputError("别名邮箱不能与主邮箱相同")
		}
		normalized = append(normalized, alias)
		seen[alias] = true
	}
	if len(seen) != len(normalized) {
		return nil, InputError("别名邮箱不能重复")
	}
	return normalized, nil
}
