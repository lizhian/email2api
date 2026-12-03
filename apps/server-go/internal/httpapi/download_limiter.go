package httpapi

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

var (
	errDownloadQueueFull    = errors.New("attachment download queue full")
	errDownloadQueueTimeout = errors.New("attachment download queue timed out")
)

type downloadLimiter struct {
	db *store.Store
	mu sync.Mutex

	active, limit int
	queue         []*downloadWaiter
}

type downloadWaiter struct {
	ctx     context.Context
	ready   chan struct{}
	granted bool
}

func (q *downloadLimiter) refresh(ctx context.Context) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if settings, err := q.db.GetSettings(ctx); err == nil {
		q.limit = settings.MaxConcurrentDownloads
		q.drain()
	}
}

func (q *downloadLimiter) acquire(ctx context.Context) (func(), error) {
	q.mu.Lock()
	if err := ctx.Err(); err != nil {
		q.mu.Unlock()
		return nil, err
	}
	if q.limit == 0 {
		settings, err := q.db.GetSettings(ctx)
		if err != nil {
			q.mu.Unlock()
			return nil, err
		}
		q.limit = settings.MaxConcurrentDownloads
	}
	q.queue = slices.DeleteFunc(q.queue, func(entry *downloadWaiter) bool { return entry.ctx.Err() != nil })
	if q.active < q.limit && len(q.queue) == 0 {
		q.active++
		q.mu.Unlock()
		return q.release, nil
	}
	if len(q.queue) >= 50 {
		q.mu.Unlock()
		return nil, errDownloadQueueFull
	}
	waiting, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	entry := &downloadWaiter{ctx: waiting, ready: make(chan struct{})}
	q.queue = append(q.queue, entry)
	q.mu.Unlock()
	select {
	case <-entry.ready:
	case <-waiting.Done():
	}
	if waiting.Err() == nil {
		return q.release, nil
	}
	q.mu.Lock()
	if entry.granted {
		q.active--
	} else if i := slices.Index(q.queue, entry); i >= 0 {
		q.queue = slices.Delete(q.queue, i, i+1)
	}
	q.drain()
	q.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, errDownloadQueueTimeout
}

func (q *downloadLimiter) release() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.active--
	q.drain()
}

func (q *downloadLimiter) drain() {
	for q.active < q.limit && len(q.queue) > 0 {
		entry := q.queue[0]
		q.queue = slices.Delete(q.queue, 0, 1)
		if entry.ctx.Err() == nil {
			q.active++
			entry.granted = true
			close(entry.ready)
		}
	}
}
