package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/lizhian/email2api/apps/server-go/internal/imapmail"
	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

type accountSupervisor struct {
	db      *store.Store
	events  *events
	options imapclient.Options
	ctx     context.Context
	cancel  context.CancelFunc

	lifecycle sync.Mutex // Serializes account configuration changes with starting and draining workers.
	started   bool
	accounts  map[string]*accountWorker
	workers   sync.WaitGroup

	mailboxMu      sync.Mutex
	mailboxUpdates map[string]chan struct{}

	pollMu   sync.Mutex
	pollWake chan struct{}
}

func newAccountSupervisor(db *store.Store, events *events, options imapclient.Options) *accountSupervisor {
	ctx, cancel := context.WithCancel(context.Background())
	return &accountSupervisor{db: db, events: events, options: options, ctx: ctx, cancel: cancel,
		accounts: make(map[string]*accountWorker), mailboxUpdates: make(map[string]chan struct{}), pollWake: make(chan struct{})}
}

func (s *accountSupervisor) start() {
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	if s.started || s.db == nil || s.ctx.Err() != nil {
		return
	}
	s.started = true
	s.workers.Go(func() {
		s.lifecycle.Lock()
		defer s.lifecycle.Unlock()
		ids, err := s.db.ListAccountIDs(s.ctx)
		if err != nil {
			if s.ctx.Err() == nil {
				slog.Error("load IMAP accounts", "error", err)
			}
			return
		}
		for _, id := range ids {
			s.startAccount(id)
		}
	})
}

func (s *accountSupervisor) close() {
	s.cancel()
	s.lifecycle.Lock()
	s.lifecycle.Unlock()
	s.workers.Wait()
}

// Serialize reads of IMAP flags with STORE and keep account-wide retention in order.
func (s *accountSupervisor) lockMailboxUpdate(ctx context.Context, accountID string) (func(), error) {
	for ctx.Err() == nil {
		s.mailboxMu.Lock()
		active := s.mailboxUpdates[accountID]
		if active == nil {
			active = make(chan struct{})
			s.mailboxUpdates[accountID] = active
			s.mailboxMu.Unlock()
			return func() {
				s.mailboxMu.Lock()
				delete(s.mailboxUpdates, accountID)
				close(active)
				s.mailboxMu.Unlock()
			}, nil
		}
		s.mailboxMu.Unlock()
		select {
		case <-active:
		case <-ctx.Done():
		}
	}
	return nil, ctx.Err()
}

// Account lifecycle methods run with lifecycle held.
func (s *accountSupervisor) startAccount(id string) *accountWorker {
	if s.ctx.Err() != nil {
		return nil
	}
	if account := s.accounts[id]; account != nil {
		return account
	}
	ctx, cancel := context.WithCancel(s.ctx)
	a := &accountWorker{supervisor: s, id: id, ctx: ctx, cancel: cancel, done: make(chan struct{})}
	s.accounts[id] = a
	s.workers.Go(a.run)
	return a
}

func (s *accountSupervisor) stopAccount(id string) bool {
	a := s.accounts[id]
	if a == nil {
		return false
	}
	a.cancel()
	<-a.done
	delete(s.accounts, id)
	return true
}

func (s *accountSupervisor) restartAccount(id string) {
	active := s.stopAccount(id)
	if active || s.started {
		s.startAccount(id)
	}
}

func (s *accountSupervisor) pollChanged() {
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	close(s.pollWake)
	s.pollWake = make(chan struct{})
}

func (s *accountSupervisor) pollChanges() <-chan struct{} {
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	return s.pollWake
}

type accountWorker struct {
	supervisor *accountSupervisor
	id         string
	ctx        context.Context
	cancel     context.CancelFunc
	done       chan struct{}
	account    store.StoredAccount

	mu       sync.Mutex
	sessions []*folderSession
	warning  string
}

func (a *accountWorker) trigger() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	status := "started"
	for _, session := range a.sessions {
		if session.busy || len(session.dirty) != 0 {
			status = "running"
		}
		session.requestSync()
	}
	return status
}

func (a *accountWorker) run() {
	defer close(a.done)
	for attempt := 0; a.ctx.Err() == nil; attempt++ {
		account, err := a.supervisor.db.GetStoredAccount(a.ctx, a.id)
		if errors.Is(err, store.ErrAccountNotFound) {
			return
		}
		if err == nil {
			a.account = account
			a.publish("connecting", nil, "", false)
			boxes, idle, problem := a.discover()
			if problem == "" && !slices.ContainsFunc(boxes, func(box imapmail.Mailbox) bool { return box.Kind == "junk" }) {
				if err := a.removeMissingJunk(); err != nil {
					problem = "邮件同步失败"
				}
			}
			if problem == "" {
				a.runFolders(boxes, idle)
				return
			}
			a.publish("error", nil, problem, false)
		}
		waitIMAPRetry(a.ctx, attempt)
	}
}

