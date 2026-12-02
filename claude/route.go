package claude

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Luolc/redcoast/session"
)

// requestState is what the layers of one request share through its context: the
// binding the router found and whether the gateway answered in place of the upstream.
type requestState struct {
	sessionID           string
	alias               string
	upstreamStatus      int            // the upstream's status when a response arrived; 0 otherwise
	upstreamUnavailable bool           // set by respondUpstreamUnavailable
	failure             string         // why the upstream could not be reached, set with upstreamUnavailable
	forwarded           time.Time      // when the request was handed to the reverse proxy
	phases              upstreamPhases // how far the request got toward the upstream
	cut                 error          // errIdleTimeout or errMaxDuration when the limits ended the request
	meter               *usageMeter    // reads the response's usage; nil when it is not read
}

// stateKey is the context key of the request's *requestState.
type stateKey struct{}

// withState returns ctx carrying a new request state, or ctx itself with the state it
// already carries.
func withState(ctx context.Context) (context.Context, *requestState) {
	if state, ok := ctx.Value(stateKey{}).(*requestState); ok {
		return ctx, state
	}
	state := &requestState{}
	return context.WithValue(ctx, stateKey{}, state), state
}

// accountKey is the context key under which the router stores the request's *account
// for Rewrite and the account transport.
type accountKey struct{}

// boundAtKey is the context key of the time the request was bound to its account.
type boundAtKey struct{}

// withAccount binds ctx to account a at now, before the request reads a's credential.
func withAccount(ctx context.Context, a *account, now time.Time) context.Context {
	return context.WithValue(context.WithValue(ctx, accountKey{}, a), boundAtKey{}, now)
}

// accountFrom returns the account the router bound the request to, or nil.
func accountFrom(ctx context.Context) *account {
	a, _ := ctx.Value(accountKey{}).(*account)
	return a
}

// accountTransport sends each outgoing request through the transport of the account
// the router bound it to.
type accountTransport struct{}

// RoundTrip dispatches to the bound account's transport.
func (accountTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	a := accountFrom(r.Context())
	if a == nil {
		return nil, errors.New("request has no account")
	}
	return a.transport.RoundTrip(r)
}

// The shapes of the Claude Code IDs the traffic table keeps: the session ID is the
// transcript's UUID, the agent ID is the lowercase hex name of the sub-agent's
// transcript. A header value of another shape is neither stored nor forwarded, so a
// credential placed in one of these headers goes nowhere.
var (
	claudeSessionID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	claudeAgentID   = regexp.MustCompile(`^[0-9a-f]{8,32}$`)
)

// claudeIDHeaders maps the two headers to their accepted shapes.
var claudeIDHeaders = map[string]*regexp.Regexp{"X-Claude-Code-Session-Id": claudeSessionID, "X-Claude-Code-Agent-Id": claudeAgentID}

// notSessionCredential answers a credential the gateway never issues, most often the
// person's own Claude login sent by a claude that redcoast-client did not start. It
// differs from "unknown session" so the two can be told apart; neither echoes the
// credential.
const notSessionCredential = "not a redcoast session credential; start claude through redcoast-client"

// indefinitePause is the pause an operator or the egress check writes without an end.
// A person clears it with Resume.
var indefinitePause = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

// credentialPause is how long an account rests after the upstream refused its token.
// The pause ends on its own so that a refusal the gateway misread cannot take an
// account out for good; a token that is really revoked is refused again on the next
// request and the pause starts over.
const credentialPause = time.Hour

// allowedRequests are the only method and escaped path pairs the reverse proxy
// forwards for Claude; anything else is answered 403 without reaching the upstream. Claude Code's
// LLM gateway protocol names /v1/messages and the optional count_tokens as the
// endpoints behind ANTHROPIC_BASE_URL, plus a HEAD /api/hello at startup that may be
// refused; the gateway's own Claude Code runs sent nothing else to the base URL. The
// startup check carries no credential, so listing it only keeps its answer the 401 of
// a missing credential.
var allowedRequests = map[string]bool{
	"POST /v1/messages":              true,
	"POST /v1/messages/count_tokens": true,
	"HEAD /api/hello":                true,
}

