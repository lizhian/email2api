package store

import (
	"cmp"
	"context"
	"slices"
)

const retentionOrder = "display_time DESC, folder_kind ASC, mailbox_key ASC, uid DESC"

func (s *Store) PlanRetention(ctx context.Context, account string, window MailboxWindow, limit int) error {
	type candidate struct {
		date, folder, key string
		uid               uint32
		incoming          *IncomingMessage
	}
	var candidates []candidate
	key, folder := s.crypto.mailboxKey(window.Path), window.Folder()
	args := []any{account, key}
	where := "account_id = ? AND mailbox_key != ?"
	for i := range window.Messages {
		message := &window.Messages[i]
		candidates = append(candidates, candidate{message.DisplayTime, folder, key, message.UID, message})
	}
	if window.Kind == "inbox" || window.Kind == "junk" {
		where += " AND mailbox_key NOT IN (SELECT mailbox_key FROM folders WHERE account_id = ? AND kind = ?)"
		args = append(args, account, window.Kind)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT display_time, folder_kind, mailbox_key, uid FROM messages WHERE `+where+
		" ORDER BY "+retentionOrder+" LIMIT ?", append(args, limit)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var item candidate
		if err := rows.Scan(&item.date, &item.folder, &item.key, &item.uid); err != nil {
			return err
		}
		candidates = append(candidates, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Match retentionOrder so planning and eviction select the same messages.
	slices.SortFunc(candidates, func(a, b candidate) int {
		return cmp.Or(cmp.Compare(b.date, a.date), cmp.Compare(a.folder, b.folder), cmp.Compare(a.key, b.key), cmp.Compare(b.uid, a.uid))
	})
	for _, item := range candidates[min(limit, len(candidates)):] {
		if item.incoming != nil {
			item.incoming.Omit = true
		}
	}
	return nil
}
