package billing

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRequestFailures(t *testing.T) {
	cases := []struct {
		name    string
		handler http.HandlerFunc
		client  func(base string) *Client
		check   func(t *testing.T, err error)
	}{
		{
			name:   "no API key",
			client: func(base string) *Client { return &Client{BaseURL: base} },
			check: func(t *testing.T, err error) {
				if !errors.Is(err, errNoAPIKey) {
					t.Errorf("err = %v", err)
				}
			},
		},
		{
			name:    "a body that is not JSON",
			handler: func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>") },
			check: func(t *testing.T, err error) {
				if _, ok := errors.AsType[*Error](err); err == nil || ok || !strings.Contains(err.Error(), "decoding") {
					t.Errorf("err = %v", err)
				}
			},
		},
		{
			name: "a body larger than any Stripe sends",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"id":"`+strings.Repeat("x", maxResponse)+`"}`)
			},
			check: func(t *testing.T, err error) {
				if err == nil || !strings.Contains(err.Error(), "decoding") {
					t.Errorf("err = %v", err)
				}
			},
		},
		{
			name:    "an error with no body",
			handler: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) },
			check: func(t *testing.T, err error) {
				if e, ok := errors.AsType[*Error](err); !ok || e.HTTPStatus != 502 || !Retryable(err) || e.Error() != "billing: stripe 502: Bad Gateway" {
					t.Errorf("err = %v", err)
				}
			},
		},
		{
			name:    "a rate limit",
			handler: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) },
			check: func(t *testing.T, err error) {
				if _, ok := errors.AsType[*Error](err); !ok || !Retryable(err) {
					t.Errorf("err = %v", err)
				}
			},
		},
		{
			name:    "a card declined",
			handler: stripeError(402, `{"error":{"type":"card_error","code":"card_declined","message":"Your card was declined."}}`),
			check: func(t *testing.T, err error) {
				if e, ok := errors.AsType[*Error](err); !ok || Retryable(err) || e.Code != "card_declined" || e.Type != "card_error" {
					t.Errorf("err = %v", err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := "http://127.0.0.1:1"
			if tc.handler != nil {
				srv := httptest.NewServer(tc.handler)
				t.Cleanup(srv.Close)
				base = srv.URL
			}
			c := &Client{APIKey: "sk_test", BaseURL: base}
			if tc.client != nil {
				c = tc.client(base)
			}
			_, err := c.GetSubscription(t.Context(), "sub_1")
			tc.check(t, err)
		})
	}
}

func stripeError(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func TestAnUnreachableStripeIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	_, err := (&Client{APIKey: "sk_test", BaseURL: srv.URL}).GetSubscription(t.Context(), "sub_1")
	if _, ok := errors.AsType[*Error](err); err == nil || ok || !strings.HasPrefix(err.Error(), "billing: GET /v1/subscriptions/sub_1: ") {
		t.Errorf("err = %v, want a transport error", err)
	}
}

func TestACanceledContextStopsTheRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := (&Client{APIKey: "sk_test", BaseURL: srv.URL}).GetSubscription(ctx, "sub_1")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestIDsAreEscapedInThePath(t *testing.T) {
	c, got := stripeServer(t, 200, oneItem)
	if _, err := c.GetSubscription(t.Context(), "sub_1/../customers"); err != nil {
		t.Fatal(err)
	}
	if got.path != "/v1/subscriptions/sub_1/../customers" || !strings.Contains(got.rawPath, "%2F") {
		t.Errorf("sent path %q (raw %q)", got.path, got.rawPath)
	}
}

func TestAllInvoicesPagesUntilTheLast(t *testing.T) {
	var afters []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		after := r.URL.Query().Get("starting_after")
		afters = append(afters, after)
		switch after {
		case "":
			_, _ = io.WriteString(w, `{"has_more":true,"data":[{"id":"in_3"},{"id":"in_2"}]}`)
		case "in_2":
			_, _ = io.WriteString(w, `{"has_more":false,"data":[{"id":"in_1"}]}`)
		default:
			t.Errorf("asked after %q", after)
		}
	}))
	t.Cleanup(srv.Close)
	c := &Client{APIKey: "sk_test", BaseURL: srv.URL}

	var ids []string
	for inv, err := range c.AllInvoices(t.Context(), "sub_1") {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, inv.ID)
	}
	if fmt.Sprint(ids) != "[in_3 in_2 in_1]" || fmt.Sprint(afters) != "[ in_2]" {
		t.Errorf("ids %v after %q", ids, afters)
	}

	afters = nil
	for range c.AllInvoices(t.Context(), "sub_1") {
		break
	}
	if len(afters) != 1 {
		t.Errorf("stopping early still fetched %d pages", len(afters))
	}
}

func TestAllInvoicesEndsOnAnError(t *testing.T) {
	c, _ := stripeServer(t, 500, `{"error":{"message":"boom"}}`)
	n := 0
	for _, err := range c.AllInvoices(t.Context(), "sub_1") {
		n++
		if err == nil {
			t.Error("no error")
		}
	}
	if n != 1 {
		t.Errorf("yielded %d times", n)
	}
}

func TestRetryable(t *testing.T) {
	answered := func(status int, shouldRetry string) error {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if shouldRetry != "" {
				w.Header().Set("Stripe-Should-Retry", shouldRetry)
			}
			w.WriteHeader(status)
		}))
		defer srv.Close()
		_, err := (&Client{APIKey: "sk_test", BaseURL: srv.URL}).GetSubscription(t.Context(), "sub_1")
		return err
	}
	unreachable := httptest.NewServer(http.NotFoundHandler())
	unreachable.Close()
	_, noAnswer := (&Client{APIKey: "sk_test", BaseURL: unreachable.URL}).GetSubscription(t.Context(), "sub_1")

	// A create sent without an idempotency key may have been done, so it is not repeated.
	unkeyed := func(base string) error {
		_, err := (&Client{APIKey: "sk_test", BaseURL: base}).CreateCustomer(t.Context(), CustomerParams{Name: "x"})
		return err
	}
	keyed := func(base string) error {
		_, err := (&Client{APIKey: "sk_test", BaseURL: base}).CreateCustomer(t.Context(), CustomerParams{Name: "x", IdempotencyKey: "org_1"})
		return err
	}
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }))
	defer failing.Close()
	untrusted := httptest.NewTLSServer(http.NotFoundHandler())
	defer untrusted.Close()

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_, canceled := (&Client{APIKey: "sk_test", BaseURL: unreachable.URL}).GetSubscription(canceledCtx, "sub_1")
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer slow.Close()
	_, timedOut := (&Client{APIKey: "sk_test", BaseURL: slow.URL, HTTPClient: &http.Client{Timeout: 50 * time.Millisecond}}).
		GetSubscription(t.Context(), "sub_1")

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"a request the caller canceled, which may yet have been done", canceled, true},
		{"a request that took longer than the client's timeout", timedOut, true},
		{"a fault on Stripe's side", answered(500, ""), true},
		{"a status just below one", answered(499, ""), false},
		{"a conflict", answered(409, ""), true},
		{"a bad request", answered(400, ""), false},
		{"a bad request Stripe says to retry", answered(400, "true"), true},
		{"a fault Stripe says not to retry", answered(503, "false"), false},
		{"no answer", noAnswer, true},
		{"no answer to a create without a key", unkeyed(unreachable.URL), false},
		{"no answer to a create with a key", keyed(unreachable.URL), true},
		{"a fault on Stripe's side, to a create without a key", unkeyed(failing.URL), false},
		{"a fault on Stripe's side, to a create with a key, which Stripe replays", keyed(failing.URL), false},
		{"a certificate that does not verify", keyed(untrusted.URL), false},
		{"a BaseURL with no scheme", keyed("api.stripe.com"), false},
		{"an answer that is not a subscription", ErrNotOneItem, false},
		{"another error", errors.New("boom"), false},
		{"no error", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Retryable(tc.err); got != tc.want {
				t.Errorf("Retryable(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestErrNotFoundIsOnlyAStripe404(t *testing.T) {
	for _, err := range []error{&Error{HTTPStatus: 500}, errors.New("not found"), nil} {
		if errors.Is(err, ErrNotFound) {
			t.Errorf("errors.Is(%v, ErrNotFound) = true", err)
		}
	}
	if !errors.Is(fmt.Errorf("wrapped: %w", &Error{HTTPStatus: 404}), ErrNotFound) {
		t.Error("a wrapped 404 is not ErrNotFound")
	}
}

func TestAnEmptySubscriptionIDIsRefusedBeforeStripeIsAsked(t *testing.T) {
	c := refusingServer(t)
	ctx := t.Context()
	calls := map[string]func() (Subscription, error){
		"GetSubscription": func() (Subscription, error) { return c.GetSubscription(ctx, "") },
		"SetQuantity": func() (Subscription, error) {
			return c.SetQuantity(ctx, Subscription{ItemID: "si_1"}, QuantityParams{Quantity: 2})
		},
		"CancelSubscription":            func() (Subscription, error) { return c.CancelSubscription(ctx, "") },
		"CancelSubscriptionAtPeriodEnd": func() (Subscription, error) { return c.CancelSubscriptionAtPeriodEnd(ctx, "") },
		"KeepRenewing":                  func() (Subscription, error) { return c.KeepRenewing(ctx, "") },
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			if _, err := call(); err == nil {
				t.Errorf("%s with no id succeeded", name)
			}
		})
	}
}

func TestPlainHTTPIsOnlyForThisMachine(t *testing.T) {
	for _, base := range []string{"http://api.stripe.com", "ftp://127.0.0.1", "://"} {
		_, err := (&Client{APIKey: "sk_test", BaseURL: base}).GetSubscription(t.Context(), "sub_1")
		if err == nil || !strings.Contains(err.Error(), "BaseURL") {
			t.Errorf("BaseURL %q: err = %v, want it refused before the key is sent", base, err)
		}
	}
	for _, host := range []string{"localhost", "[::1]"} {
		if err := checkBaseURL("http://" + host + ":12111"); err != nil {
			t.Errorf("checkBaseURL(http://%s) = %v", host, err)
		}
	}
}