// inferenceRequests are the allowed requests that use the account's token for a model
// request. Only their 401s can pause an account.
var inferenceRequests = map[string]bool{
	"POST /v1/messages":              true,
	"POST /v1/messages/count_tokens": true,
}

// oauthBeta is the anthropic-beta value that carries the OAuth capability. Without it
// the upstream answers a subscription token with 401, so a 401 to a request that lacks
// it says nothing about the token.
const oauthBeta = "oauth-2025-04-20"

// maxRequestLine bounds the method and path kept in the row of a refused request.
const maxRequestLine = 256

// requestLine is the method and escaped path of r, the key of allowedRequests.
func requestLine(r *http.Request) string {
	return r.Method + " " + r.URL.EscapedPath()
}

// router is the reverse-proxy entrypoint: it authenticates the session credential,
// has the session store evaluate the binding, forwards through the bound account and
// writes one traffic row per request.
type router struct {
	store    *session.Store
	accounts *Accounts
	provider Provider
	upstream *url.URL
	port     int
	proxy    *httputil.ReverseProxy
	limits   Limits
	refusals refusalRows
	failures failureRuns
	renewals renewals
	rounds   roundLock
	now      func() time.Time // the clock Retry-After and pauses are measured on; tests inject the store's
}

// newRouter returns the entrypoint in front of upstream for provider. transport carries
// the outgoing requests; it must end in accountTransport.
func newRouter(store *session.Store, accounts *Accounts, upstream *url.URL, provider Provider, transport http.RoundTripper) *router {
	rt := &router{store: store, accounts: accounts, provider: provider, upstream: upstream, port: 443, limits: DefaultLimits, now: time.Now}
	if port := upstream.Port(); port != "" {
		// parseOrigin accepted the URL, so the port is numeric.
		rt.port, _ = strconv.Atoi(port)
	} else if upstream.Scheme == "http" {
		rt.port = 80
	}
	if provider.Guard != nil {
		transport = guarded{transport, provider.Guard}
	}
	rt.proxy = newReverseProxy(upstream, provider.Prefix, transport, rt.inspectUpstream)
	return rt
}

