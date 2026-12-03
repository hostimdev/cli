// Package client builds an authenticated Hostim API client from resolved config
// and maps API error responses (including 429 rate limiting) into Go errors.
package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/hostimdev/cli/api"
	"github.com/hostimdev/cli/internal/config"
)

// UserAgent is sent on every request so CLI traffic can be told apart from the
// console in the backend access logs. cmd sets it to the build version.
var UserAgent = "hostim-cli/dev"

// userAgent is a request editor that stamps UserAgent on outgoing requests.
func userAgent(_ context.Context, req *http.Request) error {
	req.Header.Set("User-Agent", UserAgent)
	return nil
}

// New returns a ClientWithResponses that injects the Bearer token and
// transparently retries on 429 responses, honouring Retry-After.
func New(r config.Resolved) (*api.ClientWithResponses, error) {
	if r.Token == "" {
		return nil, config.ErrNoToken
	}
	httpClient := &http.Client{
		Timeout: 60 * time.Second,
		Transport: &retryTransport{
			base:       http.DefaultTransport,
			maxRetries: 4,
			maxBackoff: 30 * time.Second,
		},
	}
	auth := api.WithRequestEditorFn(func(_ context.Context, req *http.Request) error {
		req.Header.Set("Authorization", "Bearer "+r.Token)
		return nil
	})
	return api.NewClientWithResponses(r.APIURL, api.WithHTTPClient(httpClient), auth,
		api.WithRequestEditorFn(userAgent), api.WithRequestEditorFn(refuseMasked))
}

// NewAnonymous returns a client for the endpoints that take no token (the
// device-login flow), with the same 429 retry behaviour as New. Without it a
// single rate-limited poll would end a login that is otherwise fine.
func NewAnonymous(apiURL string) (*api.ClientWithResponses, error) {
	httpClient := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &retryTransport{
			base:       http.DefaultTransport,
			maxRetries: 4,
			maxBackoff: 30 * time.Second,
		},
	}
	return api.NewClientWithResponses(apiURL, api.WithHTTPClient(httpClient),
		api.WithRequestEditorFn(userAgent))
}

// APIError is a structured error built from a non-2xx API response.
type APIError struct {
	Status  int
	Code    string // GenericMessage.error, when present
	Message string // GenericMessage.message, when present
}

func (e *APIError) Error() string {
	var msg string
	switch {
	case e.Message != "" && e.Code != "":
		msg = fmt.Sprintf("%s (%s)", e.Message, e.Code)
	case e.Message != "":
		msg = e.Message
	case e.Code != "":
		msg = e.Code
	default:
		msg = fmt.Sprintf("request failed with status %d", e.Status)
	}
	if h := statusHint(e.Status, msg); h != "" {
		return msg + "; " + h
	}
	return msg
}

// statusHint names the fix for the statuses whose cause is always the same,
// whatever the command was, and for a limited API token's 403. Other 403s
// explain themselves. Every command reports API failures through Check, so
// this is the only place that has to know.
func statusHint(status int, msg string) string {
	switch {
	case status == http.StatusUnauthorized:
		return "run `hostim login`, or pass --token / set HOSTIM_TOKEN"
	case status == http.StatusForbidden && strings.HasPrefix(msg, "this API token"):
		return "change the token's access at https://console.hostim.dev/api-tokens, or use a token with full access"
	case status >= 500:
		return "the API failed, not your request; retry in a moment"
	}
	return ""
}

// Check returns an *APIError if the response status is >= 400, else nil.
// Generated response structs expose StatusCode() and a Body []byte field, so
// callers use client.Check(resp.StatusCode(), resp.Body).
func Check(status int, body []byte) error {
	if status < 400 {
		return nil
	}
	e := &APIError{Status: status}
	var gm api.GenericMessage
	if len(body) > 0 && json.Unmarshal(body, &gm) == nil {
		e.Code = gm.Error
		e.Message = gm.Message
	}
	return e
}

// retryTransport retries idempotent-safe requests on HTTP 429, waiting for the
// Retry-After interval (falling back to exponential backoff). Non-429 responses
// and network errors pass through unchanged.
type retryTransport struct {
	base       http.RoundTripper
	maxRetries int
	maxBackoff time.Duration
}

func (t *retryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	backoff := 500 * time.Millisecond
	for attempt := 0; ; attempt++ {
		resp, err := t.base.RoundTrip(req)
		if err != nil || resp.StatusCode != http.StatusTooManyRequests || attempt >= t.maxRetries {
			return resp, err
		}
		wait := retryAfter(resp, backoff)
		if wait > t.maxBackoff {
			wait = t.maxBackoff
		}
		resp.Body.Close()
		select {
		case <-time.After(wait):
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		if backoff < t.maxBackoff {
			backoff *= 2
		}
	}
}

// retryAfter parses the Retry-After header (delta-seconds) or falls back to the
// supplied backoff.
func retryAfter(resp *http.Response, fallback time.Duration) time.Duration {
	if v := resp.Header.Get("Retry-After"); v != "" {
		if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
			return time.Duration(secs) * time.Second
		}
	}
	return fallback
}
