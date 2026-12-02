package session

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strings"
	"time"
)

// Client issues and revokes sessions over the interface: the unix socket (Socket) on
// the gateway's machine, or the TCP address (Address) with this machine's credential
// (Credential) from another machine. Exactly one of Socket and Address is set.
type Client struct {
	Socket     string // path of the unix socket Server.ServeUnix listens on
	Address    string // host:port Server.ServeTCP listens on, or https://host:port when it serves TLS
	Credential string // the machine credential sent with every request over Address
	Issuing    Retry  // how Issue is attempted; a zero field takes issueRetry's value
	Revoking   Retry  // how Revoke is attempted; a zero field takes revokeRetry's value
	// Retrying, when set, is called before each retry with the error of the attempt
	// that failed and the wait before the next one.
	Retrying func(err error, wait time.Duration)
	roots    *x509.CertPool // the CAs an https Address is checked against; nil for the system's
}

// Retry is how the client attempts one call: at most Attempts tries, each bounded by
// Timeout, retried only after a connection error, a timeout or a 5xx answer that is
// not a *Refusal. Before the nth retry it waits a random time in
// [Backoff·2^(n-1), Backoff·2^n), so that launchers that failed together do not retry
// together and each wait is longer than the one before.
type Retry struct {
	Attempts int
	Timeout  time.Duration
	Backoff  time.Duration
}

// issueRetry and revokeRetry are the defaults. A gateway busy with many sessions
// starting at once answers late rather than not at all, so an attempt gets well over
// the store's wait for its write lock.
var (
	issueRetry  = Retry{Attempts: 3, Timeout: 30 * time.Second, Backoff: time.Second}
	revokeRetry = Retry{Attempts: 2, Timeout: 15 * time.Second, Backoff: time.Second}
)

// or returns r with each zero field taken from def.
func (r Retry) or(def Retry) Retry {
	if r.Attempts == 0 {
		r.Attempts = def.Attempts
	}
	if r.Timeout == 0 {
		r.Timeout = def.Timeout
	}
	if r.Backoff == 0 {
		r.Backoff = def.Backoff
	}
	return r
}

// attempt runs try under r until it succeeds, fails for good, the attempts run out or
// ctx ends, and returns the error of the last try. try reports whether its failure is
// worth another try.
func (c *Client) attempt(ctx context.Context, r Retry, try func(ctx context.Context) (retry bool, err error)) error {
	for n := 1; ; n++ {
		tryCtx, cancel := context.WithTimeout(ctx, r.Timeout)
		retry, err := try(tryCtx)
		cancel()
		if err == nil || !retry || n >= r.Attempts || ctx.Err() != nil {
			return err
		}
		wait := r.Backoff << (n - 1)
		if wait > 0 {
			wait += rand.N(wait)
		}
		if c.Retrying != nil {
			c.Retrying(err, wait)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return err
		case <-timer.C:
		}
	}
}

// ErrSocketUnavailable means the socket could not be reached.
var ErrSocketUnavailable = errors.New("session socket unavailable")

// maxResponseBody bounds what the client reads from a response.
const maxResponseBody = 8192

// httpClient returns a client for the interface and the origin of its URLs. Over an
// https Address that is the address itself, checked against the CAs; otherwise the
// client dials the socket or address for every request and the host in the origin is
// a placeholder. Each attempt's context bounds its request.
func (c *Client) httpClient() (*http.Client, string) {
	if strings.HasPrefix(c.Address, "https://") {
		transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: c.roots, MinVersion: tls.VersionTLS12}}
		return &http.Client{Transport: transport}, c.Address
	}
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				if c.Address != "" {
					return (&net.Dialer{}).DialContext(ctx, "tcp", c.Address)
				}
				return (&net.Dialer{}).DialContext(ctx, "unix", c.Socket)
			},
		},
	}, "http://session"
}

// Issue asks the gateway for a session for clientMachine, with launchMeta (nil for
// none) saved on it, and returns the grant. The credential is in Grant.Token and
// nowhere else; errors never contain it. A gateway that cannot serve a new session
// answers with a *Refusal, returned as the error. Issue is attempted as c.Issuing
// says; a *Refusal and any other 4xx answer are not retried.
func (c *Client) Issue(ctx context.Context, clientMachine string, launchMeta json.RawMessage) (Grant, error) {
	body, err := json.Marshal(issueRequest{ClientMachine: clientMachine, LaunchMeta: launchMeta})
	if err != nil {
		return Grant{}, fmt.Errorf("encode session request: %v", err)
	}
	client, origin := c.httpClient()
	defer client.CloseIdleConnections()
	var grant Grant
	err = c.attempt(ctx, c.Issuing.or(issueRetry), func(ctx context.Context) (retry bool, err error) {
		grant, retry, err = c.issueOnce(ctx, client, origin, body)
		return retry, err
	})
	return grant, err
}

// issueOnce makes one attempt of Issue and reports whether its failure is worth
// another.
func (c *Client) issueOnce(ctx context.Context, client *http.Client, origin string, body []byte) (Grant, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/sessions", bytes.NewReader(body))
	if err != nil {
		return Grant{}, false, fmt.Errorf("session request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Address != "" {
		req.Header.Set("Authorization", "Bearer "+c.Credential)
	}
	resp, err := client.Do(req)
	if err != nil {
		return Grant{}, true, fmt.Errorf("%w: %v", ErrSocketUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
	if err != nil {
		return Grant{}, true, fmt.Errorf("read session response: %v", err)
	}
	if resp.StatusCode != http.StatusCreated {
		var refused Refusal
		if json.Unmarshal(data, &refused) == nil && refused.Code != "" && strings.HasPrefix(refused.Message, "redcoast:") {
			return Grant{}, false, &refused
		}
		return Grant{}, resp.StatusCode >= 500, fmt.Errorf("session interface refused the request: status %d", resp.StatusCode)
	}
	var grant Grant
	if err := json.Unmarshal(data, &grant); err != nil || grant.Token == "" || grant.SessionID == "" || grant.ReverseProxy == "" || grant.ForwardProxy == "" {
		return Grant{}, false, errors.New("session interface returned an incomplete grant")
	}
	return grant, false, nil
}

// Revoke ends the session token identifies. ErrUnknownSession reports that the
// gateway no longer knows it. Revoke is attempted as c.Revoking says; a 4xx answer is
// not retried.
func (c *Client) Revoke(ctx context.Context, token string) error {
	client, origin := c.httpClient()
	defer client.CloseIdleConnections()
	return c.attempt(ctx, c.Revoking.or(revokeRetry), func(ctx context.Context) (bool, error) {
		return revokeOnce(ctx, client, origin, token)
	})
}

// revokeOnce makes one attempt of Revoke and reports whether its failure is worth
// another.
func revokeOnce(ctx context.Context, client *http.Client, origin, token string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, origin+"/sessions/current", nil)
	if err != nil {
		return false, fmt.Errorf("session request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return true, fmt.Errorf("%w: %v", ErrSocketUnavailable, err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBody))
	_ = resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return false, nil
	case http.StatusUnauthorized:
		return false, ErrUnknownSession
	default:
		return resp.StatusCode >= 500, fmt.Errorf("session interface refused the revocation: status %d", resp.StatusCode)
	}
}
