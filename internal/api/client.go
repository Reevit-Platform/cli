// Package api is a minimal Reevit API client for the CLI. Authorization is
// the scoped API key; the backend enforces scopes on every route.
package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/Reevit-Platform/cli/internal/config"
)

type Client struct {
	cfg  config.Config
	http *http.Client
}

func New(cfg config.Config) *Client {
	return &Client{cfg: cfg, http: &http.Client{Timeout: 30 * time.Second, CheckRedirect: NoRedirect}}
}

// NoRedirect stops the client at the first redirect.
//
// The key travels in X-Reevit-Key. net/http strips Authorization and Cookie
// when a redirect leaves the original host, but forwards every other header,
// so a redirect would carry the key to wherever it pointed. The API does not
// redirect; one that appears is reported, not followed.
func NoRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// redirectError describes a 3xx the client refused to follow.
func redirectError(resp *http.Response) error {
	return fmt.Errorf(
		"the API answered with a redirect (%d) — the CLI does not follow redirects, because your key would go with them; check REEVIT_API_URL",
		resp.StatusCode)
}

func (c *Client) Mode() string { return c.cfg.Mode }

type APIError struct {
	Status  int
	Code    string `json:"code"`
	Message string `json:"message"`
	ErrText string `json:"error"`
}

func (e *APIError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = e.ErrText
	}

	return fmt.Sprintf("Reevit API %d (%s): %s", e.Status, e.Code, msg)
}

// Hint returns a one-line next step for the API failures a developer can
// actually act on, or "" when there is nothing useful to say. The CLI's error
// printer looks for this method (cmd.RenderError).
func (e *APIError) Hint() string {
	switch {
	case e.Status == 401:
		return "run `reevit login` to get a fresh key"
	case e.Status == 403:
		return "your key lacks a required scope — run `reevit login` for a fresh test-mode key, " +
			"or use a key with the scope from Dashboard → Developers → API keys"
	case e.Status == 429:
		return "you are being rate limited — wait a moment and retry"
	case e.Status >= 500:
		return "Reevit returned a server error — retry; if it persists, check https://status.reevit.io"
	}

	return ""
}

// Refused reports whether the API turned the caller away for who it is: a key
// that is revoked, expired or unknown (401), or one that may not do this (403).
// Retrying the same request with the same key gets the same answer.
func (e *APIError) Refused() bool {
	return e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden
}

// maxErrorBody caps how much of a failed response is read. An error envelope
// is a few hundred bytes; a proxy's HTML error page need not be.
const maxErrorBody = 64 * 1024

// errorFrom builds the error for a failed response from the API's envelope.
// A body that is not that envelope (an empty one, a proxy's HTML page) still
// yields a code, and fallback as the message when there is one.
func errorFrom(status int, raw []byte, fallback string) *APIError {
	apiErr := &APIError{Status: status}
	_ = json.Unmarshal(raw, apiErr)

	// Unmarshal fills what it can before failing, and the envelope has no
	// business overriding the status the server actually sent.
	apiErr.Status = status

	if apiErr.Code == "" {
		apiErr.Code = fmt.Sprintf("http_%d", status)
	}

	if apiErr.Message == "" && apiErr.ErrText == "" {
		apiErr.Message = fallback
	}

	return apiErr
}

type Request struct {
	Method     string
	Path       string // e.g. /payments
	Query      url.Values
	Body       any
	Idempotent bool // adds an Idempotency-Key (money-moving routes)

	// IdempotencyKey overrides the derived key.
	//
	// The escape hatch for the cost of deriving: two deliberate, byte-identical
	// operations inside the backend's idempotency window collapse into one. Set
	// this to force a genuinely separate second call.
	IdempotencyKey string
}

// deriveIdempotencyKey builds a key from the operation itself — method, path
// (query included) and the exact body bytes about to be sent.
//
// A fresh uuid.NewString() per invocation, which is what this used to send,
// cannot deduplicate anything. A key only earns the name when a *retry of the
// same logical operation* carries the same value, and a per-call UUID
// guarantees it never does: re-running a command after a timeout looked like a
// brand-new payment to the backend, leaving its own duplicate guards as the
// only thing between a retry and a second charge.
//
// Hashing the marshalled body instead of re-canonicalising the Go value means
// the key describes exactly what goes on the wire, so the two cannot drift.
// encoding/json is deterministic for a given value — map keys are sorted and
// struct fields follow declaration order — so the same operation hashes the
// same on every run. Reordering a request struct's fields would change the key
// across CLI versions; that only affects a retry spanning an upgrade inside the
// backend's window, which is not worth pinning declaration order for.
//
// The API key is deliberately not mixed in. The backend already scopes
// idempotency records by organization, and salting per key would make the same
// operation from two shells look distinct — the exact behaviour being fixed.
func deriveIdempotencyKey(method, target string, body []byte) string {
	sum := sha256.New()
	fmt.Fprintf(sum, "%s\n%s\n", method, target)
	_, _ = sum.Write(body)

	return hex.EncodeToString(sum.Sum(nil))[:32]
}

func (c *Client) Do(ctx context.Context, req Request, out any) error {
	target := req.Path
	if len(req.Query) > 0 {
		target += "?" + req.Query.Encode()
	}

	endpoint := c.cfg.BaseURL + "/v1" + target

	var (
		payload []byte
		body    io.Reader
	)

	if req.Body != nil {
		encoded, err := json.Marshal(req.Body)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}

		payload = encoded
		body = bytes.NewReader(payload)
	}

	method := req.Method
	if method == "" {
		method = http.MethodGet
	}

	httpReq, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Reevit-Key", c.cfg.APIKey)
	httpReq.Header.Set("X-Reevit-Mode", c.cfg.Mode)
	httpReq.Header.Set("X-Reevit-Client", "reevit-cli")

	if req.Idempotent {
		key := req.IdempotencyKey
		if key == "" {
			key = deriveIdempotencyKey(method, target, payload)
		}

		httpReq.Header.Set("Idempotency-Key", key)
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return fmt.Errorf("request %s %s: %w", method, req.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return redirectError(resp)
	}

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode >= 400 {
		return errorFrom(resp.StatusCode, raw, "")
	}

	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}

	return nil
}
