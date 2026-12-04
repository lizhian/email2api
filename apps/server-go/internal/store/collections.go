package store

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

const metaCollection = "email2api_meta"

func initializePocketBase(app core.App, legacyPath, token string, interval int) (databaseCrypto, error) {
	var keys databaseCrypto
	err := app.RunInTransaction(func(tx core.App) error {
		_, err := tx.FindCollectionByNameOrId(metaCollection)
		if err == nil {
			var salt, check ciphertext
			err := tx.DB().NewQuery(`SELECT
				(SELECT value FROM email2api_meta WHERE id = 'encryption_salt'),
				(SELECT value FROM email2api_meta WHERE id = 'key_check')`).Row(&salt, &check)
			if err != nil {
				return err
			}
			if salt == nil || check == nil {
				return ErrDatabaseToken
			}
			keys, err = deriveKeys(token, salt)
			if err != nil {
				return err
			}
			return keys.verify(check)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := createCollections(tx); err != nil {
			return err
		}
		var imported bool
		keys, imported, err = importLegacy(tx, legacyPath, token, interval)
		if err != nil {
			return err
		}
		if imported {
			return nil
		}
		salt := make(ciphertext, 32)
		rand.Read(salt)
		keys, err = deriveKeys(token, salt)
		if err != nil {
			return err
		}
		check, err := keys.encrypt(keyCheck)
		if err != nil {
			return err
		}
		for id, value := range map[string]ciphertext{"encryption_salt": salt, "key_check": check} {
			if _, err := tx.DB().Insert(metaCollection, dbx.Params{"id": id, "value": value}).Execute(); err != nil {
				return err
			}
		}
		_, err = tx.DB().Insert("settings", dbx.Params{
			"id": "1", "max_messages_per_account": 100, "poll_interval_seconds": interval, "page_size": 100,
			"max_concurrent_downloads": 3, "max_attachment_size_mb": 100,
		}).Execute()
		return err
	})
	return keys, err
}

func createCollections(app core.App) error {
	text := func(name string) core.Field { return &core.TextField{Name: name, Required: true} }
	encrypted := func(name string, required bool) core.Field {
		return &core.TextField{Name: name, Required: required, Hidden: true, Max: 512 << 20}
	}
	number := func(name string, min, max float64) core.Field {
		return &core.NumberField{Name: name, OnlyInt: true, Min: &min, Max: &max}
	}
	choice := func(name string, required bool, values ...string) core.Field {
		return &core.SelectField{Name: name, Values: values, MaxSelect: 1, Required: required}
	}
	collection := func(name string, fields ...core.Field) *core.Collection {
		result := core.NewBaseCollection(name)
		id := result.Fields.GetByName("id").(*core.TextField)
		id.Min, id.Max, id.Pattern = 1, 255, `^[A-Za-z0-9_-]+$`
		result.Fields.Add(fields...)
		return result
	}
	meta := collection(metaCollection, encrypted("value", true))
	settings := collection("settings",
		number("max_messages_per_account", 1, 10000), number("poll_interval_seconds", 5, 3600), number("page_size", 10, 100),
		number("max_concurrent_downloads", 1, 10), number("max_attachment_size_mb", 1, 1024),
		&core.BoolField{Name: "auto_load_remote_images"}, encrypted("remote_image_allowlist_enc", false), encrypted("default_sender_name_enc", false),
	)
	accounts := collection("accounts", text("email_hash"), encrypted("config_enc", true), encrypted("credential_enc", true),
		text("status"), choice("sync_mode", false, "idle", "polling"), &core.TextField{Name: "last_sync_at"},
		encrypted("error_enc", false), &core.NumberField{Name: "sort_order", OnlyInt: true}, text("created_at"), text("updated_at"),
	)
	accounts.AddIndex("email2api_accounts_email", true, "email_hash", "")
	accountField := func() core.Field {
		return &core.RelationField{Name: "account_id", CollectionId: accounts.Id, MaxSelect: 1, Required: true, CascadeDelete: true}
	}
	folders := collection("folders", accountField(), text("mailbox_key"), choice("kind", true, "inbox", "junk", "custom"),
		encrypted("path_enc", true), text("uid_validity"), text("synced_at"),
	)
	folders.AddIndex("email2api_folders_mailbox", true, "account_id, mailbox_key", "")
	messages := collection("messages", accountField(), choice("folder_kind", true, "inbox", "junk"), text("mailbox_key"),
		encrypted("mailbox_path_enc", true), number("uid", 1, 4294967295), text("uid_validity"), &core.BoolField{Name: "is_read"},
		text("display_time"), &core.BoolField{Name: "has_attachments"}, encrypted("content_enc", true), text("created_at"), text("updated_at"),
	)
	messages.AddIndex("email2api_messages_uid", true, "account_id, mailbox_key, uid_validity, uid", "")
	messages.AddIndex("messages_list_idx", false, "display_time DESC, id DESC", "")
	messages.AddIndex("messages_account_idx", false, "account_id, display_time DESC, id DESC", "")
	messages.AddIndex("messages_view_idx", false, "folder_kind, is_read, display_time DESC", "")
	for _, schema := range []*core.Collection{meta, settings, accounts, folders, messages} {
		if err := app.Save(schema); err != nil {
			return fmt.Errorf("create PocketBase collection %s: %w", schema.Name, err)
		}
	}
	return nil
}