// ServeHTTP authenticates and forwards one inference request, then records it.
func (rt *router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, state := withState(r.Context())
	r = r.WithContext(ctx)
	start := time.Now()
	row := session.Traffic{At: start.UTC(), Kind: "inference", Host: rt.upstream.Hostname(), Port: rt.port,
		ClaudeSession: claudeID(r.Header, "X-Claude-Code-Session-Id"), ClaudeAgent: claudeID(r.Header, "X-Claude-Code-Agent-Id")}
	up := countBody(r)
	down := &countingWriter{ResponseWriter: w}
	line := requestLine(r)
	defer func() {
		// ReverseProxy panics with http.ErrAbortHandler when the upstream body fails
		// after the response started. Record first, then re-panic so net/http still
		// aborts the client connection.
		aborted := recover()
		row.BytesUp, row.BytesDown, row.Status, row.Failure = up.count, down.count, state.upstreamStatus, state.failure
		row.Duration = time.Since(start)
		if state.meter != nil {
			row.Usage = state.meter.result()
		}
		if row.Result == "" {
			row.Result = outcome(state, r.Context().Err() != nil || aborted != nil)
		}
		rt.upstreamFailed(r.Context(), state, up.complete())
		if !refusedBeforeBinding[row.Result] || rt.refusals.allow(session.SourceOf(r.RemoteAddr), rt.now()) {
			rt.record(row)
		}
		if aborted != nil {
			panic(aborted)
		}
	}()
	if rt.provider.Screen != nil {
		if status, message := rt.provider.Screen(r); status != 0 {
			row.Result, row.Request = screenResult(status), truncate(line, maxRequestLine)
			http.Error(down, message, status)
			return
		}
	}
	if !rt.provider.Requests[line] {
		row.Result, row.Request = "forbidden", truncate(line, maxRequestLine)
		http.Error(down, "redcoast: request not allowed", http.StatusForbidden)
		return
	}
	token, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !found {
		row.Result = "auth_failed"
		http.Error(down, "session credential required", http.StatusUnauthorized)
		return
	}
	binding, a, err := rt.accounts.bind(ctx, token, session.SourceOf(r.RemoteAddr))
	// A recognised session is recorded even when no account can serve it.
	state.sessionID, row.SessionID = binding.SessionID, binding.SessionID
	var exhausted *session.QuotaExhausted
	switch {
	case errors.Is(err, session.ErrNotSessionCredential):
		row.Result = "not_session"
		http.Error(down, rt.provider.NotSession, http.StatusUnauthorized)
		return
	case errors.Is(err, session.ErrUnknownSession):
		row.Result = "auth_failed"
		http.Error(down, "unknown session", http.StatusUnauthorized)
		return
	case errors.Is(err, session.ErrWrongSource):
		// The session exists and is not touched; only the address is wrong.
		row.Result = "wrong_source"
		http.Error(down, "session used from another address", http.StatusUnauthorized)
		return
	case errors.Is(err, session.ErrNoAccount):
		row.Result = "no_account"
		http.Error(down, "redcoast: no account available", http.StatusServiceUnavailable)
		return
	case errors.As(err, &exhausted):
		row.Result = "quota_exhausted"
		localRateLimit(down, exhausted.ResetAt, rt.now())
		return
	case errors.Is(err, errBindingQueue):
		row.Result = "limited"
		http.Error(down, "gateway busy", http.StatusServiceUnavailable)
		return
	case err != nil:
		row.Result = "store_failed"
		log.Printf("bind failed result=store_failed kind=inference: %v", err)
		http.Error(down, "session store unavailable", http.StatusServiceUnavailable)
		return
	}
	state.alias, row.Alias = binding.Alias, binding.Alias
	if a == nil {
		row.Result = "no_account"
		http.Error(down, "bound account unavailable", http.StatusServiceUnavailable)
		return
	}
	select {
	case a.slots <- struct{}{}:
		defer func() { <-a.slots }()
	default:
		row.Result = "limited"
		http.Error(down, "gateway busy", http.StatusServiceUnavailable)
		return
	}
	state.forwarded = time.Now()
	forwarded := httptrace.WithClientTrace(withAccount(ctx, a, rt.now()), state.phases.trace())
	serveWithLimits(rt.proxy, rt.limits, state, up, down, r.WithContext(forwarded))
}

// screenResult is the result of a request the provider's screen answered with status.
func screenResult(status int) string {
	if status == http.StatusUpgradeRequired {
		return "upgrade_declined"
	}
	return "refused"
}

// localRateLimit answers a request no account can serve because every account is at or
// over the hard threshold. The body is in the API's error shape so that the client
// shows it, and the message names the gateway so that it cannot be mistaken for an
// upstream limit. Retry-After is the time to the earliest reset when one is known. No
// anthropic-ratelimit-unified-* headers are forged.
func localRateLimit(w http.ResponseWriter, resetAt, now time.Time) {
	message := "redcoast: local gateway quota exhausted, every account is over its hard threshold"
	if !resetAt.IsZero() {
		w.Header().Set("Retry-After", strconv.FormatInt(int64(max(resetAt.Sub(now), time.Second)/time.Second), 10))
		message += ", earliest reset " + resetAt.UTC().Format(time.RFC3339)
	}
	body, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"type": "rate_limit_error", "message": message}})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = w.Write(body)
}

// outcome classifies a forwarded request: idle_timeout or max_duration when the limits
// ended it, upstream_failed when the gateway answered for an unreachable upstream,
// incomplete when the client left or the upstream body broke off before the stream's
// final event, ok otherwise. Clients such as the Codex CLI close the stream as soon as
// they read the final event, before the upstream ends its body. It reads the meter's
// final, so it runs after the meter's result.
func outcome(state *requestState, interrupted bool) string {
	switch {
	case state.cut != nil:
		return state.cut.Error()
	case state.upstreamUnavailable:
		return "upstream_failed"
	case interrupted && (state.meter == nil || !state.meter.final):
		return "incomplete"
	}
	return "ok"
}

