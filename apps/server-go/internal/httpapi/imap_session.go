package httpapi

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/lizhian/email2api/apps/server-go/internal/imapmail"
)

const (
	idleHeartbeat      = time.Minute
	idleCommandTimeout = 5 * time.Second
)

type folderSession struct {
	account *accountWorker
	boxes   []imapmail.Mailbox
	tryIdle bool
	dirty   chan struct{}

	// Guarded by account.mu.
	busy    bool
	status  string
	problem string
	mode    *string
}

func (s *folderSession) requestSync() {
	select {
	case s.dirty <- struct{}{}:
	default:
	}
}

func (s *folderSession) beginSync() {
	s.account.mu.Lock()
	defer s.account.mu.Unlock()
	select {
	case <-s.dirty:
	default:
	}
	s.busy = true
}

func (s *folderSession) setState(status string, mode *string, problem string, synced bool) {
	a := s.account
	a.mu.Lock()
	defer a.mu.Unlock()
	s.status, s.problem, s.busy = status, problem, false
	if mode != nil {
		s.mode = mode
	}
	a.publishHealth(synced)
}

func (s *folderSession) run() {
	ctx := s.account.ctx
	for attempt := 0; ctx.Err() == nil; attempt++ {
		s.setState("connecting", nil, "", false)
		healthy, problem := s.runConnection()
		if ctx.Err() != nil {
			return
		}
		s.setState("error", nil, problem, false)
		if healthy {
			attempt = 0
		}
		waitIMAPRetry(ctx, attempt)
	}
}

func (s *folderSession) runConnection() (healthy bool, problem string) {
	a := s.account
	ctx, cancel := context.WithCancel(a.ctx)
	defer cancel()

	var notify atomic.Bool
	onChange := func() {
		if notify.Load() {
			s.requestSync()
		}
	}
	options := a.supervisor.options
	options.UnilateralDataHandler = &imapclient.UnilateralDataHandler{
		Mailbox: func(data *imapclient.UnilateralDataMailbox) {
			if data.NumMessages != nil {
				onChange()
			}
		},
		Expunge: func(uint32) { onChange() },
		Fetch: func(msg *imapclient.FetchMessageData) {
			onChange()
			for msg.Next() != nil {
			}
		},
	}
	client, closeSession, err := imapmail.Dial(ctx, a.account, &options)
	if err != nil {
		return false, "IMAP 连接失败"
	}
	defer closeSession()
	defer notify.Store(false)
	idle := s.tryIdle && imapmail.SupportsIdle(client)
	mode := "polling"
	if idle {
		mode = "idle"
	}
	notify.Store(idle)

	poll := false
	for ctx.Err() == nil {
		s.beginSync()
		failed, err := s.syncFolders(ctx, cancel, client, poll)
		if err != nil {
			return healthy, "邮件同步失败"
		}
		healthy = true
		if failed > 0 {
			s.setState("warning", &mode, fmt.Sprintf("%d 封邮件未能解析，将重试", failed), true)
		} else {
			s.setState("connected", &mode, "", true)
		}
		select {
		case <-s.dirty:
			poll = false
			continue
		default:
		}
		if idle {
			if err := s.waitIdle(ctx, cancel, client, failed > 0); err != nil {
				return healthy, "IMAP 长连接已断开"
			}
		} else {
			poll, err = s.waitPoll(ctx, client)
			if err != nil {
				return healthy, "IMAP 轮询连接已断开"
			}
		}
	}
	return healthy, ""
}

func (s *folderSession) syncFolders(ctx context.Context, cancel context.CancelFunc, client *imapclient.Client, poll bool) (int, error) {
	a := s.account
	work, done := boundIMAP(ctx, cancel, 2*time.Minute)
	defer done()
	settings, err := a.supervisor.db.GetSettings(work)
	if err != nil {
		return 0, err
	}
	failed := 0
	for _, box := range s.boxes {
		if poll {
			if err := pollMailbox(client, box.Path); err != nil {
				return 0, err
			}
		}
		selected, err := client.Select(box.Path, &imap.SelectOptions{ReadOnly: true}).Wait()
		if err != nil {
			return 0, err
		}
		unlock, err := a.supervisor.lockMailboxUpdate(work, a.id)
		if err != nil {
			return 0, err
		}
		changes, skipped, err := imapmail.SyncSelected(work, a.supervisor.db, client, &a.supervisor.options,
			a.account, box, selected, settings.MaxMessagesPerAccount)
		if err == nil {
			a.supervisor.events.messages(changes)
		}
		unlock()
		if err != nil {
			return 0, err
		}
		failed += skipped
	}
	return failed, nil
}

func pollMailbox(client *imapclient.Client, path string) error {
	if selected := client.Mailbox(); selected != nil && selected.Name == path {
		caps := client.Caps()
		switch {
		case caps.Has(imap.CapUnselect) || caps.Has(imap.CapIMAP4rev2):
			if err := client.Unselect().Wait(); err != nil {
				return err
			}
		case selected.ReadOnly:
			// CLOSE cannot expunge from a confirmed read-only selection.
			if err := client.UnselectAndExpunge().Wait(); err != nil {
				return err
			}
		default:
			// The EXAMINE which follows still refreshes this mailbox.
			return nil
		}
	}
	_, err := client.Status(path, &imap.StatusOptions{NumMessages: true, UIDNext: true, UIDValidity: true, NumUnseen: true}).Wait()
	return err
}

func (s *folderSession) waitPoll(ctx context.Context, client *imapclient.Client) (bool, error) {
	supervisor := s.account.supervisor
	for {
		reschedule := supervisor.pollChanges()
		settings, err := supervisor.db.GetSettings(ctx)
		if err != nil {
			return false, err
		}
		timer := time.NewTimer(time.Duration(settings.PollIntervalSeconds) * time.Second)
		select {
		case <-s.dirty:
			timer.Stop()
			return false, nil
		case <-client.Closed():
			timer.Stop()
			return false, errors.New("IMAP connection closed")
		case <-ctx.Done():
			timer.Stop()
			return false, ctx.Err()
		case <-reschedule:
			timer.Stop()
			continue
		case <-timer.C:
			return true, nil
		}
	}
}

func (s *folderSession) waitIdle(ctx context.Context, cancel context.CancelFunc, client *imapclient.Client, retryPartial bool) error {
	for ctx.Err() == nil {
		_, endStart := boundIMAP(ctx, cancel, idleCommandTimeout)
		command, err := client.Idle()
		endStart()
		if err != nil {
			return err
		}
		timer := time.NewTimer(idleHeartbeat)
		refresh := false
		select {
		case <-s.dirty:
			refresh = true
			s.beginSync()
		case <-ctx.Done():
		case <-client.Closed():
		case <-timer.C:
			refresh = retryPartial
		}
		timer.Stop()

		// The library holds the command encoder until DONE is sent. The tagged reply can stall too.
		_, endStop := boundIMAP(ctx, cancel, idleCommandTimeout)
		err = command.Close()
		if err == nil {
			err = command.Wait()
		}
		endStop()
		if err != nil || refresh {
			return err
		}
	}
	return ctx.Err()
}

func boundIMAP(ctx context.Context, closeConnection context.CancelFunc, timeout time.Duration) (context.Context, func()) {
	timed, cancel := context.WithTimeout(ctx, timeout)
	stop := context.AfterFunc(timed, closeConnection)
	return timed, func() {
		stop()
		cancel()
	}
}
