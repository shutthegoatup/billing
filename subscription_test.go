package billing

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestStandingGrantsWhileStripeRetries(t *testing.T) {
	grants := map[Status]bool{
		StatusActive: true, StatusTrialing: true, StatusPastDue: true,
		StatusUnpaid: false, StatusIncomplete: false, StatusIncompleteExpired: false,
		StatusCanceled: false, StatusPaused: false, "a status Stripe adds later": false,
	}
	for status, want := range grants {
		st := Subscription{Status: status}.Standing()
		if got := st.Allows(true); got != want {
			t.Errorf("%s: Allows = %v, want %v", status, got, want)
		}
		if st.Stage != string(status) {
			t.Errorf("%s: stage %q", status, st.Stage)
		}
	}
}

func TestDecodeReadsThePeriodFromEitherSideOfBasil(t *testing.T) {
	cases := map[string]string{
		"basil, on the item": `{"id":"sub_1","customer":"cus_1","status":"active","created":1700000000,
			"items":{"data":[{"id":"si_1","quantity":7,"current_period_end":1767225600,"price":{"id":"price_1"}}]}}`,
		"before basil, on the subscription": `{"id":"sub_1","customer":{"id":"cus_1"},"status":"active","created":1700000000,
			"current_period_end":1767225600,"items":{"data":[{"id":"si_1","quantity":7,"price":{"id":"price_1"}}]}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			var raw stripeSubscription
			if err := json.Unmarshal([]byte(body), &raw); err != nil {
				t.Fatal(err)
			}
			s, err := raw.decode()
			if err != nil {
				t.Fatal(err)
			}
			want := time.Unix(1767225600, 0).UTC()
			if s.CurrentPeriodEnd == nil || !s.CurrentPeriodEnd.Equal(want) {
				t.Errorf("CurrentPeriodEnd = %v, want %v", s.CurrentPeriodEnd, want)
			}
			if s.Customer != "cus_1" || s.ItemID != "si_1" || s.PriceID != "price_1" || s.Quantity != 7 {
				t.Errorf("decoded %+v", s)
			}
		})
	}
}

func TestDecodeRefusesASubscriptionWithManyItems(t *testing.T) {
	raw := stripeSubscription{ID: "sub_1"}
	raw.Items.Data = make([]struct {
		ID               string `json:"id"`
		Quantity         int    `json:"quantity"`
		CurrentPeriodEnd int64  `json:"current_period_end"`
		Price            struct {
			ID string `json:"id"`
		} `json:"price"`
	}, 2)
	if _, err := raw.decode(); !errors.Is(err, errItems) {
		t.Errorf("err = %v, want errItems", err)
	}
}

type request struct {
	method, path string
	header       http.Header
	form         url.Values
}

func stripeServer(t *testing.T, status int, reply string) (*Client, *request) {
	t.Helper()
	got := &request{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.method, got.path, got.header = r.Method, r.URL.Path, r.Header.Clone()
		body, _ := io.ReadAll(r.Body)
		got.form, _ = url.ParseQuery(string(body))
		if r.Method == http.MethodGet || r.Method == http.MethodDelete {
			got.form = r.URL.Query()
		}
		w.Header().Set("Request-Id", "req_1")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return &Client{APIKey: "sk_test", BaseURL: srv.URL}, got
}

const oneItem = `{"id":"sub_1","customer":"cus_1","status":"active","metadata":{"org":"42"},
	"items":{"data":[{"id":"si_1","quantity":6,"current_period_end":1767225600,"price":{"id":"price_seat"}}]}}`

func TestCreateSubscription(t *testing.T) {
	c, got := stripeServer(t, 200, oneItem)
	trial := time.Unix(1767225600, 0)
	s, err := c.CreateSubscription(context.Background(), NewSubscription{
		Customer: "cus_1", Price: "price_seat", Quantity: 6, TrialEnd: trial,
		Metadata: map[string]string{"org": "42"}, IdempotencyKey: "sub-ours",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.method != http.MethodPost || got.path != "/v1/subscriptions" {
		t.Errorf("sent %s %s", got.method, got.path)
	}
	for k, v := range map[string]string{
		"customer": "cus_1", "items[0][price]": "price_seat", "items[0][quantity]": "6",
		"trial_end": "1767225600", "metadata[org]": "42",
	} {
		if got.form.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, got.form.Get(k), v)
		}
	}
	if h := got.header; h.Get("Authorization") != "Bearer sk_test" || h.Get("Stripe-Version") != APIVersion ||
		h.Get("Idempotency-Key") != "sub-ours" {
		t.Errorf("headers %v", h)
	}
	if s.ID != "sub_1" || s.Metadata["org"] != "42" {
		t.Errorf("returned %+v", s)
	}
}

func TestSetQuantityNamesTheItem(t *testing.T) {
	c, got := stripeServer(t, 200, oneItem)
	_, err := c.SetQuantity(context.Background(), Subscription{ID: "sub_1", ItemID: "si_1"}, 6, ProrateNextInvoice, "membership-9:joined")
	if err != nil {
		t.Fatal(err)
	}
	if got.path != "/v1/subscriptions/sub_1" || got.form.Get("items[0][id]") != "si_1" ||
		got.form.Get("items[0][quantity]") != "6" || got.form.Get("proration_behavior") != "create_prorations" {
		t.Errorf("sent %s %v", got.path, got.form)
	}
}

func TestQuantityBelowOneIsRefusedBeforeStripeIsAsked(t *testing.T) {
	c := &Client{APIKey: "sk_test", BaseURL: "http://127.0.0.1:0"}
	if _, err := c.SetQuantity(context.Background(), Subscription{}, 0, ProrateNone, ""); err == nil {
		t.Error("SetQuantity(0) succeeded")
	}
	if _, err := c.CreateSubscription(context.Background(), NewSubscription{}); err == nil {
		t.Error("CreateSubscription with no quantity succeeded")
	}
}

func TestCancelAtPeriodEndAndResume(t *testing.T) {
	c, got := stripeServer(t, 200, oneItem)
	if _, err := c.CancelAtPeriodEnd(context.Background(), "sub_1", false); err != nil {
		t.Fatal(err)
	}
	if got.form.Get("cancel_at_period_end") != "true" {
		t.Errorf("cancel sent %v", got.form)
	}
	if _, err := c.CancelAtPeriodEnd(context.Background(), "sub_1", true); err != nil {
		t.Fatal(err)
	}
	if got.form.Get("cancel_at_period_end") != "false" {
		t.Errorf("resume sent %v", got.form)
	}
}

func TestStripeErrors(t *testing.T) {
	c, _ := stripeServer(t, 404, `{"error":{"type":"invalid_request_error","code":"resource_missing","message":"No such subscription"}}`)
	_, err := c.GetSubscription(context.Background(), "sub_gone")
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("err = %v, want *Error", err)
	}
	if e.Code != "resource_missing" || e.RequestID != "req_1" || e.Temporary() || !IsNotFound(err) {
		t.Errorf("error %+v", e)
	}

	c, _ = stripeServer(t, 503, `not json`)
	_, err = c.GetSubscription(context.Background(), "sub_1")
	if !errors.As(err, &e) || !e.Temporary() {
		t.Errorf("a 503 is not temporary: %v", err)
	}
}

func TestInvoices(t *testing.T) {
	c, got := stripeServer(t, 200, `{"has_more":true,"data":[{"id":"in_1","status":"paid","total":2500,
		"currency":"gbp","hosted_invoice_url":"https://h","created":1767225600}]}`)
	inv, more, err := c.Invoices(context.Background(), "sub_1", "in_0", 500)
	if err != nil {
		t.Fatal(err)
	}
	if got.method != http.MethodGet || got.form.Get("limit") != "100" || got.form.Get("starting_after") != "in_0" {
		t.Errorf("sent %s %v", got.method, got.form)
	}
	if !more || len(inv) != 1 || inv[0].Currency != "GBP" || inv[0].Amount != 2500 {
		t.Errorf("returned %+v %v", inv, more)
	}
}

func TestPortalCardOnly(t *testing.T) {
	c, got := stripeServer(t, 200, `{"url":"https://billing.stripe.com/p/session"}`)
	u, err := c.PortalURL(context.Background(), "cus_1", "https://app/billing", true)
	if err != nil {
		t.Fatal(err)
	}
	if u == "" || got.form.Get("flow_data[type]") != "payment_method_update" ||
		got.form.Get("flow_data[after_completion][redirect][return_url]") != "https://app/billing" {
		t.Errorf("sent %v", got.form)
	}
}
