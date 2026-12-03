package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

const keyCheck = "email2api-key-check-v1"

var ErrDatabaseToken = errors.New("EMAIL2API_TOKEN cannot decrypt the existing database")

type Store struct {
	db     *sql.DB
	crypto databaseCrypto
}

func Open(path, token string, pollIntervalSeconds int) (*Store, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	dsn := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_txlock=immediate"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	keys, err := initialize(db, token, pollIntervalSeconds)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("open email2api database: %w", err)
	}
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode = WAL").Scan(&mode); err != nil {
		db.Close()
		return nil, fmt.Errorf("enable SQLite WAL: %w", err)
	}
	if mode != "wal" {
		db.Close()
		return nil, fmt.Errorf("could not enable SQLite WAL (journal mode %s)", mode)
	}
	return &Store{db: db, crypto: keys}, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func initialize(db *sql.DB, token string, pollIntervalSeconds int) (databaseCrypto, error) {
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		return databaseCrypto{}, err
	}
	defer tx.Rollback()

	keys, err := verifyKey(tx, token)
	if err != nil {
		return databaseCrypto{}, err
	}
	if err := migrate(tx, keys, pollIntervalSeconds); err != nil {
		return databaseCrypto{}, err
	}
	return keys, tx.Commit()
}

func verifyKey(tx *sql.Tx, token string) (databaseCrypto, error) {
	if _, err := tx.Exec("CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value BLOB NOT NULL)"); err != nil {
		return databaseCrypto{}, err
	}
	var salt, check []byte
	err := tx.QueryRow(`SELECT
		(SELECT value FROM meta WHERE key = 'encryption_salt'),
		(SELECT value FROM meta WHERE key = 'key_check')`).Scan(&salt, &check)
	if err != nil {
		return databaseCrypto{}, err
	}
	if salt == nil || check == nil {
		var initialized bool
		err = tx.QueryRow(`SELECT EXISTS(
			SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name IN ('accounts', 'folders', 'messages', 'settings')
		)`).Scan(&initialized)
		if err != nil {
			return databaseCrypto{}, err
		}
		if initialized {
			return databaseCrypto{}, ErrDatabaseToken
		}
	}
	if salt == nil {
		salt = make([]byte, 32)
		rand.Read(salt)
		if _, err := tx.Exec("INSERT INTO meta(key, value) VALUES ('encryption_salt', ?)", salt); err != nil {
			return databaseCrypto{}, err
		}
	}
	keys, err := deriveKeys(token, salt)
	if err != nil {
		return databaseCrypto{}, err
	}
	if check == nil {
		check, err = keys.encrypt(keyCheck)
		if err != nil {
			return databaseCrypto{}, err
		}
		_, err = tx.Exec("INSERT INTO meta(key, value) VALUES ('key_check', ?)", check)
		return keys, err
	}
	var checkValue string
	if keys.decrypt(check, &checkValue) != nil || checkValue != keyCheck {
		return databaseCrypto{}, ErrDatabaseToken
	}
	return keys, nil
}
