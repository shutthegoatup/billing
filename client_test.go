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
	// Each kind of call, by whether sending it twice does more than sending it once.
	calls := []struct {
		name       string
		repeatable bool
		call       func(ctx context.Context, c *Client) error
	}{
		{"a read", true, func(ctx context.Context, c *Client) error { _, err := c.GetSubscription(ctx, "sub_1"); return err }},
		{"a cancel", true, func(ctx context.Context, c *Client) error { _, err := c.CancelSubscription(ctx, "sub_1"); return err }},
		{"setting cancel at period end", true, func(ctx context.Context, c *Client) error {
			_, err := c.CancelSubscriptionAtPeriodEnd(ctx, "sub_1")
			return err
		}},
		{"keeping it renewing", true, func(ctx context.Context, c *Client) error { _, err := c.KeepRenewing(ctx, "sub_1"); return err }},
		{"a portal session", true, func(ctx context.Context, c *Client) error {
			_, err := c.CreatePortalSession(ctx, PortalParams{CustomerID: "cus_1", ReturnURL: "https://app"})
			return err
		}},
		{"a keyed create", true, func(ctx context.Context, c *Client) error {
			_, err := c.CreateCustomer(ctx, CustomerParams{Name: "x", IdempotencyKey: "org_1"})
			return err
		}},
		{"a keyed quantity change", true, func(ctx context.Context, c *Client) error {
			_, err := c.SetQuantity(ctx, Subscription{ID: "sub_1", ItemID: "si_1"}, QuantityParams{Quantity: 2, IdempotencyKey: "seats:1"})
			return err
		}},
		{"an unkeyed create", false, func(ctx context.Context, c *Client) error {
			_, err := c.CreateCustomer(ctx, CustomerParams{Name: "x"})
			return err
		}},
		{"an unkeyed quantity change", false, func(ctx context.Context, c *Client) error {
			_, err := c.SetQuantity(ctx, Subscription{ID: "sub_1", ItemID: "si_1"}, QuantityParams{Quantity: 2})
			return err
		}},
	}

	answering := func(status int, shouldRetry string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if shouldRetry != "" {
				w.Header().Set("Stripe-Should-Retry", shouldRetry)
			}
			w.WriteHeader(status)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	unreachable := httptest.NewServer(http.NotFoundHandler())
	unreachable.Close()
	untrusted := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(untrusted.Close)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
	}))
	t.Cleanup(slow.Close)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	// Each outcome, and whether it is retryable for a call that is repeatable and one that is not.
	outcomes := []struct {
		name               string
		base               string
		ctx                context.Context
		timeout            time.Duration
		repeatable, unsafe bool
	}{
		{"Stripe says to retry", answering(400, "true"), t.Context(), 0, true, true},
		{"Stripe says not to", answering(503, "false"), t.Context(), 0, false, false},
		{"a conflict", answering(409, ""), t.Context(), 0, true, true},
		{"a rate limit", answering(429, ""), t.Context(), 0, true, true},
		{"a bad request", answering(400, ""), t.Context(), 0, false, false},
		{"a status just below a fault", answering(499, ""), t.Context(), 0, false, false},
		{"a fault on Stripe's side", answering(500, ""), t.Context(), 0, true, false},
		{"no answer", unreachable.URL, t.Context(), 0, true, false},
		{"longer than the client's timeout", slow.URL, t.Context(), 50 * time.Millisecond, true, false},
		{"a context that ended", unreachable.URL, canceled, 0, true, false},
		{"a certificate that does not verify", untrusted.URL, t.Context(), 0, false, false},
	}
	for _, o := range outcomes {
		for _, k := range calls {
			t.Run(o.name+"/"+k.name, func(t *testing.T) {
				c := &Client{APIKey: "sk_test", BaseURL: o.base}
				if o.timeout > 0 {
					c.HTTPClient = &http.Client{Timeout: o.timeout}
				}
				err := k.call(o.ctx, c)
				want := o.unsafe
				if k.repeatable {
					want = o.repeatable
				}
				if got := Retryable(err); got != want {
					t.Errorf("Retryable(%v) = %v, want %v", err, got, want)
				}
			})
		}
	}

	for _, err := range []error{ErrNotOneItem, errors.New("boom"), nil} {
		if Retryable(err) {
			t.Errorf("Retryable(%v) = true", err)
		}
	}
	_, err := (&Client{APIKey: "sk_test", BaseURL: "api.stripe.com"}).GetSubscription(t.Context(), "sub_1")
	if Retryable(err) {
		t.Errorf("Retryable(%v) = true for a BaseURL with no scheme", err)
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
	for _, base := range []string{"http://api.stripe.com", "http://10.0.0.1", "ftp://127.0.0.1", "://"} {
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
