package billing

import (
	"bytes"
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
// It does not retry: a failed call returns an error for the host's own retry, with the same
// idempotency key. Stripe keeps a key's answer for at least a day, including a failure once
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
}

// Error is the status, Stripe's code and its message.
func (e *Error) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.HTTPStatus)
	}
	if e.Code != "" {
		return fmt.Sprintf("stripe: %d %s: %s", e.HTTPStatus, e.Code, msg)
	}
	return fmt.Sprintf("stripe: %d: %s", e.HTTPStatus, msg)
}

// Retryable reports whether the same request, with the same idempotency key, may succeed
// if sent again: a conflict, a rate limit or a fault on Stripe's side.
func (e *Error) Retryable() bool {
	return e.HTTPStatus == http.StatusConflict || e.HTTPStatus == http.StatusTooManyRequests ||
		e.HTTPStatus >= 500
}

// IsNotFound reports whether err is Stripe saying the object does not exist.
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.HTTPStatus == http.StatusNotFound
}

func (c *Client) do(ctx context.Context, method, path string, form url.Values, idempotencyKey string, out any) error {
	if c.APIKey == "" {
		return errors.New("stripe: no API key")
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
		body = bytes.NewReader([]byte(form.Encode()))
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return fmt.Errorf("stripe: %w", err)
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
		return fmt.Errorf("stripe: %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return fmt.Errorf("stripe: %s %s: reading response: %w", method, path, err)
	}
	if resp.StatusCode >= 300 {
		var wrapped struct {
			Error Error `json:"error"`
		}
		_ = json.Unmarshal(raw, &wrapped)
		e := wrapped.Error
		e.HTTPStatus = resp.StatusCode
		e.RequestID = resp.Header.Get("Request-Id")
		return &e
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("stripe: %s %s: decoding response: %w", method, path, err)
	}
	return nil
}

// setMetadata refuses a key with brackets, which would be read as a different field.
func setMetadata(form url.Values, metadata map[string]string) error {
	for k, v := range metadata {
		if k == "" || strings.ContainsAny(k, "[]") {
			return fmt.Errorf("stripe: metadata key %q is empty or has a bracket", k)
		}
		form.Set("metadata["+k+"]", v)
	}
	return nil
}
