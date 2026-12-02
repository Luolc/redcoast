package session

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// queued returns how many writers wait in store's write queue.
func queued(store *Store) int {
	store.writes.mu.Lock()
	defer store.writes.mu.Unlock()
	return store.writes.waiters.Len()
}

// holding reports whether a writer has its turn in store's write queue.
func holding(store *Store) bool {
	store.writes.mu.Lock()
	defer store.writes.mu.Unlock()
	return store.writes.held
}

// waitFor waits up to 5 s for done to report true, and fails the test with what
// otherwise.
func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
		time.Sleep(time.Millisecond)
	}
}

// waitQueued waits until n writers wait in store's write queue.
func waitQueued(t *testing.T, store *Store, n int) {
	t.Helper()
	waitFor(t, fmt.Sprintf("%d writers never queued", n), func() bool { return queued(store) == n })
}

// TestWriteQueueOrder checks that writers get their turn in the order they queued, and
// that a writer whose context ends while it waits leaves the queue without running and
// without holding up the writers behind it.
func TestWriteQueueOrder(t *testing.T) {
	store, _ := open(t, newClock())
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release) // before the store closes, which waits for the holder
	holder := make(chan error, 1)
	go func() {
		holder <- store.transact(context.Background(), func(*sql.Tx) error {
			<-gate
			return nil
		})
	}()
	waitFor(t, "the first writer never got its turn", func() bool { return holding(store) })

	const writers, canceled = 8, 3
	var mu sync.Mutex
	var order []int
	results := make([]chan error, writers)
	cancels := make([]context.CancelFunc, writers)
	for i := range writers {
		ctx, cancel := context.WithCancel(context.Background())
		cancels[i] = cancel
		results[i] = make(chan error, 1)
		go func() {
			results[i] <- store.transact(ctx, func(tx *sql.Tx) error {
				mu.Lock()
				defer mu.Unlock()
				order = append(order, i)
				_, err := tx.ExecContext(ctx, "INSERT INTO settings (key, value, updated_at) VALUES (?, '', 0)", "queue-order-"+string(rune('a'+i)))
				return err
			})
		}()
		waitQueued(t, store, i+1)
	}
	cancels[canceled]()
	if err := <-results[canceled]; err == nil || !strings.Contains(err.Error(), context.Canceled.Error()) {
		t.Fatalf("writer canceled in the queue: %v", err)
	}
	waitQueued(t, store, writers-1)

	release()
	if err := <-holder; err != nil {
		t.Fatal(err)
	}
	for i := range writers {
		if i == canceled {
			continue
		}
		if err := <-results[i]; err != nil {
			t.Fatalf("writer %d: %v", i, err)
		}
		cancels[i]()
	}
	want := []int{0, 1, 2, 4, 5, 6, 7}
	if !slices.Equal(order, want) {
		t.Fatalf("turns went to %v, want %v", order, want)
	}
	if got := count(t, store, "SELECT COUNT(*) FROM settings WHERE key LIKE 'queue-order-%'"); got != writers-1 {
		t.Fatalf("got %d rows written, want %d", got, writers-1)
	}
	if holding(store) || queued(store) != 0 {
		t.Fatalf("queue after the last writer: held %t, %d waiting", holding(store), queued(store))
	}
}

// TestIssueBurstWithinDeadline checks that a burst of session requests from one machine
// is served in arrival order, so that each request waits only for the ones that came
// before it. Requests arrive arrival apart and each holds the write lock for hold,
// longer than arrival, so a queue builds up; each must finish within its deadline.
// Served in order, the slowest takes about hold+(requests-1)*(hold-arrival) plus the
// store's own work, about half the deadline. Left to SQLite's busy handler, a request
// that has waited a while polls every 100 ms while newer ones poll within milliseconds,
// so early requests keep losing the lock to later ones until the arrivals stop, and
// some take longer than the deadline.
func TestIssueBurstWithinDeadline(t *testing.T) {
	const (
		requests = 24
		hold     = 80 * time.Millisecond
		arrival  = 70 * time.Millisecond
		deadline = 800 * time.Millisecond
	)
	store, _ := open(t, newClock())
	const credential = "burst-machine-synthetic-credential"
	if err := store.AddMachine(context.Background(), "burst-machine", hashOf(credential), requests); err != nil {
		t.Fatal(err)
	}
	store.beforeCommit = func() { time.Sleep(hold) }

	type outcome struct {
		err     error
		elapsed time.Duration
	}
	outcomes := make([]outcome, requests)
	var wg sync.WaitGroup
	for i := range requests {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), deadline)
			defer cancel()
			start := time.Now()
			_, err := store.IssueForMachine(ctx, credential, "198.51.100.7", nil)
			outcomes[i] = outcome{err, time.Since(start)}
		})
		time.Sleep(arrival)
	}
	wg.Wait()
	slowest := time.Duration(0)
	for _, o := range outcomes {
		slowest = max(slowest, o.elapsed)
	}
	t.Logf("slowest request: %v", slowest.Round(time.Millisecond))
	for i, o := range outcomes {
		if o.err != nil {
			t.Errorf("request %d failed after %v: %v", i, o.elapsed.Round(time.Millisecond), o.err)
		}
	}
	store.beforeCommit = nil
	if got := count(t, store, "SELECT COUNT(*) FROM sessions"); got != requests {
		t.Fatalf("got %d sessions, want %d", got, requests)
	}
}

