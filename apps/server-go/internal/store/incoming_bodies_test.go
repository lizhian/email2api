package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lizhian/email2api/apps/server-go/internal/mailcontent"
)

func TestStagedMailboxBodiesCommitAndRollback(t *testing.T) {
	ctx := t.Context()
	db, err := Open(filepath.Join(t.TempDir(), "test.db"), "test-token", 60)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	created, err := db.CreateAccount(ctx, "fixture@gmail.com", "fixture-password", AccountOptions{})
	if err != nil {
		t.Fatal(err)
	}
	account, err := db.GetStoredAccount(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	window := MailboxWindow{Path: "INBOX", Kind: "inbox", Validity: 1, Messages: []IncomingMessage{
		{UID: 1, DisplayTime: "2026-11-01T12:00:00.000Z"},
		{UID: 2, DisplayTime: "2026-11-02T12:00:00.000Z"},
	}}
	defer window.CloseStagedBodies()
	first := &mailcontent.Content{Text: "first private body", Attachments: []mailcontent.Attachment{}}
	second := &mailcontent.Content{Text: "second private body", Attachments: []mailcontent.Attachment{}}
	if err := db.StageMailboxBody(&window, 0, first); err != nil {
		t.Fatal(err)
	}
	file := window.bodies.file
	// A sparse gap tests crossing the old 64 MiB window limit with small fixtures.
	if err := file.Truncate(64 << 20); err != nil {
		t.Fatal(err)
	}
	if err := db.StageMailboxBody(&window, 1, second); err != nil {
		t.Fatal(err)
	}
	staged := window.Messages[1]
	sealed := make([]byte, staged.bodySize)
	if _, err := file.ReadAt(sealed, staged.bodyOffset); err != nil {
		t.Fatal(err)
	}
	if staged.bodyOffset < 64<<20 || bytes.Contains(sealed, []byte(second.Text)) {
		t.Fatal("second body was not encrypted beyond the old aggregate limit")
	}
	changes, err := db.SaveMailboxWindow(ctx, account, window)
	if err != nil || len(changes) != 1 || len(changes[0].AddedIDs) != 2 {
		t.Fatalf("save staged window: %+v, %v", changes, err)
	}
	for i, content := range []*mailcontent.Content{first, second} {
		message, err := db.GetMessage(ctx, changes[0].AddedIDs[i])
		if err != nil || message.Text != content.Text {
			t.Fatalf("load staged message %d: %+v, %v", i, message, err)
		}
	}
	if err := file.Truncate(staged.bodyOffset); err != nil {
		t.Fatal(err)
	}
	window.Validity = 2
	if _, err := db.SaveMailboxWindow(ctx, account, window); err == nil {
		t.Fatal("committed a window with an incomplete staged body")
	}
	for _, id := range changes[0].AddedIDs {
		if _, err := db.GetMessage(ctx, id); err != nil {
			t.Fatalf("failed window replaced previous cache: %v", err)
		}
	}
	window.CloseStagedBodies()
	if _, err := file.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("staging file remained open: %v", err)
	}
	if _, err := os.Stat(file.Name()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging file remained on disk: %v", err)
	}
}