// inspectUpstream runs on every upstream response before it is written back. It keeps
// the upstream's status for the traffic row, hands the response to recordUpstream,
// ends the account's run of upstream failures and puts a usage meter on its body. The
// response passes through unchanged and is not replayed.
func (rt *router) inspectUpstream(res *http.Response) error {
	state, ok := res.Request.Context().Value(stateKey{}).(*requestState)
	if ok {
		state.upstreamStatus = res.StatusCode
	}
	source := "response"
	if res.StatusCode == http.StatusTooManyRequests {
		source = "429"
	}
	rt.recordUpstream(res, source)
	rt.failures.answered(accountFrom(res.Request.Context()).alias)
	if ok {
		if state.meter = newUsageMeter(res, rt.provider.Usage); state.meter != nil {
			res.Body = state.meter
		}
	}
	return nil
}

// recordUpstream saves the quota readings of an upstream response for the account its
// request was sent through, under source, and returns them. When the upstream refuses
// the account's token it pauses the account for credentialPause, or until a renewal
// it queues succeeds when the provider renews credentials, and when it
// rate-limits the account it pauses it until the earliest reset, so that sessions bind
// elsewhere. Failures are logged.
func (rt *router) recordUpstream(res *http.Response, source string) []session.Reading {
	ctx := res.Request.Context()
	a := accountFrom(ctx)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), captureWriteTimeout)
	defer cancel()
	// Only a refresh logs the windows it lacks: its probe asks for them, while an
	// ordinary response may carry any subset.
	var dropped func(window, reason, status string)
	if source == "refresh" {
		dropped = func(window, reason, status string) {
			if status != "" {
				log.Printf("quota window dropped alias=%s window=%s reason=%s status=%q", a.alias, window, reason, status)
				return
			}
			log.Printf("quota window dropped alias=%s window=%s reason=%s", a.alias, window, reason)
		}
	}
	readings := rt.provider.Readings(res.Header, source, dropped)
	if err := rt.store.RecordQuota(ctx, a.alias, readings); err != nil {
		log.Printf("quota record failed alias=%s", a.alias)
	}
	switch res.StatusCode {
	case http.StatusUnauthorized:
		// The request read the credential after it was bound, so a renewal that settled
		// after that is known to have covered the credential this response refused, even
		// when the response arrived after the renewal settled.
		refusedAt, _ := ctx.Value(boundAtKey{}).(time.Time)
		if !rt.provider.Refused(res) {
			break
		}
		until := rt.now().Add(credentialPause)
		if rt.provider.Renew != nil {
			until = indefinitePause
		}
		if err := rt.store.Pause(ctx, a.alias, until, "upstream_401"); err != nil {
			log.Printf("account pause failed alias=%s", a.alias)
		}
		if rt.provider.Renew != nil {
			rt.renewals.queue(a.alias, refusedAt)
		}
	case http.StatusTooManyRequests:
		// The upstream refused the account: the session's next request binds elsewhere
		// and this one is not replayed. The pause ends at the earliest reset the
		// response reports, or after a fixed interval when it reports none.
		if err := rt.store.Pause(ctx, a.alias, retryAfter(readings, rt.now()), session.QuotaPauseReason); err != nil {
			log.Printf("account pause failed alias=%s", a.alias)
		}
	}
	return readings
}

// An account through which the upstream could not be reached upstreamFailureRun
// times in a row within upstreamFailureWindow rests for upstreamFailurePause, so that
// the sessions bound to it rebind instead of failing on it. The pause ends on its own:
// an exit or an upstream route that recovers is chosen again without an operator, and
// one that has not recovered fails another run and rests again.
const (
	upstreamFailureRun    = 5
	upstreamFailureWindow = 2 * time.Minute
	upstreamFailurePause  = 5 * time.Minute
)