// TestIssueCanceledIssuesNothing checks that a session request whose client gives up
// while its transaction runs leaves no session behind; the control arm, not canceled,
// leaves one.
func TestIssueCanceledIssuesNothing(t *testing.T) {
	for _, cancelInside := range []bool{true, false} {
		store, _ := open(t, newClock())
		ctx, cancel := context.WithCancel(context.Background())
		if cancelInside {
			store.beforeCommit = cancel
		}
		_, err := store.Issue(ctx, "machine-a", LocalSource, nil)
		cancel()
		store.beforeCommit = nil
		sessions := count(t, store, "SELECT COUNT(*) FROM sessions")
		switch {
		case cancelInside && (err == nil || sessions != 0):
			t.Fatalf("canceled before the commit: err %v, %d sessions", err, sessions)
		case !cancelInside && (err != nil || sessions != 1):
			t.Fatalf("control arm: err %v, %d sessions", err, sessions)
		}
	}
}

// TestReadOnlyTransactionsSkipTheQueue checks that a read-only transaction neither waits
// in the write queue nor for the write lock: it begins and reads while a writer holds
// both.
func TestReadOnlyTransactionsSkipTheQueue(t *testing.T) {
	store, _ := open(t, newClock())
	gate, inside := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release) // before the store closes, which waits for the holder
	holder := make(chan error, 1)
	go func() {
		holder <- store.transact(context.Background(), func(tx *sql.Tx) error {
			if _, err := tx.Exec("UPDATE settings SET updated_at = 1 WHERE key = 'soft'"); err != nil {
				return err
			}
			close(inside)
			<-gate
			return nil
		})
	}()
	<-inside
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, _, err := store.Thresholds(ctx); err != nil {
		t.Fatalf("read-only transaction while a writer holds the lock: %v", err)
	}
	if err := store.Available(ctx, accounts); err != nil {
		t.Fatalf("Available while a writer holds the lock: %v", err)
	}
	release()
	if err := <-holder; err != nil {
		t.Fatal(err)
	}
}

// TestSessionRequestLog checks the one log line of each session request: issue and
// revoke log their result, elapsed time and queue wait, a failure logs its error, and
// neither the session credential, its hash nor the machine credential is in the log.
func TestSessionRequestLog(t *testing.T) {
	store, _ := open(t, newClock())
	ctx := context.Background()
	const machineCredential = "log-machine-synthetic-credential"
	if err := store.AddMachine(ctx, "log-machine", hashOf(machineCredential), 1); err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(previous) })
	handler := NewServer(store, Entrypoints{ReverseProxy: "http://127.0.0.1:8789", ForwardProxy: "127.0.0.1:8791"}, func() []string { return accounts }).Handler()
	serve := func(method, path, credential, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+credential)
		req.RemoteAddr = "198.51.100.7:4000"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	rec := serve(http.MethodPost, "/sessions", machineCredential, "{}")
	if rec.Code != http.StatusCreated {
		t.Fatalf("issue: %d %s", rec.Code, rec.Body)
	}
	var grant Grant
	if err := json.Unmarshal(rec.Body.Bytes(), &grant); err != nil || !tokenPattern.MatchString(grant.Token) {
		t.Fatalf("grant: %v %s", err, rec.Body)
	}
	token := grant.Token
	if rec := serve(http.MethodPost, "/sessions", machineCredential, "{}"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("issue over the limit: %d %s", rec.Code, rec.Body)
	}
	if rec := serve(http.MethodDelete, "/sessions/current", token, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
	}
	if rec := serve(http.MethodDelete, "/sessions/current", token, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("second revoke: %d %s", rec.Code, rec.Body)
	}

	lines := strings.Split(strings.TrimSpace(logged.String()), "\n")
	want := []string{
		"session issue source=198.51.100.7 result=ok elapsed_ms=",
		"session issue source=198.51.100.7 result=machine_limit elapsed_ms=",
		"session revoke source=198.51.100.7 result=ok elapsed_ms=",
		"session revoke source=198.51.100.7 result=unknown_session elapsed_ms=",
	}
	if len(lines) != len(want) {
		t.Fatalf("got %d log lines, want %d:\n%s", len(lines), len(want), logged.String())
	}
	for i, prefix := range want {
		if !strings.Contains(lines[i], prefix) || !strings.Contains(lines[i], " queue_ms=") {
			t.Errorf("line %d = %q, want %q with queue_ms", i, lines[i], prefix)
		}
	}
	if !strings.HasSuffix(lines[1], ": machine log-machine is at its limit of 1 sessions") || !strings.HasSuffix(lines[3], ": unknown session") {
		t.Errorf("failures without their error:\n%s", logged.String())
	}
	for _, secret := range []string{token, hashOf(token), machineCredential, hashOf(machineCredential)} {
		if strings.Contains(logged.String(), secret) {
			t.Fatalf("a credential or its hash is in the log:\n%s", logged.String())
		}
	}
	if !strings.Contains(lines[0], " session="+grant.SessionID[:shortID]+" ") && !strings.HasSuffix(lines[0], " session="+grant.SessionID[:shortID]) {
		t.Errorf("issued session without its short ID: %q", lines[0])
	}
}