func (a *accountWorker) removeMissingJunk() error {
	ctx, cancel := context.WithTimeout(a.ctx, 5*time.Second)
	defer cancel()
	unlock, err := a.supervisor.lockMailboxUpdate(ctx, a.id)
	if err != nil {
		return err
	}
	defer unlock()
	changes, err := a.supervisor.db.RemoveMissingJunk(ctx, a.account)
	if err == nil {
		a.supervisor.events.messages(changes)
	}
	return err
}

func (a *accountWorker) discover() ([]imapmail.Mailbox, bool, string) {
	ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
	defer cancel()
	client, closeSession, err := imapmail.Dial(ctx, a.account, &a.supervisor.options)
	if err != nil {
		return nil, false, "IMAP 连接失败"
	}
	defer closeSession()
	boxes, err := imapmail.List(client)
	if err != nil {
		return nil, false, "无法读取 IMAP 文件夹"
	}
	if len(boxes) == 0 || boxes[0].Kind != "inbox" {
		return nil, false, "IMAP 服务器未返回收件箱"
	}
	return boxes, imapmail.SupportsIdle(client), ""
}

func (a *accountWorker) runFolders(boxes []imapmail.Mailbox, idle bool) {
	a.mu.Lock()
	add := func(boxes []imapmail.Mailbox, tryIdle bool) {
		a.sessions = append(a.sessions, &folderSession{account: a, boxes: boxes, tryIdle: tryIdle,
			dirty: make(chan struct{}, 1), status: "connecting"})
	}
	hasJunk := false
	for _, box := range boxes {
		if !box.Selectable {
			add([]imapmail.Mailbox{box}, true)
			hasJunk = hasJunk || box.Kind == "junk"
		}
	}
	var polling []imapmail.Mailbox
	var missing, downgraded int
	for _, folder := range a.account.SyncFolders {
		i := slices.IndexFunc(boxes, func(box imapmail.Mailbox) bool { return box.Selectable && box.Path == folder.Path })
		if i < 0 {
			missing++
			continue
		}
		if idle && folder.Mode == "idle" {
			add([]imapmail.Mailbox{boxes[i]}, true)
		} else {
			polling = append(polling, boxes[i])
			if folder.Mode == "idle" {
				downgraded++
			}
		}
	}
	if len(polling) != 0 {
		add(polling, false)
	}
	switch {
	case !hasJunk:
		a.warning = "未找到垃圾邮箱文件夹"
	case missing != 0:
		a.warning = fmt.Sprintf("未找到 %d 个自定义同步文件夹", missing)
	case downgraded != 0:
		a.warning = fmt.Sprintf("%d 个自定义文件夹已降级为轮询", downgraded)
	}
	a.mu.Unlock()

	var workers sync.WaitGroup
	for _, session := range a.sessions {
		workers.Go(session.run)
	}
	workers.Wait()
}

func (a *accountWorker) publishHealth(synced bool) {
	inbox := a.sessions[0]
	status, problem := inbox.status, inbox.problem
	if status == "connected" {
		switch {
		case slices.ContainsFunc(a.sessions[1:], func(s *folderSession) bool { return s.status == "connecting" }):
			status = "connecting"
		case slices.ContainsFunc(a.sessions[1:], func(s *folderSession) bool {
			if s.status == "warning" {
				problem = s.problem
				return true
			}
			return false
		}):
			status = "warning"
		case a.warning != "":
			status, problem = "warning", a.warning
		default:
			for _, s := range a.sessions[1:] {
				if s.status == "error" {
					status, problem = "warning", s.problem
					break
				}
				if s.tryIdle && s.boxes[0].Kind == "custom" && s.mode != nil && *s.mode == "polling" {
					status, problem = "warning", "自定义文件夹已降级为轮询"
				}
			}
		}
	}
	a.publish(status, inbox.mode, problem, synced)
}

func (a *accountWorker) publish(status string, mode *string, problem string, synced bool) {
	ctx, cancel := context.WithTimeout(a.ctx, 5*time.Second)
	defer cancel()
	state, err := a.supervisor.db.SetAccountSyncState(ctx, a.account, status, mode, problem, synced)
	if err == nil {
		a.supervisor.events.account(state)
	}
}

func waitIMAPRetry(ctx context.Context, attempt int) {
	delays := [...]time.Duration{time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second, 30 * time.Second, time.Minute}
	timer := time.NewTimer(delays[min(attempt, len(delays)-1)])
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}
