package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"

	"github.com/pocketbase/dbx"
)

type database struct{ dbx.Builder }

type transaction struct {
	database
	tx *dbx.Tx
}

func (tx transaction) Commit() error   { return tx.tx.Commit() }
func (tx transaction) Rollback() error { return tx.tx.Rollback() }

func (s *Store) begin(ctx context.Context, readOnly bool) (transaction, error) {
	db := s.app.NonconcurrentDB()
	if readOnly {
		db = s.app.ConcurrentDB()
	}
	tx, err := db.(*dbx.DB).BeginTx(ctx, &sql.TxOptions{ReadOnly: readOnly})
	return transaction{database{tx}, tx}, err
}

// All statements are internal. PocketBase's query builder binds values by name.
func (db database) query(ctx context.Context, statement string, args []any) *dbx.Query {
	if len(args) == 0 {
		return db.NewQuery(statement).WithContext(ctx)
	}
	parts := strings.Split(statement, "?")
	if len(parts) != len(args)+1 {
		query := db.NewQuery(statement)
		query.LastError = fmt.Errorf("PocketBase query parameter count: got %d, want %d", len(args), len(parts)-1)
		return query
	}
	var query strings.Builder
	params := make(dbx.Params, len(args))
	for i, part := range parts {
		if i > 0 {
			name := "p" + strconv.Itoa(i)
			query.WriteString("{:" + name + "}")
			params[name] = args[i-1]
		}
		query.WriteString(part)
	}
	return db.NewQuery(query.String()).WithContext(ctx).Bind(params)
}

func (db database) QueryContext(ctx context.Context, statement string, args ...any) (*dbx.Rows, error) {
	return db.query(ctx, statement, args).Rows()
}

func (db database) QueryRowContext(ctx context.Context, statement string, args ...any) rowScanner {
	return rowScanner(db.query(ctx, statement, args).Row)
}

func (db database) ExecContext(ctx context.Context, statement string, args ...any) (sql.Result, error) {
	return db.query(ctx, statement, args).Execute()
}

type rowScanner func(...any) error

func (scan rowScanner) Scan(dest ...any) error { return scan(dest...) }

// PocketBase text fields store the original encrypted bytes in Base64.
type ciphertext []byte

func (value ciphertext) Value() (driver.Value, error) {
	return base64.StdEncoding.EncodeToString(value), nil
}

func (value *ciphertext) Scan(src any) error {
	if src == nil || src == "" {
		*value = nil
		return nil
	}
	text, ok := src.(string)
	if !ok {
		return fmt.Errorf("invalid ciphertext storage type %T", src)
	}
	data, err := base64.StdEncoding.DecodeString(text)
	*value = data
	return err
}
