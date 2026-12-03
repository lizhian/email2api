package httpapi

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/lizhian/email2api/apps/server-go/internal/imapmail"
	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

type mailActionRoutes struct {
	*imapRoutes
	reads     map[string]chan struct{}
	readMu    sync.Mutex
	downloads *downloadLimiter
}

func (a *imapRoutes) mailActionContext(r *http.Request) (context.Context, func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx.Err() != nil {
		return nil, nil
	}
	a.workers.Add(1)
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(a.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
		a.workers.Done()
	}
}

func (a *mailActionRoutes) lockRead(ctx context.Context, accountID string) (func(), error) {
	for ctx.Err() == nil {
		a.readMu.Lock()
		active := a.reads[accountID]
		if active == nil {
			active = make(chan struct{})
			a.reads[accountID] = active
			a.readMu.Unlock()
			return func() {
				a.readMu.Lock()
				delete(a.reads, accountID)
				close(active)
				a.readMu.Unlock()
			}, nil
		}
		a.readMu.Unlock()
		select {
		case <-active:
		case <-ctx.Done():
		}
	}
	return nil, ctx.Err()
}

func (a *mailActionRoutes) markRead(w http.ResponseWriter, r *http.Request) {
	fields, v := readConfigBody(w, r)
	if v == nil || (fields == nil && !v.valid(w)) {
		return
	}
	read := configValue[bool](v, "read", fields["read"], "boolean")
	if !v.valid(w) {
		return
	}
	ctx, done := a.mailActionContext(r)
	if ctx == nil {
		writeError(w, 502, "IMAP_UPDATE_FAILED", "IMAP 标记失败")
		return
	}
	defer done()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	account, location, err := a.db.MessageLocation(ctx, r.PathValue("id"))
	if errors.Is(err, store.ErrMessageNotFound) {
		writeError(w, 404, "MESSAGE_NOT_FOUND", err.Error())
		return
	}
	if err != nil || !a.markOneRead(ctx, account, location, *read) {
		writeError(w, 502, "IMAP_UPDATE_FAILED", "IMAP 标记失败")
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true, "read": *read})
}

func (a *mailActionRoutes) markOneRead(ctx context.Context, account store.StoredAccount, location store.MessageLocation, read bool) bool {
	unlock, err := a.lockRead(ctx, account.ID)
	if err != nil {
		return false
	}
	defer unlock()
	if err := a.db.CheckMessageLocation(ctx, account, &location); err != nil {
		return false
	}
	client, closeSession, err := imapmail.Dial(ctx, account, &a.options)
	if err != nil {
		return false
	}
	defer closeSession()
	count, err := a.updateRead(ctx, client, account, []store.MessageLocation{location}, read)
	return err == nil && count == 1
}

func (a *mailActionRoutes) markAllRead(w http.ResponseWriter, r *http.Request) {
	ctx, done := a.mailActionContext(r)
	if ctx == nil {
		writeError(w, 502, "IMAP_UPDATE_FAILED", "IMAP 批量标记失败")
		return
	}
	defer done()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	count, failed, err := a.readAll(ctx, r.PathValue("id"))
	if errors.Is(err, store.ErrAccountNotFound) {
		writeError(w, 404, "ACCOUNT_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeError(w, 502, "IMAP_UPDATE_FAILED", "IMAP 批量标记失败")
		return
	}
	status := http.StatusOK
	if len(failed) > 0 {
		status = http.StatusMultiStatus
	}
	writeJSON(w, status, struct {
		Count         int      `json:"count"`
		FailedFolders []string `json:"failedFolders"`
	}{count, failed})
}

func (a *mailActionRoutes) readAll(ctx context.Context, accountID string) (int, []string, error) {
	unlock, err := a.lockRead(ctx, accountID)
	if err != nil {
		return 0, nil, err
	}
	defer unlock()
	failed := []string{}
	account, locations, err := a.db.UnreadMessageLocations(ctx, accountID)
	if err != nil || len(locations) == 0 {
		return 0, failed, err
	}
	client, closeSession, err := imapmail.Dial(ctx, account, &a.options)
	if err != nil {
		return 0, nil, err
	}
	defer closeSession()
	count := 0
	for len(locations) > 0 {
		first := locations[0]
		end := 1
		for end < len(locations) && locations[end].Path == first.Path && locations[end].Validity == first.Validity {
			end++
		}
		committed, err := a.updateRead(ctx, client, account, locations[:end], true)
		count += committed
		if (err != nil || committed != end) && !slices.Contains(failed, first.Folder) {
			failed = append(failed, first.Folder)
		}
		locations = locations[end:]
	}
	return count, failed, nil
}

func (a *imapRoutes) updateRead(ctx context.Context, client *imapclient.Client, account store.StoredAccount, locations []store.MessageLocation, read bool) (int, error) {
	if err := imapmail.SelectMessageMailbox(client, locations[0], false); err != nil {
		return 0, err
	}
	var location *store.MessageLocation
	if len(locations) == 1 {
		location = &locations[0]
	}
	if err := a.db.CheckMessageLocation(ctx, account, location); err != nil {
		return 0, err
	}
	confirmed, err := imapmail.StoreSeen(client, locations, read)
	if err != nil || len(confirmed) == 0 {
		return 0, err
	}
	commit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	changes, err := a.db.UpdateMessageRead(commit, account, confirmed, read)
	if err != nil {
		return 0, err
	}
	a.events.messages(changes)
	count := 0
	for _, change := range changes {
		count += len(change.UpdatedIDs)
	}
	return count, nil
}