// upstreamFailedReason is the pause reason of an account after a run of upstream
// failures.
const upstreamFailedReason = "upstream_failed"

// accountFault reports whether a request counts against its account, by the failure
// respondUpstreamUnavailable named. A failure before the transport got a connection
// for the request, through the account's exit to the upstream, counts as it is:
// getting a connection reads nothing of the request. A reset or a timeout awaiting the
// response head comes after it and counts only when bodyRead reports the client's body
// read to its end without an error, so that a body the client breaks never counts.
// Every other failure says nothing about the account: the client left or broke its
// body, a limit, a stop or the provider's guard ended the request, the upstream
// switched protocols, or the cause is unknown.
func accountFault(state *requestState, bodyRead bool) bool {
	switch failure := state.failure; {
	case failure == "egress_dial", failure == "egress_unanswered", failure == "dial", failure == "tls",
		strings.HasPrefix(failure, "egress_connect_"):
		return true
	case failure == "reset", failure == "response_header_timeout":
		return bodyRead
	}
	return false
}

// upstreamFailed counts a request that accountFault holds against its account and,
// when it completes a run, pauses the account for upstreamFailurePause. The log line
// names only the alias.
func (rt *router) upstreamFailed(client context.Context, state *requestState, bodyRead bool) {
	if !accountFault(state, bodyRead) {
		return
	}
	alias, now := state.alias, rt.now()
	if !rt.failures.fail(alias, now) {
		return
	}
	until := now.Add(upstreamFailurePause)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(client), captureWriteTimeout)
	defer cancel()
	if err := rt.store.Pause(ctx, alias, until, upstreamFailedReason); err != nil {
		log.Printf("account pause failed alias=%s", alias)
		return
	}
	log.Printf("account paused alias=%s reason=%s failures=%d until=%s", alias, upstreamFailedReason, upstreamFailureRun, until.UTC().Format(time.RFC3339))
}

// failureRuns holds, by alias, the times of the upstream failures since the account's
// last upstream response.
type failureRuns struct {
	mu   sync.Mutex
	runs map[string][]time.Time
}

// fail notes a failure of alias at now and reports whether it completes a run:
// upstreamFailureRun failures within upstreamFailureWindow with no upstream response
// in between. A completed run starts over.
func (f *failureRuns) fail(alias string, now time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.runs == nil {
		f.runs = map[string][]time.Time{}
	}
	run := f.runs[alias]
	for len(run) > 0 && now.Sub(run[0]) >= upstreamFailureWindow {
		run = run[1:]
	}
	run = append(run, now)
	if len(run) >= upstreamFailureRun {
		delete(f.runs, alias)
		return true
	}
	f.runs[alias] = run
	return false
}

// answered ends alias's run: the upstream answered a request sent through the account.
func (f *failureRuns) answered(alias string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.runs, alias)
}

// maxErrorBody bounds the part of a 401 body read to classify it.
const maxErrorBody = 64 << 10

