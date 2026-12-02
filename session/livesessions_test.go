package session

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// boundedScan matches the plan lines a query under the write lock may have although they
// read a whole table or index: account_state holds one row per account, and a partial
// index of live sessions holds the live sessions only, not every session ever issued.
var boundedScan = regexp.MustCompile(`^SCAN (account_state$|\w+ USING (COVERING )?INDEX sessions_live_)`)

// scans returns the lines of query's plan that read a whole table or index, but for
// those boundedScan matches. Every parameter is NULL; the plan does not depend on the
// values.
func scans(t *testing.T, db *sql.DB, query string) []string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, make([]any, strings.Count(query, "?"))...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(detail, "SCAN ") && !boundedScan.MatchString(detail) {
			out = append(out, detail)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// Two queries as they were before version 15, for the control arm.
const (
	scanningMachineCount  = "SELECT COUNT(*) FROM sessions WHERE client_machine = ? AND ended_at IS NULL"
	scanningActiveAliases = `SELECT b.alias, COUNT(*) FROM bindings b JOIN sessions s ON s.id = b.session_id
		WHERE s.ended_at IS NULL AND s.last_seen_at >= ? AND s.id != ? GROUP BY b.alias`
)

// TestLockedQueriesSearchIndexes runs session issues for a machine, a local issue, the
// bindings of a new session, of one whose lease expired and of one gone idle, a
// revocation, ExpireIdle and a machine's revocation through the recording driver, and
// checks that no statement they run reads a whole table: each reaches sessions and bindings through an index, or reads the
// partial index of live sessions whole. Control arm: without the indexes, the machine's
// count and the active count as they were before version 15 scan.
func TestLockedQueriesSearchIndexes(t *testing.T) {
	ctx := context.Background()
	c := newClock()
	store, path := open(t, c)
	const credential = "machine-a-synthetic-credential"
	if err := store.AddMachine(ctx, "client-a", hashOf(credential), 4); err != nil {
		t.Fatal(err)
	}
	query := url.Values{}
	query.Set("_txlock", "immediate")
	query["_pragma"] = []string{"foreign_keys(1)"}
	db, err := sql.Open("sqlite-recording", fileURI(path, query))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	recorded := &Store{db: db, cfg: store.cfg}
	statements.Lock()
	statements.texts = nil
	statements.Unlock()

	other, err := recorded.IssueForMachine(ctx, credential, "198.51.100.2", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := recorded.BindFrom(ctx, other.Token, "198.51.100.2", accounts); err != nil {
		t.Fatal(err)
	}
	issued, err := recorded.IssueForMachine(ctx, credential, "198.51.100.2", nil)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := recorded.BindFrom(ctx, issued.Token, "198.51.100.2", accounts); err != nil || b.Reason != "new" {
		t.Fatalf("first binding = %+v, %v", b, err)
	}
	c.Advance(store.cfg.Lease)
	if _, err := recorded.BindFrom(ctx, issued.Token, "198.51.100.2", accounts); err != nil {
		t.Fatal(err)
	}
	local, err := recorded.Issue(ctx, "local-machine", LocalSource, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.Advance(store.cfg.IdleExpiry)
	if _, err := recorded.Bind(ctx, local.Token, accounts); !errors.Is(err, ErrUnknownSession) {
		t.Fatalf("idle binding: %v", err)
	}
	if ended, err := recorded.ExpireIdle(ctx); err != nil || ended != 2 {
		t.Fatalf("ExpireIdle = %d, %v", ended, err)
	}
	last, err := recorded.IssueForMachine(ctx, credential, "198.51.100.2", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := recorded.RevokeFrom(ctx, last.Token, "198.51.100.2", "client_exit"); err != nil {
		t.Fatal(err)
	}
	if _, err := recorded.IssueForMachine(ctx, credential, "198.51.100.2", nil); err != nil {
		t.Fatal(err)
	}
	if ended, err := recorded.RevokeMachine(ctx, "client-a"); err != nil || ended != 1 {
		t.Fatalf("RevokeMachine = %d, %v", ended, err)
	}

	statements.Lock()
	texts := slices.Clone(statements.texts)
	statements.Unlock()
	slices.Sort(texts)
	texts = slices.Compact(texts)
	for _, want := range []string{"COUNT(*) FROM sessions WHERE client_machine", "GROUP BY b.alias", "UPDATE bindings SET lease_expires_at", "end_reason = ?", "SET revoked_at"} {
		if !slices.ContainsFunc(texts, func(q string) bool { return strings.Contains(q, want) }) {
			t.Fatalf("no statement with %q ran: the fixture does not reach it", want)
		}
	}
	for _, q := range texts {
		if lines := scans(t, store.db, q); len(lines) > 0 {
			t.Errorf("%s\nreads a whole table: %v", strings.Join(strings.Fields(q), " "), lines)
		}
	}
	for _, statement := range undoV15 {
		if _, err := store.db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{scanningMachineCount, scanningActiveAliases} {
		if lines := scans(t, store.db, q); len(lines) == 0 {
			t.Errorf("control arm: %s does not scan without the indexes", strings.Join(strings.Fields(q), " "))
		}
	}
}

// TestIssueCountsIdleSessionsOut checks a machine's limit at its edges: sessions past the
// idle expiry do not count and are not ended by the issue, so the decision is the one
// made when the issue ended them first. A session counts as idle from the moment its last
// request, or its creation when it has none, is the idle expiry ago.
func TestIssueCountsIdleSessionsOut(t *testing.T) {
	ctx := context.Background()
	const limit = 3
	expiry := 30 * time.Second // open's idle expiry
	type held struct {
		ago      time.Duration // since the last request, or the creation when unseen
		unseen   bool
		machineB bool // held by another machine
	}
	for _, test := range []struct {
		name    string
		held    []held
		allowed bool
	}{
		{"under_the_limit", []held{{ago: 0}, {ago: time.Second}}, true},
		{"at_the_limit", []held{{ago: 0}, {ago: 0}, {ago: expiry - time.Millisecond}}, false},
		{"at_the_limit_one_exactly_idle", []held{{ago: 0}, {ago: 0}, {ago: expiry}}, true},
		{"at_the_limit_one_unseen_idle", []held{{ago: 0}, {ago: 0}, {ago: expiry, unseen: true}}, true},
		{"at_the_limit_one_unseen_not_idle", []held{{ago: 0}, {ago: 0}, {ago: expiry - time.Millisecond, unseen: true}}, false},
		{"all_idle", []held{{ago: expiry}, {ago: 2 * expiry}, {ago: time.Hour}}, true},
		{"other_machine_does_not_count", []held{{ago: 0}, {ago: 0}, {ago: 0, machineB: true}}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := newClock()
			store, _ := open(t, c)
			const credA, credB = "machine-a-synthetic-credential", "machine-b-synthetic-credential"
			if err := store.AddMachine(ctx, "client-a", hashOf(credA), limit); err != nil {
				t.Fatal(err)
			}
			if err := store.AddMachine(ctx, "client-b", hashOf(credB), limit); err != nil {
				t.Fatal(err)
			}
			now := c.Now().UnixMilli()
			for _, h := range test.held {
				credential := credA
				if h.machineB {
					credential = credB
				}
				issued, err := store.IssueForMachine(ctx, credential, "198.51.100.2", nil)
				if err != nil {
					t.Fatal(err)
				}
				at := now - h.ago.Milliseconds()
				seen := sql.NullInt64{Int64: at, Valid: !h.unseen}
				if _, err := store.db.Exec("UPDATE sessions SET created_at = ?, last_seen_at = ? WHERE id = ?", at, seen, issued.ID); err != nil {
					t.Fatal(err)
				}
			}
			_, err := store.IssueForMachine(ctx, credA, "198.51.100.2", nil)
			var refused *MachineLimit
			switch {
			case test.allowed && err != nil:
				t.Fatalf("refused: %v", err)
			case !test.allowed && !errors.As(err, &refused):
				t.Fatalf("got %v, want the machine's limit", err)
			}
			if got := count(t, store, "SELECT COUNT(*) FROM sessions WHERE ended_at IS NOT NULL"); got != 0 {
				t.Fatalf("the issue ended %d sessions, want none", got)
			}
		})
	}
}

// TestExpireIdleEdgesAndBatches checks that ExpireIdle ends a session from the moment its
// last request, or its creation when it has none, is the idle expiry ago, and not a
// millisecond before; and that it ends more sessions than one batch holds.
func TestExpireIdleEdgesAndBatches(t *testing.T) {
	ctx := context.Background()
	c := newClock()
	store, _ := open(t, c)
	expiry := store.cfg.IdleExpiry.Milliseconds()
	now := c.Now().UnixMilli()
	insert := func(id string, created int64, seen sql.NullInt64) {
		t.Helper()
		if _, err := store.db.Exec("INSERT INTO sessions (id, token_hash, client_machine, source_addr, created_at, last_seen_at) VALUES (?, ?, 'machine-a', 'local', ?, ?)",
			id, "hash-"+id, created, seen); err != nil {
			t.Fatal(err)
		}
	}
	insert("seen-exactly", now-2*expiry, sql.NullInt64{Int64: now - expiry, Valid: true})
	insert("seen-just-short", now-2*expiry, sql.NullInt64{Int64: now - expiry + 1, Valid: true})
	insert("unseen-exactly", now-expiry, sql.NullInt64{})
	insert("unseen-just-short", now-expiry+1, sql.NullInt64{})
	for i := range pruneBatch + 1 {
		insert(fmt.Sprintf("old-%04d", i), now-3*expiry, sql.NullInt64{Int64: now - 2*expiry, Valid: true})
	}
	ended, err := store.ExpireIdle(ctx)
	if err != nil || ended != pruneBatch+3 {
		t.Fatalf("ExpireIdle = %d, %v, want %d", ended, err, pruneBatch+3)
	}
	for id, want := range map[string]string{"seen-exactly": "idle", "unseen-exactly": "idle", "seen-just-short": "", "unseen-just-short": "", "old-0000": "idle", fmt.Sprintf("old-%04d", pruneBatch): "idle"} {
		var reason sql.NullString
		if err := store.db.QueryRow("SELECT end_reason FROM sessions WHERE id = ?", id).Scan(&reason); err != nil || reason.String != want {
			t.Errorf("%s ended with %q (%v), want %q", id, reason.String, err, want)
		}
	}
}

// TestRunIdleExpiryEndsLaterIdleSessions checks that RunIdleExpiry keeps running after its
// first run: the first run ends the session already idle at the start, a session that
// goes idle after that run is ended at a later one, and one with a recent request (the
// control arm) is not.
func TestRunIdleExpiryEndsLaterIdleSessions(t *testing.T) {
	ctx := context.Background()
	c := newClock()
	store, _ := open(t, c)
	issue := func() Issued {
		t.Helper()
		issued, err := store.Issue(ctx, "machine-a", LocalSource, nil)
		if err != nil {
			t.Fatal(err)
		}
		return issued
	}
	early := issue()
	c.Advance(store.cfg.IdleExpiry)
	later, fresh := issue(), issue()
	run, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- store.RunIdleExpiry(run, 10*time.Millisecond) }()
	waitIdleEnd := func(id string) {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for count(t, store, "SELECT COUNT(*) FROM sessions WHERE id = ? AND end_reason = 'idle'", id) == 0 {
			select {
			case err := <-done:
				t.Fatalf("RunIdleExpiry returned %v before ending session %s", err, id)
			case <-deadline:
				t.Fatalf("session %s was not ended within 10 s", id)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	waitIdleEnd(early.ID)
	c.Advance(store.cfg.IdleExpiry - time.Second)
	if _, err := store.Bind(ctx, fresh.Token, accounts); err != nil {
		t.Fatal(err)
	}
	c.Advance(time.Second)
	waitIdleEnd(later.ID)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := count(t, store, "SELECT COUNT(*) FROM sessions WHERE id = ? AND ended_at IS NULL", fresh.ID); got != 1 {
		t.Fatal("the session with a recent request was ended")
	}
}

// liveIndexes returns the SQL of the partial indexes on sessions, by name.
func liveIndexes(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	rows, err := db.Query("SELECT name, sql FROM sqlite_schema WHERE type = 'index' AND tbl_name = 'sessions' AND name LIKE 'sessions_live_%'")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var name, text string
		if err := rows.Scan(&name, &text); err != nil {
			t.Fatal(err)
		}
		out[name] = text
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// tableRows returns every row of the sessions and bindings tables as text, in order.
func tableRows(t *testing.T, db *sql.DB) []string {
	t.Helper()
	var out []string
	for _, query := range []string{
		"SELECT id, token_hash, client_machine, source_addr, launch_meta, created_at, last_seen_at, ended_at, end_reason FROM sessions ORDER BY id",
		"SELECT session_id, alias, bound_at, lease_expires_at, reason FROM bindings ORDER BY session_id",
	} {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprint(values...))
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// TestMigrateToV15 checks that a version-14 file gets the indexes of live sessions with
// every session and binding kept, and that a new file has them too. Control arm: the
// version-14 file has neither index.
func TestMigrateToV15(t *testing.T) {
	ctx := context.Background()
	c := newClock()
	store, path := open(t, c)
	want := map[string]string{
		"sessions_live_machine": "CREATE INDEX sessions_live_machine ON sessions(client_machine) WHERE ended_at IS NULL",
		"sessions_live_seen":    "CREATE INDEX sessions_live_seen ON sessions(last_seen_at) WHERE ended_at IS NULL",
	}
	if got := liveIndexes(t, store.db); !reflect.DeepEqual(got, want) {
		t.Fatalf("indexes of a new file = %v, want %v", got, want)
	}
	meta := []byte(`{"client":"example"}`)
	for i := range 3 {
		issued, err := store.Issue(ctx, fmt.Sprintf("machine-%d", i), LocalSource, meta)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Bind(ctx, issued.Token, accounts); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := store.Revoke(ctx, issued.Token, "client_exit"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := store.Issue(ctx, "machine-unseen", LocalSource, nil); err != nil {
		t.Fatal(err)
	}
	before := tableRows(t, store.db)
	for _, statement := range append(slices.Clone(undoV15), "PRAGMA user_version = 14") {
		if _, err := store.db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if got := liveIndexes(t, store.db); len(got) != 0 {
		t.Fatalf("control arm: the version-14 file has %v", got)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	migrated, err := Open(ctx, path, Config{Now: c.Now})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = migrated.Close() }()
	if got := count(t, migrated, "PRAGMA user_version"); got != schemaVersion {
		t.Fatalf("version %d, want %d", got, schemaVersion)
	}
	if got := liveIndexes(t, migrated.db); !reflect.DeepEqual(got, want) {
		t.Fatalf("indexes after the migration = %v, want %v", got, want)
	}
	if after := tableRows(t, migrated.db); len(before) != 7 || !reflect.DeepEqual(after, before) {
		t.Fatalf("rows after the migration:\n%v\nbefore:\n%v", after, before)
	}
}
