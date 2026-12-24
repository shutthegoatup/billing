package adyen

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type request struct {
	method, path, query string
	header              http.Header
	body                map[string]any
}

// adyenServer answers every request with status and body, and records the last request.
func adyenServer(t *testing.T, status int, body string) (*Client, *request) {
	t.Helper()
	got := &request{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.method, got.path, got.query, got.header = r.Method, r.URL.EscapedPath(), r.URL.RawQuery, r.Header.Clone()
		got.body = nil
		if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
			if err := json.Unmarshal(raw, &got.body); err != nil {
				t.Errorf("request body is not JSON: %s", raw)
			}
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return &Client{APIKey: "key", MerchantAccount: "Acme_ECOM", BaseURL: srv.URL}, got
}

func TestEveryRequestCarriesTheKeyAndNoOther(t *testing.T) {
	c, got := adyenServer(t, 200, `{"storedPaymentMethods":[]}`)
	if _, err := c.StoredPaymentMethods(t.Context(), "org:42"); err != nil {
		t.Fatal(err)
	}
	if got.header.Get("X-API-Key") != "key" || got.header.Get("Authorization") != "" || got.header.Get("Idempotency-Key") != "" {
		t.Errorf("headers = %v", got.header)
	}
}

func TestAClientMustBeConfigured(t *testing.T) {
	cases := map[string]struct {
		c    Client
		want error
	}{
		"no API key":          {Client{MerchantAccount: "m", BaseURL: TestURL}, errNoAPIKey},
		"no merchant account": {Client{APIKey: "k", BaseURL: TestURL}, errNoMerchantAccount},
		"no BaseURL":          {Client{APIKey: "k", MerchantAccount: "m"}, errNoBaseURL},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := tc.c.StoredPaymentMethods(t.Context(), "org:42")
			if !errors.Is(err, tc.want) || Retryable(err) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestPlainHTTPIsOnlyForThisMachine(t *testing.T) {
	for base, ok := range map[string]bool{
		"https://checkout-test.adyen.com/v72": true,
		"http://127.0.0.1:8080":               true,
		"http://localhost":                    true,
		"http://[::1]:1":                      true,
		"http://checkout-test.adyen.com":      false,
		"http://10.0.0.1":                     false,
		"ftp://127.0.0.1":                     false,
		"://":                                 false,
	} {
		if err := checkBaseURL(base); (err == nil) != ok {
			t.Errorf("checkBaseURL(%q) = %v", base, err)
		}
	}
}

func TestTheURLsNameTheVersion(t *testing.T) {
	if TestURL != "https://checkout-test.adyen.com/v72" {
		t.Errorf("TestURL = %s", TestURL)
	}
	if got := LiveURL("1797a841fbb37ca7-AdyenDemo"); got != "https://1797a841fbb37ca7-AdyenDemo-checkout-live.adyenpayments.com/checkout/v72" {
		t.Errorf("LiveURL = %s", got)
	}
}

func TestAnIdempotencyKeyLongerThanAdyenKeepsIsRefused(t *testing.T) {
	c, got := adyenServer(t, 200, `{}`)
	_, err := c.Refund(t.Context(), RefundParams{PSPReference: "psp", Amount: Amount{"GBP", 100}, IdempotencyKey: strings.Repeat("k", 65)})
	if err == nil || got.method != "" {
		t.Errorf("err = %v, sent %v", err, got.method)
	}
	if _, err := c.Refund(t.Context(), RefundParams{PSPReference: "psp", Amount: Amount{"GBP", 100}, IdempotencyKey: strings.Repeat("k", 64)}); err != nil {
		t.Errorf("a 64-byte key: %v", err)
	}
}

func TestAnErrorReadsAdyensBody(t *testing.T) {
	c, _ := adyenServer(t, 422, `{"status":422,"errorCode":"14_030","message":"Return URL is missing.","errorType":"validation","pspReference":"psp1"}`)
	_, err := c.StoredPaymentMethods(t.Context(), "org:42")
	e, ok := errors.AsType[*Error](err)
	if !ok || e.HTTPStatus != 422 || e.Code != "14_030" || e.Type != "validation" || e.PSPReference != "psp1" {
		t.Fatalf("err = %#v", err)
	}
	if e.Error() != "adyen: 422 14_030: Return URL is missing." {
		t.Errorf("Error() = %s", e.Error())
	}
	if (&Error{HTTPStatus: 500}).Error() != "adyen: 500: Internal Server Error" {
		t.Error("an error without a body names its status")
	}
}

func TestADecodeFailureIsNotRetryable(t *testing.T) {
	c, _ := adyenServer(t, 200, `<html>`)
	_, err := c.StoredPaymentMethods(t.Context(), "org:42")
	if err == nil || Retryable(err) || !strings.Contains(err.Error(), "decoding") {
		t.Errorf("err = %v", err)
	}
}

// TestRetryable is every kind of call against every way a call can fail.
func TestRetryable(t *testing.T) {
	type outcome struct {
		name    string
		handler http.HandlerFunc
		// keyed and unkeyed are whether a keyed or repeatable call, and an unkeyed change,
		// may be sent again.
		keyed, unkeyed bool
		ctx            func(context.Context) context.Context
	}
	answer := func(status int, transient string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			if transient != "" {
				w.Header().Set("Transient-Error", transient)
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"status":503,"errorCode":"703"}`)
		}
	}
	hangUp := func(w http.ResponseWriter, _ *http.Request) {
		conn, _, _ := w.(http.Hijacker).Hijack()
		_ = conn.Close()
	}
	slow := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
	}
	cancelled := func(ctx context.Context) context.Context {
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		return ctx
	}
	outcomes := []outcome{
		{name: "transient 503", handler: answer(503, "true"), keyed: true, unkeyed: true},
		{name: "503 marked not transient", handler: answer(503, "false")},
		{name: "500 without the header", handler: answer(500, "")},
		{name: "429 without the header", handler: answer(429, "")},
		{name: "422", handler: answer(422, "")},
		{name: "no answer", handler: hangUp, keyed: true},
		{name: "a client timeout", handler: slow, keyed: true},
		{name: "a cancelled context", handler: slow, keyed: true, ctx: cancelled},
	}
	calls := map[string]struct {
		keyed bool
		do    func(context.Context, *Client) error
	}{
		"list stored methods": {true, func(ctx context.Context, c *Client) error {
			_, err := c.StoredPaymentMethods(ctx, "org:42")
			return err
		}},
		"delete a stored method": {true, func(ctx context.Context, c *Client) error {
			return c.DeleteStoredPaymentMethod(ctx, "org:42", "pm_1")
		}},
		"keyed charge": {true, func(ctx context.Context, c *Client) error {
			_, err := c.Charge(ctx, ChargeParams{ShopperReference: "org:42", StoredPaymentMethodID: "pm_1", Reference: "inv_1", Amount: Amount{"GBP", 100}, ReturnURL: "https://app/r", IdempotencyKey: "charge:inv_1:1"})
			return err
		}},
		"keyed session": {true, func(ctx context.Context, c *Client) error {
			_, err := c.CreateSession(ctx, SessionParams{ShopperReference: "org:42", Reference: "inv_1", Amount: Amount{"GBP", 100}, ReturnURL: "https://app/r", IdempotencyKey: "s:1"})
			return err
		}},
		"unkeyed session": {false, func(ctx context.Context, c *Client) error {
			_, err := c.CreateSession(ctx, SessionParams{ShopperReference: "org:42", Reference: "inv_1", Amount: Amount{"GBP", 100}, ReturnURL: "https://app/r"})
			return err
		}},
	}
	for _, o := range outcomes {
		srv := httptest.NewServer(o.handler)
		for name, call := range calls {
			t.Run(o.name+"/"+name, func(t *testing.T) {
				c := &Client{APIKey: "k", MerchantAccount: "m", BaseURL: srv.URL, HTTPClient: &http.Client{Timeout: 100 * time.Millisecond}}
				ctx := t.Context()
				if o.ctx != nil {
					ctx = o.ctx(ctx)
				}
				err := call.do(ctx, c)
				want := o.unkeyed
				if call.keyed {
					want = o.keyed
				}
				if err == nil || Retryable(err) != want {
					t.Errorf("Retryable(%v) = %v, want %v", err, Retryable(err), want)
				}
			})
		}
		srv.Close()
	}
}

func TestACertificateThatDoesNotVerifyIsNotRetryable(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	c := &Client{APIKey: "k", MerchantAccount: "m", BaseURL: srv.URL}
	_, err := c.StoredPaymentMethods(t.Context(), "org:42")
	if err == nil || Retryable(err) {
		t.Errorf("err = %v", err)
	}
}

func TestRetryableOfOtherErrors(t *testing.T) {
	for _, err := range []error{nil, errors.New("plain"), ErrPending, &Refusal{ResultCode: ResultRefused}} {
		if Retryable(err) {
			t.Errorf("Retryable(%v) = true", err)
		}
	}
}
