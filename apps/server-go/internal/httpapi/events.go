package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

type eventFrame struct {
	id, name string
	data     any
}

type subscription struct {
	account string
	frames  chan eventFrame
	done    chan struct{}
}

type events struct {
	mu          sync.Mutex
	boot        string
	sequence    uint64
	subscribers map[*subscription]struct{}
	closed      bool
	heartbeat   time.Duration
}

func newEvents(heartbeat time.Duration) *events {
	if heartbeat <= 0 {
		heartbeat = 15 * time.Second
	}
	return &events{boot: uuid.NewString(), subscribers: make(map[*subscription]struct{}), heartbeat: heartbeat}
}

func eventTime() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

func (e *events) frame(name string, data any) eventFrame {
	e.sequence++
	return eventFrame{e.boot + ":" + strconv.FormatUint(e.sequence, 10), name, data}
}

func (e *events) publish(account, name string, data any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	frame := e.frame(name, data)
	for sub := range e.subscribers {
		if sub.account != "" && sub.account != account {
			continue
		}
		select {
		case sub.frames <- frame:
		default:
			close(sub.done)
			delete(e.subscribers, sub)
		}
	}
}

func (e *events) messages(changes []store.MessageChange) {
	for _, change := range changes {
		if len(change.AddedIDs)+len(change.UpdatedIDs)+len(change.DeletedIDs) == 0 {
			continue
		}
		e.publish(change.AccountID, "messages.changed", struct {
			store.MessageChange
			OccurredAt string `json:"occurredAt"`
		}{change.WithArrays(), eventTime()})
	}
}

func (e *events) account(state store.AccountSyncState) {
	e.publish(state.AccountID, "account.changed", struct {
		store.AccountSyncState
		OccurredAt string `json:"occurredAt"`
	}{state, eventTime()})
}

func (e *events) close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closed = true
	for sub := range e.subscribers {
		close(sub.done)
		delete(e.subscribers, sub)
	}
}

func (e *events) stream(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	values := query["accountId"]
	if err != nil || len(values) > 1 || (len(values) == 1 && !accountIDPattern.MatchString(values[0])) {
		writeError(w, 400, "VALIDATION_ERROR", "accountId 必须是 UUID")
		return
	}
	sub := &subscription{account: query.Get("accountId"), frames: make(chan eventFrame, 64), done: make(chan struct{})}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		writeError(w, 503, "INTERNAL_ERROR", "服务器正在关闭")
		return
	}
	ready := e.frame("ready", map[string]string{"serverTime": eventTime()})
	e.subscribers[sub] = struct{}{}
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.subscribers, sub)
		e.mu.Unlock()
	}()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)
	write := func(body string) error {
		_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if _, err := fmt.Fprint(w, body); err != nil {
			return err
		}
		return controller.Flush()
	}
	send := func(frame eventFrame) error {
		payload, err := json.Marshal(frame.data)
		if err != nil {
			return err
		}
		return write(fmt.Sprintf("id: %s\nevent: %s\ndata: %s\n\n", frame.id, frame.name, payload))
	}
	if send(ready) != nil {
		return
	}
	ticker := time.NewTicker(e.heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-sub.done:
			return
		default:
		}
		select {
		case <-r.Context().Done():
			return
		case <-sub.done:
			return
		case frame := <-sub.frames:
			if send(frame) != nil {
				return
			}
		case <-ticker.C:
			if write(": ping\n\n") != nil {
				return
			}
		}
	}
}
