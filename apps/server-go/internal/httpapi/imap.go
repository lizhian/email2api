package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/lizhian/email2api/apps/server-go/internal/imapmail"
	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

type imapRoutes struct {
	db         *store.Store
	events     *events
	options    imapclient.Options
	supervisor *accountSupervisor
}

func (a *imapRoutes) requestContext(r *http.Request) (context.Context, func()) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	stop := context.AfterFunc(a.supervisor.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func (a *imapRoutes) test(w http.ResponseWriter, r *http.Request) {
	ctx, done := a.requestContext(r)
	defer done()
	account, err := a.db.GetStoredAccount(ctx, r.PathValue("id"))
	if err != nil {
		writeConfigResult(w, 200, nil, err)
		return
	}
	_, closeSession, err := imapmail.Dial(ctx, account, &a.options)
	if err != nil {
		writeError(w, 502, "IMAP_CONNECTION_FAILED", "IMAP 连接失败")
		return
	}
	defer closeSession()
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *imapRoutes) discover(ctx context.Context, account store.StoredAccount) ([]imapmail.Mailbox, error) {
	client, closeSession, err := imapmail.Dial(ctx, account, &a.options)
	if err != nil {
		return nil, err
	}
	defer closeSession()
	return imapmail.List(client)
}

func (a *imapRoutes) mailboxes(w http.ResponseWriter, r *http.Request) {
	ctx, done := a.requestContext(r)
	defer done()
	account, err := a.db.GetStoredAccount(ctx, r.PathValue("id"))
	if err != nil {
		writeConfigResult(w, 200, nil, err)
		return
	}
	items, err := a.discover(ctx, account)
	if err != nil {
		writeError(w, 502, "IMAP_MAILBOX_LIST_FAILED", "无法读取 IMAP 文件夹")
		return
	}
	for _, folder := range account.SyncFolders {
		i := slices.IndexFunc(items, func(box imapmail.Mailbox) bool { return box.Path == folder.Path })
		if i < 0 {
			items = append(items, imapmail.Mailbox{Path: folder.Path, Name: folder.Path, Kind: "custom",
				Selectable: true, SelectedMode: &folder.Mode})
		} else if items[i].Selectable {
			items[i].SelectedMode = &folder.Mode
		}
	}
	paths := make([]string, len(items))
	for i, box := range items {
		paths[i] = box.Path
	}
	counts, err := a.db.MailboxCounts(ctx, account.ID, paths)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	for i := range items {
		items[i].CachedMessageCount = counts[i]
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (a *imapRoutes) updateFolders(w http.ResponseWriter, r *http.Request) {
	fields, v := readConfigBody(w, r)
	if v == nil || (fields == nil && !v.valid(w)) {
		return
	}
	folders := parseSyncFolders(v, fields["folders"])
	if !v.valid(w) {
		return
	}
	ctx, done := a.requestContext(r)
	defer done()
	account, err := a.db.GetStoredAccount(ctx, r.PathValue("id"))
	if err != nil {
		writeConfigResult(w, 200, nil, err)
		return
	}
	items, err := a.discover(ctx, account)
	if err != nil {
		writeError(w, 502, "IMAP_SYNC_FOLDER_UPDATE_FAILED", "同步文件夹保存失败")
		return
	}
	for _, folder := range folders {
		available := slices.ContainsFunc(items, func(box imapmail.Mailbox) bool { return box.Path == folder.Path && box.Selectable })
		existing := slices.ContainsFunc(account.SyncFolders, func(box store.SyncFolder) bool { return box.Path == folder.Path })
		if !available && !existing {
			writeError(w, 400, "VALIDATION_ERROR", "同步文件夹不可用："+folder.Path)
			return
		}
	}
	a.supervisor.lifecycle.Lock()
	active := a.supervisor.stopAccount(account.ID)
	result, changes, err := a.db.UpdateSyncFolders(ctx, account, folders)
	if err == nil {
		a.events.messages(changes)
	}
	if active || (err == nil && a.supervisor.started) {
		a.supervisor.startAccount(account.ID)
	}
	a.supervisor.lifecycle.Unlock()
	if errors.Is(err, store.ErrSyncConfigChanged) {
		writeError(w, 502, "IMAP_SYNC_FOLDER_UPDATE_FAILED", "同步文件夹保存失败")
		return
	}
	writeConfigResult(w, 200, result, err)
}

func parseSyncFolders(v *configValidation, raw json.RawMessage) []store.SyncFolder {
	values := configValue[[]json.RawMessage](v, "folders", raw, "array")
	if values == nil {
		return nil
	}
	if len(*values) > 20 {
		v.add("folders", "Too big: expected array to have <=20 items")
	}
	seen := make(map[string]bool)
	folders := make([]store.SyncFolder, 0, len(*values))
	idle := 0
	for _, raw := range *values {
		if fields := configValue[configObject](v, "folders", raw, "object"); fields != nil {
			path := configString(v, "folders", (*fields)["path"], true, 1, 1000)
			mode := configValue[string](v, "folders", (*fields)["mode"], "string")
			if mode != nil {
				switch *mode {
				case "idle":
					idle++
				case "polling":
				default:
					v.add("folders", `Invalid option: expected one of "idle"|"polling"`)
				}
			}
			if path != nil && mode != nil {
				seen[*path] = true
				folders = append(folders, store.SyncFolder{Path: *path, Mode: *mode})
			}
		}
	}
	if len(seen) != len(folders) {
		v.add("folders", "同步文件夹不能重复")
	}
	if idle > 5 {
		v.add("folders", "最多可为 5 个自定义文件夹启用 IDLE")
	}
	return folders
}

func (a *imapRoutes) sync(w http.ResponseWriter, r *http.Request) {
	s := a.supervisor
	s.lifecycle.Lock()
	account, err := a.db.GetStoredAccount(r.Context(), r.PathValue("id"))
	if err != nil {
		s.lifecycle.Unlock()
		writeConfigResult(w, 202, nil, err)
		return
	}
	worker := s.startAccount(account.ID)
	if worker == nil {
		s.lifecycle.Unlock()
		writeError(w, 503, "INTERNAL_ERROR", "服务器正在关闭")
		return
	}
	status := worker.trigger()
	s.lifecycle.Unlock()
	writeJSON(w, 202, map[string]string{"status": status})
}
