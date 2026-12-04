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
	"strings"
	"sync"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	_ "github.com/pocketbase/pocketbase/migrations"
)

const keyCheck = "email2api-key-check-v1"

var ErrDatabaseToken = errors.New("EMAIL2API_TOKEN cannot decrypt the existing database")

type Store struct {
	app    *core.BaseApp
	db     database
	crypto databaseCrypto
	close  func() error
}

func Open(path, token string, pollIntervalSeconds int) (*Store, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	dir := strings.TrimSuffix(path, filepath.Ext(path)) + "-pocketbase"
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	app := core.NewBaseApp(core.BaseAppConfig{DataDir: dir, DBConnect: func(path string) (*dbx.DB, error) {
		uri := sqliteFileURI(path)
		return core.DefaultDBConnect(uri.String())
	}})
	closeApp := sync.OnceValue(func() error {
		return app.OnTerminate().Trigger(&core.TerminateEvent{App: app}, func(e *core.TerminateEvent) error {
			return e.App.ResetBootstrapState()
		})
	})
	if err := app.Bootstrap(); err != nil {
		closeApp()
		return nil, fmt.Errorf("open PocketBase: %w", err)
	}
	keys, err := initializePocketBase(app, path, token, pollIntervalSeconds)
	if err != nil {
		closeApp()
		return nil, fmt.Errorf("open email2api database: %w", err)
	}
	return &Store{app: app, db: database{app.DB()}, crypto: keys, close: closeApp}, nil
}

func (s *Store) Close() error {
	return s.close()
}

func sqliteFileURI(path string) url.URL {
	return url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
}

func initializeLegacy(db *sql.DB, token string, pollIntervalSeconds int) (databaseCrypto, error) {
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
	return keys, keys.verify(check)
}