// tokenRefused reports whether a 401 means the upstream refused the account's token: the
// request was an inference request that carried the OAuth capability, and the body is
// the API's error shape with type authentication_error, which the API documents for a
// malformed, revoked or expired credential. A client cannot produce such a 401 by
// leaving out the capability or by calling another endpoint. The body is read up to
// maxErrorBody and put back in front of the rest, so the client still gets all of it.
func tokenRefused(res *http.Response) bool {
	out := res.Request
	if !inferenceRequests[requestLine(out)] || !hasOAuthBeta(out.Header) {
		return false
	}
	head, err := io.ReadAll(io.LimitReader(res.Body, maxErrorBody))
	res.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), res.Body), res.Body}
	if err != nil {
		return false
	}
	body := io.Reader(bytes.NewReader(head))
	switch res.Header.Get("Content-Encoding") {
	case "", "identity":
	case "gzip":
		if body, err = gzip.NewReader(body); err != nil {
			return false
		}
	default:
		return false
	}
	var parsed struct {
		Type  string `json:"type"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	return json.NewDecoder(body).Decode(&parsed) == nil && parsed.Type == "error" && parsed.Error.Type == "authentication_error"
}

// hasOAuthBeta reports whether one of the comma-separated anthropic-beta values is oauthBeta.
func hasOAuthBeta(header http.Header) bool {
	for _, value := range header.Values("Anthropic-Beta") {
		for item := range strings.SplitSeq(value, ",") {
			if strings.TrimSpace(item) == oauthBeta {
				return true
			}
		}
	}
	return false
}

// truncate returns s cut to at most n bytes.
func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// rateLimitPause is how long an account rests after a 429 that reports no reset time.
const rateLimitPause = 5 * time.Minute

// retryAfter is the earliest reset among readings, or now plus rateLimitPause.
func retryAfter(readings []session.Reading, now time.Time) time.Time {
	until := time.Time{}
	for _, r := range readings {
		if !r.ResetAt.IsZero() && r.ResetAt.After(now) && (until.IsZero() || r.ResetAt.Before(until)) {
			until = r.ResetAt
		}
	}
	if until.IsZero() {
		return now.Add(rateLimitPause)
	}
	return until
}

// record writes one traffic row under its own deadline, so a canceled request is still
// recorded. A failure is logged; the response is not affected.
func (rt *router) record(row session.Traffic) {
	ctx, cancel := context.WithTimeout(context.Background(), captureWriteTimeout)
	defer cancel()
	if err := rt.store.RecordTraffic(ctx, row); err != nil {
		log.Print("traffic record failed")
	}
}

// claudeID returns the value of the named Claude Code ID header when it has the
// header's shape. Otherwise it removes the header, so the value is neither recorded
// nor forwarded, and returns "".
func claudeID(header http.Header, name string) string {
	values := header.Values(name)
	if len(values) == 1 && claudeIDHeaders[name].MatchString(values[0]) {
		return values[0]
	}
	header.Del(name)
	return ""
}

// errClientBody wraps an error reading the client's request body, so that the failed
// forward it causes is not taken for the upstream's failure.
var errClientBody = errors.New("client request body")

// countingReader counts the bytes read from a request body and reports them to the
// request's watchdog once it has one. It also notes whether the body was read to its
// end, its declared length or io.EOF, and whether a read failed; an error other than
// io.EOF comes wrapped in errClientBody.
type countingReader struct {
	io.ReadCloser
	count  int64
	length int64 // the declared length; -1 when unknown
	dog    *watchdog
	whole  atomic.Bool
	broken atomic.Bool
}

// Read reads from the body and adds to the count.
func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.count += int64(n)
	if n > 0 && c.dog != nil {
		c.dog.touch()
	}
	if err != nil && err != io.EOF {
		c.broken.Store(true)
		err = fmt.Errorf("%w: %w", errClientBody, err)
	}
	if err == io.EOF || c.length >= 0 && c.count >= c.length {
		c.whole.Store(true)
	}
	return n, err
}

// countBody puts a countingReader on r's body and returns it. A request without a body
// counts as read to its end.
func countBody(r *http.Request) *countingReader {
	up := &countingReader{ReadCloser: r.Body, length: r.ContentLength}
	if r.Body == nil || r.Body == http.NoBody {
		up.whole.Store(true)
		return up
	}
	r.Body = up
	return up
}

// complete reports whether the body was read to its end and no read failed.
func (c *countingReader) complete() bool {
	return c.whole.Load() && !c.broken.Load()
}

// countingWriter counts the body bytes written to the client and reports them to the
// request's watchdog once it has one.
type countingWriter struct {
	http.ResponseWriter
	count int64
	dog   *watchdog
}

// Unwrap lets http.ResponseController reach the wrapped writer.
func (c *countingWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// Write counts the bytes the wrapped writer accepted.
func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	c.count += int64(n)
	if n > 0 && c.dog != nil {
		c.dog.touch()
	}
	return n, err
}
