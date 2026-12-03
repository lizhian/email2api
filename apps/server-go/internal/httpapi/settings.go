package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

type settingsRoutes struct {
	db              *store.Store
	events          *events
	supervisor      *accountSupervisor
	downloadLimiter *downloadLimiter
}

func (s settingsRoutes) get(w http.ResponseWriter, r *http.Request) {
	settings, err := s.db.GetSettings(r.Context())
	writeConfigResult(w, 200, settings, err)
}

func (s settingsRoutes) update(w http.ResponseWriter, r *http.Request) {
	fields, v := readConfigBody(w, r)
	if v == nil {
		return
	}
	if fields == nil {
		v.valid(w)
		return
	}
	var update store.SettingsUpdate
	recognized := false
	for _, field := range []struct {
		name     string
		min, max int
		dest     **int
	}{
		{"maxMessagesPerAccount", 1, 10000, &update.MaxMessagesPerAccount},
		{"pollIntervalSeconds", 5, 3600, &update.PollIntervalSeconds},
		{"pageSize", 10, 100, &update.PageSize},
		{"maxConcurrentDownloads", 1, 10, &update.MaxConcurrentDownloads},
		{"maxAttachmentSizeMb", 1, 1024, &update.MaxAttachmentSizeMB},
	} {
		if raw, exists := fields[field.name]; exists {
			*field.dest = configInt(v, field.name, raw, field.min, field.max)
			recognized = true
		}
	}
	if raw, exists := fields["autoLoadRemoteImages"]; exists {
		update.AutoLoadRemoteImages = configValue[bool](v, "autoLoadRemoteImages", raw, "boolean")
		recognized = true
	}
	if raw, exists := fields["remoteImageAllowlist"]; exists {
		update.RemoteImageAllowlist = configStrings(v, "remoteImageAllowlist", raw, 200, func(item json.RawMessage) *string {
			return configEmail(v, "remoteImageAllowlist", item, true)
		})
		recognized = true
	}
	if raw, exists := fields["defaultSenderName"]; exists {
		update.DefaultSenderName = configSender(v, raw, false)
		recognized = true
	}
	if !recognized {
		v.FormErrors = append(v.FormErrors, "至少提供一个设置字段")
	}
	if !v.valid(w) {
		return
	}
	result, err := s.db.UpdateSettings(r.Context(), update)
	if err == nil && result.PreviousPollIntervalSeconds != result.Settings.PollIntervalSeconds {
		s.supervisor.pollChanged()
	}
	if err == nil && update.MaxConcurrentDownloads != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		s.downloadLimiter.refresh(ctx)
		cancel()
	}
	if err == nil {
		for _, removed := range result.Deleted {
			s.events.messages([]store.MessageChange{{AccountID: removed.AccountID, Folder: removed.Folder, DeletedIDs: removed.IDs}})
		}
	}
	writeConfigResult(w, 200, result.Settings, err)
}
