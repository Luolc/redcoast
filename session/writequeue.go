package session

import (
	"container/list"
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// writeQueue lets one writer at a time into SQLite, in the order the writers arrive.
// SQLite's own wait for its write lock is a busy handler that polls, sleeping longer
// the longer a writer has waited, so under a burst a writer that came early keeps
// losing the lock to later ones and can wait out the whole busy timeout. Neither does
// database/sql hand out connections in arrival order. A writer whose context ends
// while it waits leaves the queue. The zero value is an empty queue.
type writeQueue struct {
	mu      sync.Mutex
	held    bool
	waiters list.List // of chan struct{}, each closed when the turn passes to its writer
}

// acquire waits for the writer's turn and returns nil once it has it, or ctx's error
// when ctx ends first; then the writer has left the queue and holds nothing. Every nil
// return is paired with one release.
func (q *writeQueue) acquire(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	q.mu.Lock()
	if !q.held {
		q.held = true
		q.mu.Unlock()
		return nil
	}
	turn := make(chan struct{})
	waiter := q.waiters.PushBack(turn)
	q.mu.Unlock()
	select {
	case <-turn:
		return nil
	case <-ctx.Done():
	}
	q.mu.Lock()
	select {
	case <-turn:
		// release passed the turn on just as ctx ended; pass it on to the next writer.
		q.mu.Unlock()
		q.release()
	default:
		q.waiters.Remove(waiter)
		q.mu.Unlock()
	}
	return ctx.Err()
}

// release ends the current writer's turn and passes it to the writer that has waited
// longest, if any.
func (q *writeQueue) release() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if next := q.waiters.Front(); next != nil {
		q.waiters.Remove(next)
		close(next.Value.(chan struct{}))
		return
	}
	q.held = false
}

// awaitWrite waits for the writer's turn in the store's write queue and adds the wait
// to the context's writeWait, if it carries one. On nil the caller writes and then
// calls s.writes.release.
func (s *Store) awaitWrite(ctx context.Context) error {
	start := time.Now()
	err := s.writes.acquire(ctx)
	if wait, ok := ctx.Value(writeWaitKey{}).(*writeWait); ok {
		wait.nanos.Add(int64(time.Since(start)))
	}
	if err != nil {
		return fmt.Errorf("wait for the write queue: %v", err)
	}
	return nil
}

// execWrite runs one write statement outside a transaction, in its turn.
func (s *Store) execWrite(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if err := s.awaitWrite(ctx); err != nil {
		return nil, err
	}
	defer s.writes.release()
	return s.db.ExecContext(ctx, query, args...)
}

// writeWait adds up how long the writes made under one context waited for their turn.
type writeWait struct{ nanos atomic.Int64 }

type writeWaitKey struct{}

// withWriteWait returns ctx carrying a new writeWait.
func withWriteWait(ctx context.Context) (context.Context, *writeWait) {
	wait := &writeWait{}
	return context.WithValue(ctx, writeWaitKey{}, wait), wait
}

// total returns the wait so far.
func (w *writeWait) total() time.Duration {
	return time.Duration(w.nanos.Load())
}
