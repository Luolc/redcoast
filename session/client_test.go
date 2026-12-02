package session

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Luolc/redcoast/internal/testtls"
)

// TestClient checks the client against the in-process interface: an issued grant has
// the credential and both entrypoints and the credential is accepted by Bind; revoking
// it makes Bind refuse it and a second revoke reports an unknown session; a missing
// socket reports ErrSocketUnavailable and issues nothing.
func TestClient(t *testing.T) {
	store, _ := open(t, newClock())
	entrypoints := Entrypoints{ReverseProxy: "http://127.0.0.1:8789", ForwardProxy: "127.0.0.1:8791"}
	socket, _, _ := startUnix(t, NewServer(store, entrypoints, func() []string { return accounts }))
	client := &Client{Socket: socket}
	ctx := context.Background()
	grant, err := client.Issue(ctx, "machine-a", []byte(`{"pid": 7}`))
	if err != nil || grant.Entrypoints != entrypoints || grant.SessionID == "" {
		t.Fatalf("issue returned %+v, %v", grant, err)
	}
	if b, err := store.Bind(ctx, grant.Token, accounts); err != nil || b.SessionID != grant.SessionID {
		t.Fatalf("issued credential not accepted: %+v %v", b, err)
	}
	if err := client.Revoke(ctx, grant.Token); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Bind(ctx, grant.Token, accounts); !errors.Is(err, ErrUnknownSession) {
		t.Fatalf("got %v after revoke, want ErrUnknownSession", err)
	}
	if err := client.Revoke(ctx, grant.Token); !errors.Is(err, ErrUnknownSession) {
		t.Fatalf("second revoke got %v, want ErrUnknownSession", err)
	}
	if _, err := client.Issue(ctx, "machine-a", nil); err != nil {
		t.Fatalf("control arm: issue over the live socket failed: %v", err)
	}
	absent := &Client{Socket: filepath.Join(t.TempDir(), "none.sock"), Issuing: quickRetry, Revoking: quickRetry}
	if _, err := absent.Issue(ctx, "machine-a", nil); !errors.Is(err, ErrSocketUnavailable) {
		t.Fatalf("got %v with no socket, want ErrSocketUnavailable", err)
	}
	if err := absent.Revoke(ctx, grant.Token); !errors.Is(err, ErrSocketUnavailable) {
		t.Fatalf("got %v with no socket, want ErrSocketUnavailable", err)
	}
	if got := count(t, store, "SELECT COUNT(*) FROM sessions"); got != 2 {
		t.Fatalf("%d sessions stored, want 2", got)
	}
	// A gateway with every account over hard refuses with a *Refusal the caller can
	// inspect; the credential-free message is the gateway's own.
	reset := store.cfg.Now().Add(time.Hour)
	for _, alias := range accounts {
		read(t, store, alias, Window7d, 0.95, "allowed_warning", reset)
	}
	var refused *Refusal
	if _, err := client.Issue(ctx, "machine-a", nil); !errors.As(err, &refused) || refused.Code != "quota_exhausted" || !refused.ResetAt.Equal(reset) || !strings.HasPrefix(err.Error(), "redcoast:") {
		t.Fatalf("got %v with every account over hard, want a quota_exhausted Refusal", err)
	}
}

// TestClientOverTLS issues and revokes a session over an https address with a client
// that trusts the test CA. Control arm: a client checking against the system's CAs
// fails before any session is issued.
func TestClientOverTLS(t *testing.T) {
	certs := testtls.New(t)
	store, _ := open(t, newClock())
	ctx := context.Background()
	schedule(t, store, "sample-a", "pro")
	if err := store.AddMachine(ctx, "client-a", hashOf("machine-a-synthetic-credential"), 0); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(store, Entrypoints{ReverseProxy: "https://gateway.example.test:8789", ForwardProxy: "gateway.example.test:8791"}, func() []string { return accounts })
	serveCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- server.ServeTCPListener(serveCtx, tls.NewListener(listener, &tls.Config{Certificates: []tls.Certificate{certs.Certificate}}))
	}()
	t.Cleanup(func() { cancel(); <-done })
	address := "https://" + listener.Addr().String()
	untrusted := &Client{Address: address, Credential: "machine-a-synthetic-credential", Issuing: quickRetry}
	if _, err := untrusted.Issue(ctx, "", nil); !errors.Is(err, ErrSocketUnavailable) || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("a client without the CA: %v", err)
	}
	client := &Client{Address: address, Credential: "machine-a-synthetic-credential", roots: certs.Roots}
	grant, err := client.Issue(ctx, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if grant.ReverseProxy != "https://gateway.example.test:8789" {
		t.Fatalf("grant %+v", grant.Entrypoints)
	}
	var sessions int
	if err := store.db.QueryRow("SELECT COUNT(*) FROM sessions").Scan(&sessions); err != nil || sessions != 1 {
		t.Fatalf("sessions issued: %d %v", sessions, err)
	}
	if err := client.Revoke(ctx, grant.Token); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Bind(ctx, grant.Token, accounts); !errors.Is(err, ErrUnknownSession) {
		t.Fatalf("after revocation: %v", err)
	}
}