// TestSessionRequestLogWaits checks what the log line of a session request says about
// its wait in the write queue and about a store failure: a request that waited for a
// held queue logs at least that wait, one whose client gave up while it waited logs
// canceled with its wait, and one the store failed logs store_failed with the error.
func TestSessionRequestLogWaits(t *testing.T) {
	const held = 150 * time.Millisecond
	store, _ := open(t, newClock())
	var logged bytes.Buffer
	var logMu sync.Mutex
	previous := log.Writer()
	log.SetOutput(writerFunc(func(p []byte) (int, error) {
		logMu.Lock()
		defer logMu.Unlock()
		return logged.Write(p)
	}))
	t.Cleanup(func() { log.SetOutput(previous) })
	lastLine := func() string {
		logMu.Lock()
		defer logMu.Unlock()
		lines := strings.Split(strings.TrimSpace(logged.String()), "\n")
		return lines[len(lines)-1]
	}
	handler := NewServer(store, Entrypoints{ReverseProxy: "http://127.0.0.1:8789", ForwardProxy: "127.0.0.1:8791"}, func() []string { return accounts }).Handler()
	queueMillis := func(line string) time.Duration {
		t.Helper()
		var ms int64
		field := line[strings.Index(line, " queue_ms=")+1:]
		if _, err := fmt.Sscanf(field, "queue_ms=%d", &ms); err != nil {
			t.Fatalf("no queue_ms in %q: %v", line, err)
		}
		return time.Duration(ms) * time.Millisecond
	}
	// issueBehind holds the queue, sends an issue request that waits behind it, and
	// after held either cancels the request or lets the queue go; it returns the
	// request's status.
	issueBehind := func(cancelRequest bool) int {
		t.Helper()
		gate := make(chan struct{})
		release := sync.OnceFunc(func() { close(gate) })
		defer release()
		holder := make(chan error, 1)
		go func() {
			holder <- store.transact(context.Background(), func(*sql.Tx) error {
				<-gate
				return nil
			})
		}()
		waitFor(t, "the holder never got its turn", func() bool { return holding(store) })
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/sessions", strings.NewReader(`{"client_machine":"machine-a"}`))
		rec := httptest.NewRecorder()
		served := make(chan struct{})
		go func() {
			defer close(served)
			handler.ServeHTTP(rec, req)
		}()
		waitQueued(t, store, 1)
		time.Sleep(held)
		if cancelRequest {
			cancel()
			<-served
			release()
		} else {
			release()
			<-served
		}
		if err := <-holder; err != nil {
			t.Fatal(err)
		}
		return rec.Code
	}

	if status := issueBehind(false); status != http.StatusCreated {
		t.Fatalf("issue behind a held queue: %d", status)
	}
	if line := lastLine(); !strings.Contains(line, "session issue source=192.0.2.1 result=ok ") || queueMillis(line) < held {
		t.Fatalf("issue behind a held queue: %q, want result=ok and queue_ms of at least %v", line, held)
	}
	if status := issueBehind(true); status != http.StatusInternalServerError {
		t.Fatalf("issue canceled in the queue: %d", status)
	}
	if line := lastLine(); !strings.Contains(line, "session issue source=192.0.2.1 result=canceled ") || !strings.HasSuffix(line, ": wait for the write queue: context canceled") || queueMillis(line) < held {
		t.Fatalf("issue canceled in the queue: %q, want result=canceled with its error and queue_ms of at least %v", line, held)
	}

	if err := store.db.Close(); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sessions", strings.NewReader(`{"client_machine":"machine-a"}`)))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("issue with the store closed: %d", rec.Code)
	}
	if line := lastLine(); !strings.Contains(line, "session issue source=192.0.2.1 result=store_failed ") || !strings.HasSuffix(line, "sql: database is closed") {
		t.Fatalf("issue with the store closed: %q, want result=store_failed with the store's error", line)
	}
}

// writerFunc is an io.Writer made of a function.
type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
