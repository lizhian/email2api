package imapmail

import (
	"context"
	"fmt"
	"slices"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

type SyncResult struct {
	Mode    *string
	Problem string
	Warning bool
	Changes []store.MessageChange
}

func SyncAccount(ctx context.Context, db *store.Store, account store.StoredAccount, options *imapclient.Options) (SyncResult, error) {
	result := SyncResult{Problem: "IMAP 连接失败"}
	client, closeSession, err := Dial(ctx, account, options)
	if err != nil {
		return result, err
	}
	defer closeSession()
	boxes, err := List(client)
	result.Problem = "无法读取 IMAP 文件夹"
	if err != nil {
		return result, err
	}
	if len(boxes) == 0 || boxes[0].Kind != "inbox" {
		result.Problem = "IMAP 服务器未返回收件箱"
		return result, fmt.Errorf("missing IMAP inbox")
	}

	idle := SupportsIdle(client)
	mode := "polling"
	if idle {
		mode = "idle"
	}
	result.Mode = &mode
	settings, err := db.GetSettings(ctx)
	if err != nil {
		result.Problem = "邮件同步失败"
		return result, err
	}
	var targets []Mailbox
	hasJunk := false
	for _, box := range boxes {
		if !box.Selectable {
			targets = append(targets, box)
			hasJunk = hasJunk || box.Kind == "junk"
		}
	}
	var missing, downgraded int
	for _, folder := range account.SyncFolders {
		i := slices.IndexFunc(boxes, func(box Mailbox) bool { return box.Selectable && box.Path == folder.Path })
		if i < 0 {
			missing++
			continue
		}
		targets = append(targets, boxes[i])
		if folder.Mode == "idle" && !idle {
			downgraded++
		}
	}

	metadata := make([]windowMetadata, 0, len(targets))
	selected := make([]*imap.SelectData, 0, len(targets))
	windows := make([]store.MailboxWindow, 0, len(targets))
	budget := maxStagedMetadataBytes
	result.Problem = "邮件同步失败"
	for _, box := range targets {
		result.Warning = box.Kind != "inbox"
		state, err := client.Select(box.Path, &imap.SelectOptions{ReadOnly: true}).Wait()
		if err != nil {
			return result, err
		}
		window, err := readWindow(ctx, db, client, account.ID, box, state, settings.MaxMessagesPerAccount, &budget)
		if err != nil {
			return result, err
		}
		metadata = append(metadata, window)
		selected = append(selected, state)
		windows = append(windows, window.window)
	}
	result.Warning = false
	if err := db.PlanRetention(ctx, account.ID, windows, true, settings.MaxMessagesPerAccount); err != nil {
		return result, err
	}
	budget = maxStagedBodyBytes
	for i := range metadata {
		window := &metadata[i]
		if !slices.ContainsFunc(window.window.Messages, func(m store.IncomingMessage) bool { return !m.Omit && m.Content != nil }) {
			continue
		}
		result.Warning = window.window.Kind != "inbox"
		if current := client.Mailbox(); current == nil || current.Name != window.window.Path {
			state, err := client.Select(window.window.Path, &imap.SelectOptions{ReadOnly: true}).Wait()
			if err != nil {
				return result, err
			}
			prior := selected[i]
			if state.UIDValidity != prior.UIDValidity || state.NumMessages != prior.NumMessages || state.UIDNext != prior.UIDNext {
				return result, errIncompleteFetch
			}
		}
		if err := hydrate(ctx, client, window, &budget); err != nil {
			return result, err
		}
		if !sameSelection(client, window.window.Path, selected[i].NumMessages) {
			return result, errIncompleteFetch
		}
	}
	result.Warning = false
	result.Changes, err = db.SaveMailboxWindows(ctx, account, windows, true)
	if err != nil {
		return result, err
	}
	switch {
	case !hasJunk:
		result.Problem = "未找到垃圾邮箱文件夹"
	case missing > 0:
		result.Problem = fmt.Sprintf("未找到 %d 个自定义同步文件夹", missing)
	case downgraded > 0:
		result.Problem = fmt.Sprintf("%d 个自定义文件夹已降级为轮询", downgraded)
	default:
		result.Problem = ""
	}
	result.Warning = result.Problem != ""
	return result, nil
}