// fakeGateway serves POST /sessions and DELETE /sessions/current by handing the nth
// request (from 1) to answer, and counts the requests. It speaks plain HTTP over TCP,
// as a gateway without TLS does.
func fakeGateway(t *testing.T, answer func(n int, w http.ResponseWriter, r *http.Request)) (string, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer(int(requests.Add(1)), w, r)
	}))
	t.Cleanup(server.Close)
	return server.Listener.Addr().String(), &requests
}

// hang answers nothing until the client gives up. The server notices that the client
// went away only once the request body has been read.
func hang(_ http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	<-r.Context().Done()
}

// grantFor writes a complete grant.
func grantFor(w http.ResponseWriter) {
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write([]byte(`{"session_id":"s1","token":"rcs_synthetic-session-token","reverse_proxy":"http://127.0.0.1:8789","forward_proxy":"127.0.0.1:8791"}`))
}

// quickRetry is the retry the tests use: the defaults' shape with short waits.
var quickRetry = Retry{Attempts: 3, Timeout: 100 * time.Millisecond, Backoff: time.Millisecond}

// TestIssueRetry checks which failures Issue retries: a request that times out and a
// 5xx answer are tried again, up to three attempts in all; a gateway refusal and any
// other 4xx answer are not. When every attempt fails, the error is the last one's, a
// timeout still wraps ErrSocketUnavailable, and neither it nor the retry notices carry
// the machine credential.
func TestIssueRetry(t *testing.T) {
	const credential = "machine-synthetic-credential"
	for _, test := range []struct {
		name     string
		answer   func(n int, w http.ResponseWriter, r *http.Request)
		requests int32
		check    func(err error) bool
	}{
		{"two_timeouts_then_grant", func(n int, w http.ResponseWriter, r *http.Request) {
			if n <= 2 {
				hang(w, r)
				return
			}
			grantFor(w)
		}, 3, func(err error) bool { return err == nil }},
		{"502_503_then_grant", func(n int, w http.ResponseWriter, _ *http.Request) {
			switch n {
			case 1:
				http.Error(w, "bad gateway", http.StatusBadGateway)
			case 2:
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			default:
				grantFor(w)
			}
		}, 3, func(err error) bool { return err == nil }},
		{"refusal_not_retried", func(_ int, w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"code":"machine_limit","message":"redcoast: the machine has too many sessions"}`))
		}, 1, func(err error) bool {
			var refused *Refusal
			return errors.As(err, &refused) && refused.Code == "machine_limit"
		}},
		{"refusal_with_5xx_not_retried", func(_ int, w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"code":"no_account","message":"redcoast: no account available"}`))
		}, 1, func(err error) bool {
			var refused *Refusal
			return errors.As(err, &refused) && refused.Code == "no_account"
		}},
		{"4xx_not_retried", func(_ int, w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "bad request", http.StatusBadRequest)
		}, 1, func(err error) bool { return err != nil && strings.HasSuffix(err.Error(), "status 400") }},
		{"three_timeouts", func(_ int, w http.ResponseWriter, r *http.Request) { hang(w, r) }, 3, func(err error) bool {
			return errors.Is(err, ErrSocketUnavailable) && strings.HasPrefix(err.Error(), "session socket unavailable")
		}},
		{"three_5xx", func(_ int, w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}, 3, func(err error) bool { return err != nil && strings.HasSuffix(err.Error(), "status 503") }},
	} {
		t.Run(test.name, func(t *testing.T) {
			address, requests := fakeGateway(t, test.answer)
			var notices []string
			var waits []time.Duration
			client := &Client{Address: address, Credential: credential, Issuing: quickRetry, Retrying: func(err error, wait time.Duration) {
				notices = append(notices, err.Error())
				waits = append(waits, wait)
			}}
			grant, err := client.Issue(context.Background(), "", nil)
			if !test.check(err) {
				t.Fatalf("issue returned %+v, %v", grant, err)
			}
			if err == nil && grant.Token != "rcs_synthetic-session-token" {
				t.Fatalf("grant %+v", grant)
			}
			if got := requests.Load(); got != test.requests {
				t.Fatalf("gateway got %d requests, want %d", got, test.requests)
			}
			if len(notices) != int(test.requests)-1 {
				t.Fatalf("%d retry notices for %d requests", len(notices), test.requests)
			}
			// Each wait is drawn from [Backoff·2^(n-1), Backoff·2^n).
			for i, wait := range waits {
				if low := quickRetry.Backoff << i; wait < low || wait >= 2*low {
					t.Fatalf("wait %d is %v, want it in [%v, %v)", i+1, wait, low, 2*low)
				}
			}
			for _, text := range append(notices, fmt.Sprint(err)) {
				if strings.Contains(text, credential) {
					t.Fatalf("the machine credential leaked into %q", text)
				}
			}
		})
	}
}

