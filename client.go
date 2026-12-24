package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// APIVersion is the Stripe API version every request is pinned to. Webhook endpoints
// should be created with the same version; [Event.Subscription] reads the shapes of both
// sides of the 2025-03-31.basil change, so an older endpoint still decodes.
const APIVersion = "2025-08-27.basil"

const maxResponse = 4 << 20

// Client calls Stripe Billing with one secret key. Its zero value is not usable: set
// APIKey. It is safe for concurrent use.
//
// It does not retry: a failed call returns an error, which [Retryable] says whether the host
// should retry, with the same idempotency key. Stripe keeps a key's answer for at least a day, including a failure once
// the request had begun, such as a declined card, so a different request needs a new key.
// A key expires: a host must record what it created, not rely on the key to find it again.
type Client struct {
	APIKey string
	// BaseURL defaults to https://api.stripe.com.
	BaseURL string
	// Version defaults to [APIVersion].
	Version string
	// HTTPClient defaults to a client with a 30 second timeout.
	HTTPClient *http.Client
}

var defaultHTTPClient = &http.Client{Timeout: 30 * time.Second}

// Error is a response from Stripe that was not a success.
type Error struct {
	HTTPStatus int    `json:"-"`
	Type       string `json:"type"`
	Code       string `json:"code"`
	Param      string `json:"param"`
	Message    string `json:"message"`
	RequestID  string `json:"-"`

	shouldRetry string
}

// Error is the status, Stripe's code and its message.
func (e *Error) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.HTTPStatus)
	}
	if e.Code != "" {
		return fmt.Sprintf("billing: stripe %d %s: %s", e.HTTPStatus, e.Code, msg)
	}
	return fmt.Sprintf("billing: stripe %d: %s", e.HTTPStatus, msg)
}

// ErrNotFound is Stripe saying the object does not exist: errors.Is reports an [*Error] that
// is a 404 as ErrNotFound.
var ErrNotFound = errors.New("billing: not found")

// Is reports whether e is target, for [ErrNotFound].
func (e *Error) Is(target error) bool {
	return target == ErrNotFound && e.HTTPStatus == http.StatusNotFound
}

// Retryable reports whether sending the same request again, with the same idempotency key,
// may succeed with nothing else changed: the request got no answer, or Stripe's answer was
// a conflict, a rate limit or a fault of its own. Stripe's Stripe-Should-Retry header, when
// it sends one, decides instead. A request whose context ended is not retryable: the
// caller stopped it. Stripe's own libraries retry a rate limit only when it is a lock
// timeout, because they retry at once; a rate limit is retryable here after backing off.
func Retryable(err error) bool {
	if e, ok := errors.AsType[*Error](err); ok {
		switch e.shouldRetry {
		case "true":
			return true
		case "false":
			return false
		}
		return e.HTTPStatus == http.StatusConflict || e.HTTPStatus == http.StatusTooManyRequests ||
			e.HTTPStatus >= 500
	}
	_, ok := errors.AsType[*noAnswer](err)
	return ok
}

// noAnswer is a request that failed before Stripe answered it, so it may have been done.
type noAnswer struct{ err error }

func (e *noAnswer) Error() string { return e.err.Error() }
func (e *noAnswer) Unwrap() error { return e.err }

// unanswered marks err retryable unless ctx ended it. The HTTP client's own timeout does
// not end ctx, so a request that took too long stays retryable.
func unanswered(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return err
	}
	return &noAnswer{err}
}

func (c *Client) do(ctx context.Context, method, path string, form url.Values, idempotencyKey string, out any) error {
	if c.APIKey == "" {
		return errors.New("billing: no API key")
	}
	base := c.BaseURL
	if base == "" {
		base = "https://api.stripe.com"
	}
	target := base + path
	var body io.Reader
	if method == http.MethodGet || method == http.MethodDelete {
		if len(form) > 0 {
			target += "?" + form.Encode()
		}
	} else {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return fmt.Errorf("billing: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	version := c.Version
	if version == "" {
		version = APIVersion
	}
	req.Header.Set("Stripe-Version", version)
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}

	hc := c.HTTPClient
	if hc == nil {
		hc = defaultHTTPClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return unanswered(ctx, fmt.Errorf("billing: %s %s: %w", method, path, err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return unanswered(ctx, fmt.Errorf("billing: %s %s: reading response: %w", method, path, err))
	}
	if resp.StatusCode >= 300 {
		var wrapped struct {
			Error Error `json:"error"`
		}
		_ = json.Unmarshal(raw, &wrapped)
		e := wrapped.Error
		e.HTTPStatus = resp.StatusCode
		e.RequestID = resp.Header.Get("Request-Id")
		e.shouldRetry = resp.Header.Get("Stripe-Should-Retry")
		return &e
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("billing: %s %s: decoding response: %w", method, path, err)
	}
	return nil
}

// setMetadata refuses a key with brackets, which would be read as a different field.
func setMetadata(form url.Values, metadata map[string]string) error {
	for k, v := range metadata {
		if k == "" || strings.ContainsAny(k, "[]") {
			return fmt.Errorf("billing: metadata key %q is empty or has a bracket", k)
		}
		form.Set("metadata["+k+"]", v)
	}
	return nil
}
