package httpapi_test

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
)

func TestSettingsPatch(t *testing.T) {
	server := configServer(t, filepath.Join(t.TempDir(), "email2api.db"))
	const path = "/api/v1/settings"
	assertSettings := func(body []byte, expected string) {
		t.Helper()
		var got, want any
		require(t, json.Unmarshal(body, &got))
		require(t, json.Unmarshal([]byte(expected), &want))
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("settings: got %s, want %s", body, expected)
		}
	}
	const defaults = `{"maxMessagesPerAccount":100,"pollIntervalSeconds":25,"pageSize":100,"maxConcurrentDownloads":3,"maxAttachmentSizeMb":100,
		"autoLoadRemoteImages":false,"remoteImageAllowlist":[],"defaultSenderName":""}`
	assertSettings(configRequest(t, server, "GET", path, "", 200), defaults)
	for _, payload := range []string{
		`{"maxMessagesPerAccount":0,"pollIntervalSeconds":3601,"pageSize":101,"maxConcurrentDownloads":11,"maxAttachmentSizeMb":1025}`,
		`{"maxMessagesPerAccount":10001,"pollIntervalSeconds":4,"pageSize":9,"maxConcurrentDownloads":0,"maxAttachmentSizeMb":0}`,
		`{"pageSize":10.5}`, `{"pageSize":"20"}`, `{"autoLoadRemoteImages":"false"}`, `{"remoteImageAllowlist":["invalid"]}`,
		`{"remoteImageAllowlist":null}`, `{"defaultSenderName":null}`, `{"defaultSenderName":"Two\nLines"}`, `{"unknown":123}`,
	} {
		configRequest(t, server, "PATCH", path, payload, 400)
	}
	assertSettings(configRequest(t, server, "GET", path, "", 200), defaults)
	assertSettings(configRequest(t, server, "PATCH", path,
		`{"maxMessagesPerAccount":3,"pollIntervalSeconds":30,"pageSize":2e1,"maxConcurrentDownloads":2,"maxAttachmentSizeMb":64,
		"autoLoadRemoteImages":true,"remoteImageAllowlist":[" Trusted@Example.com ","trusted@example.com","Images@Example.com"],"defaultSenderName":" Operations "}`, 200),
		`{"maxMessagesPerAccount":3,"pollIntervalSeconds":30,"pageSize":20,"maxConcurrentDownloads":2,"maxAttachmentSizeMb":64,
		"autoLoadRemoteImages":true,"remoteImageAllowlist":["trusted@example.com","images@example.com"],"defaultSenderName":"Operations"}`)
	assertSettings(configRequest(t, server, "PATCH", path, `{"autoLoadRemoteImages":false,"remoteImageAllowlist":[],"defaultSenderName":""}`, 200),
		`{"maxMessagesPerAccount":3,"pollIntervalSeconds":30,"pageSize":20,"maxConcurrentDownloads":2,"maxAttachmentSizeMb":64,
		"autoLoadRemoteImages":false,"remoteImageAllowlist":[],"defaultSenderName":""}`)
}

func TestConcurrentSettingsPatchesKeepBothChanges(t *testing.T) {
	server := configServer(t, filepath.Join(t.TempDir(), "email2api.db"))
	const path = "/api/v1/settings"
	t.Run("concurrent updates", func(t *testing.T) {
		t.Run("sender", func(t *testing.T) {
			t.Parallel()
			configRequest(t, server, "PATCH", path, `{"defaultSenderName":" Sender "}`, 200)
		})
		t.Run("page size", func(t *testing.T) {
			t.Parallel()
			configRequest(t, server, "PATCH", path, `{"pageSize":30}`, 200)
		})
	})
	var got struct {
		DefaultSenderName string
		PageSize          int
	}
	require(t, json.Unmarshal(configRequest(t, server, "GET", path, "", 200), &got))
	if got.DefaultSenderName != "Sender" || got.PageSize != 30 {
		t.Fatalf("one concurrent update was lost: %+v", got)
	}
}