// TestRetryFollowsContext checks that a call ends when its context does during the
// wait before a retry.
func TestRetryFollowsContext(t *testing.T) {
	address, requests := fakeGateway(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	})
	ctx, cancel := context.WithCancel(context.Background())
	// The first wait is at least 3 s; ending the context must cut it short.
	client := &Client{Address: address, Credential: "synthetic", Issuing: Retry{Attempts: 3, Timeout: time.Minute, Backoff: 3 * time.Second}, Retrying: func(error, time.Duration) { cancel() }}
	start := time.Now()
	if _, err := client.Issue(ctx, "", nil); err == nil || !strings.HasSuffix(err.Error(), "status 503") {
		t.Fatalf("issue returned %v, want the first attempt's error", err)
	}
	if got, took := requests.Load(), time.Since(start); got != 1 || took > 2*time.Second {
		t.Fatalf("gateway got %d requests in %v, want 1 and no wait", got, took)
	}
}

// TestRevokeRetry checks that Revoke tries once more after a timeout or a 5xx answer,
// and not after the gateway says it does not know the session.
func TestRevokeRetry(t *testing.T) {
	const token = "rcs_synthetic-session-token"
	for _, test := range []struct {
		name     string
		answer   func(n int, w http.ResponseWriter, r *http.Request)
		requests int32
		check    func(err error) bool
	}{
		{"timeout_then_revoked", func(n int, w http.ResponseWriter, r *http.Request) {
			if n == 1 {
				hang(w, r)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}, 2, func(err error) bool { return err == nil }},
		{"500_then_revoked", func(n int, w http.ResponseWriter, _ *http.Request) {
			if n == 1 {
				http.Error(w, "session store unavailable", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}, 2, func(err error) bool { return err == nil }},
		{"unknown_not_retried", func(_ int, w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unknown session", http.StatusUnauthorized)
		}, 1, func(err error) bool { return errors.Is(err, ErrUnknownSession) }},
		{"two_timeouts", func(_ int, w http.ResponseWriter, r *http.Request) { hang(w, r) }, 2, func(err error) bool {
			return errors.Is(err, ErrSocketUnavailable)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			address, requests := fakeGateway(t, test.answer)
			var notices []string
			client := &Client{Address: address, Revoking: Retry{Attempts: 2, Timeout: 100 * time.Millisecond, Backoff: time.Millisecond}, Retrying: func(err error, _ time.Duration) {
				notices = append(notices, err.Error())
			}}
			err := client.Revoke(context.Background(), token)
			if !test.check(err) {
				t.Fatalf("revoke returned %v", err)
			}
			if got := requests.Load(); got != test.requests {
				t.Fatalf("gateway got %d requests, want %d", got, test.requests)
			}
			for _, text := range append(notices, fmt.Sprint(err)) {
				if strings.Contains(text, token) {
					t.Fatalf("the session credential leaked into %q", text)
				}
			}
		})
	}
}

// TestRetryDefaults pins how Issue and Revoke are attempted when the caller sets
// nothing, and that a field left zero takes the default's value.
func TestRetryDefaults(t *testing.T) {
	for _, test := range []struct {
		name      string
		got, want Retry
	}{
		{"issue", (&Client{}).Issuing.or(issueRetry), Retry{Attempts: 3, Timeout: 30 * time.Second, Backoff: time.Second}},
		{"revoke", (&Client{}).Revoking.or(revokeRetry), Retry{Attempts: 2, Timeout: 15 * time.Second, Backoff: time.Second}},
		{"issue_attempts_only", Retry{Attempts: 1}.or(issueRetry), Retry{Attempts: 1, Timeout: 30 * time.Second, Backoff: time.Second}},
	} {
		if test.got != test.want {
			t.Errorf("%s: %+v, want %+v", test.name, test.got, test.want)
		}
	}
}
