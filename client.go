package billing

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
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
// It does not retry. [Retryable] says whether a failed call may be made again, with the same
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

	shouldRetry string
	repeatable  bool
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
// may succeed with nothing else changed, and do it only once.
//
// Stripe's Stripe-Should-Retry header decides, when Stripe sends one. Otherwise a conflict
// or a rate limit is retryable, since Stripe did nothing. A fault of Stripe's own, or no
// answer at all, including from a request whose context ended, is retryable when sending
// the request twice does no more than sending it once: a read, a cancel, a change that
// only sets something, or a change with an idempotency key, which Stripe answers with
// its first reply. A change without a key, such as an unkeyed create, may already have
// been made, so it is not. Retry later, with a live context. A request that cannot reach
// Stripe as configured, such as to a certificate that does not verify, is not retryable.
//
// Stripe's own libraries retry a rate limit only when it is a lock timeout, because they
// retry at once; a rate limit is retryable here after backing off.
func Retryable(err error) bool {
	if e, ok := errors.AsType[*Error](err); ok {
		switch e.shouldRetry {
		case "true":
			return true
		case "false":
			return false
		}
		return e.HTTPStatus == http.StatusConflict || e.HTTPStatus == http.StatusTooManyRequests ||
			e.HTTPStatus >= 500 && e.repeatable
	}
	_, ok := errors.AsType[*noAnswer](err)
	return ok
}

// noAnswer is a request that failed before Stripe answered it, so it may have been done.
type noAnswer struct{ err error }

func (e *noAnswer) Error() string { return e.err.Error() }
func (e *noAnswer) Unwrap() error { return e.err }

// unanswered marks err retryable if Stripe does the request at most once and a
// certificate did not stop it.
func unanswered(repeatable bool, err error) error {
	if _, bad := errors.AsType[*tls.CertificateVerificationError](err); bad || !repeatable {
		return err
	}
	return &noAnswer{err}
}

// checkBaseURL allows plain HTTP only to this machine, such as a stripe-mock, since the
// secret key travels in every request.
func checkBaseURL(base string) error {
	u, err := url.Parse(base)
	if err == nil && (u.Scheme == "https" || u.Scheme == "http" && isLoopback(u.Hostname())) {
		return nil
	}
	return fmt.Errorf("billing: BaseURL %q is not https, or http to this machine", base)
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

var errNoAPIKey = errors.New("billing: no API key")

// call is one request to Stripe.
type call struct {
	method, path   string
	form           url.Values
	idempotencyKey string
	// sets is a change that comes out the same however often it is made, such as
	// setting a flag.
	sets bool
}

func (c *Client) do(ctx context.Context, r call, out any) error {
	method, path, form, idempotencyKey := r.method, r.path, r.form, r.idempotencyKey
	if c.APIKey == "" {
		return errNoAPIKey
	}
	base := c.BaseURL
	if base == "" {
		base = "https://api.stripe.com"
	}
	if err := checkBaseURL(base); err != nil {
		return err
	}
	repeatable := method != http.MethodPost || idempotencyKey != "" || r.sets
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
		return unanswered(repeatable, fmt.Errorf("billing: %s %s: %w", method, path, err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return unanswered(repeatable, fmt.Errorf("billing: %s %s: reading response: %w", method, path, err))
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
		e.repeatable = repeatable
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
