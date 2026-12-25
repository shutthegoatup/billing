package stripe

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shutthegoatup/billing/entitlement"
)

func TestStandingGrantsWhileStripeRetries(t *testing.T) {
	grants := map[SubscriptionStatus]bool{
		SubscriptionActive: true, SubscriptionTrialing: true, SubscriptionPastDue: true,
		SubscriptionUnpaid: false, SubscriptionIncomplete: false, SubscriptionIncompleteExpired: false,
		SubscriptionCanceled: false, SubscriptionPaused: false, "a status Stripe adds later": false,
	}
	for status, want := range grants {
		t.Run(string(status), func(t *testing.T) {
			st := Subscription{Status: status}.Standing()
			if got := st.Allows(entitlement.Write); got != want {
				t.Errorf("Allows = %v, want %v", got, want)
			}
			if st.Stage != string(status) {
				t.Errorf("stage %q", st.Stage)
			}
		})
	}
}

func TestDecodeReadsThePeriodEndEitherSideOfBasil(t *testing.T) {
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
			if s.CurrentPeriodEnd.IsZero() || !s.CurrentPeriodEnd.Equal(want) {
				t.Errorf("CurrentPeriodEnd = %v, want %v", s.CurrentPeriodEnd, want)
			}
			if s.CustomerID != "cus_1" || s.ItemID != "si_1" || s.PriceID != "price_1" || s.Quantity != 7 {
				t.Errorf("decoded %+v", s)
			}
		})
	}
}

func TestDecodeReadsASubscriptionWithManyItemsButNotItsItem(t *testing.T) {
	raw := stripeSubscription{ID: "sub_1", Status: SubscriptionCanceled}
	raw.Items.Data = make([]struct {
		ID               string `json:"id"`
		Quantity         int    `json:"quantity"`
		CurrentPeriodEnd int64  `json:"current_period_end"`
		Price            struct {
			ID string `json:"id"`
		} `json:"price"`
	}, 2)
	raw.Items.Data[0].ID, raw.Items.Data[0].Quantity, raw.Items.Data[0].CurrentPeriodEnd = "si_seat", 3, 1767225600
	raw.Items.Data[1].ID, raw.Items.Data[1].Quantity = "si_addon", 1
	s, err := raw.decode()
	if err != nil {
		t.Fatal(err)
	}
	if s.Status != SubscriptionCanceled || s.ItemID != "" || s.Quantity != 0 || s.CurrentPeriodEnd.Unix() != 1767225600 {
		t.Errorf("decode = %+v, want canceled, no item, the items' period end", s)
	}
	if _, err := refusingServer(t).SetQuantity(t.Context(), s, QuantityParams{Quantity: 2}); !errors.Is(err, ErrNotOneItem) {
		t.Errorf("SetQuantity = %v, want ErrNotOneItem", err)
	}
}

func TestDecodeReadsASubscriptionWithNoItems(t *testing.T) {
	s, err := stripeSubscription{ID: "sub_1", Status: SubscriptionCanceled, CurrentPeriodEnd: 1767225600}.decode()
	if err != nil || s.Status != SubscriptionCanceled || s.ItemID != "" || s.CurrentPeriodEnd.Unix() != 1767225600 {
		t.Errorf("decode = %+v, %v, want canceled, no item, the subscription's period end", s, err)
	}
}

func TestTrialEndWithoutCard(t *testing.T) {
	c, got := stripeServer(t, 200, oneItem)
	_, err := c.CreateSubscription(t.Context(), SubscriptionParams{CustomerID: "cus_1", PriceID: "price_1", Quantity: 1,
		TrialEnd: time.Unix(1767225600, 0), WithoutCard: TrialEndCancel})
	if err != nil {
		t.Fatal(err)
	}
	if v := got.form.Get("trial_settings[end_behavior][missing_payment_method]"); v != "cancel" {
		t.Errorf("sent missing_payment_method=%q, want cancel", v)
	}
}

type request struct {
	method, path, rawPath string
	header                http.Header
	form                  url.Values
}

func stripeServer(t *testing.T, status int, reply string) (*Client, *request) {
	t.Helper()
	got := &request{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.method, got.path, got.rawPath, got.header = r.Method, r.URL.Path, r.URL.EscapedPath(), r.Header.Clone()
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
	s, err := c.CreateSubscription(t.Context(), SubscriptionParams{
		CustomerID: "cus_1", PriceID: "price_seat", Quantity: 6, TrialEnd: trial,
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
	_, err := c.SetQuantity(t.Context(), Subscription{ID: "sub_1", ItemID: "si_1"}, QuantityParams{Quantity: 6, Proration: ProrateNextInvoice, IdempotencyKey: "membership-9:joined"})
	if err != nil {
		t.Fatal(err)
	}
	if got.path != "/v1/subscriptions/sub_1" || got.form.Get("items[0][id]") != "si_1" ||
		got.form.Get("items[0][quantity]") != "6" || got.form.Get("proration_behavior") != "create_prorations" {
		t.Errorf("sent %s %v", got.path, got.form)
	}
}

// refusingServer is a Stripe that fails the test if it is asked anything.
func refusingServer(t *testing.T) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("Stripe was asked %s %s", r.Method, r.URL.Path)
	}))
	t.Cleanup(srv.Close)
	return &Client{APIKey: "sk_test", BaseURL: srv.URL}
}

func TestSetQuantityToOne(t *testing.T) {
	c, got := stripeServer(t, 200, oneItem)
	if _, err := c.SetQuantity(t.Context(), Subscription{ID: "sub_1", ItemID: "si_1"}, QuantityParams{Quantity: 1, IdempotencyKey: "k"}); err != nil {
		t.Fatal(err)
	}
	if got.form.Get("items[0][quantity]") != "1" {
		t.Errorf("sent %v", got.form)
	}
}

func TestQuantityBelowOneIsRefusedBeforeStripeIsAsked(t *testing.T) {
	c := refusingServer(t)
	if _, err := c.SetQuantity(t.Context(), Subscription{}, QuantityParams{Quantity: 0, Proration: ProrateNone}); err == nil {
		t.Error("SetQuantity(0) succeeded")
	}
	if _, err := c.CreateSubscription(t.Context(), SubscriptionParams{}); err == nil {
		t.Error("CreateSubscription with no quantity succeeded")
	}
}

func TestCancelAtPeriodEndAndKeepRenewing(t *testing.T) {
	c, got := stripeServer(t, 200, oneItem)
	if _, err := c.CancelSubscriptionAtPeriodEnd(t.Context(), "sub_1"); err != nil {
		t.Fatal(err)
	}
	if got.form.Get("cancel_at_period_end") != "true" {
		t.Errorf("cancel sent %v", got.form)
	}
	if _, err := c.KeepRenewing(t.Context(), "sub_1"); err != nil {
		t.Fatal(err)
	}
	if got.form.Get("cancel_at_period_end") != "false" {
		t.Errorf("KeepRenewing sent %v, want cancel_at_period_end=false", got.form)
	}
}

func TestStripeErrors(t *testing.T) {
	c, _ := stripeServer(t, 404, `{"error":{"type":"invalid_request_error","code":"resource_missing","message":"No such subscription"}}`)
	_, err := c.GetSubscription(t.Context(), "sub_gone")
	e, ok := errors.AsType[*Error](err)
	if !ok {
		t.Fatalf("err = %v, want *Error", err)
	}
	if e.Code != "resource_missing" || e.RequestID != "req_1" || Retryable(err) || !errors.Is(err, ErrNotFound) {
		t.Errorf("error %+v", e)
	}

	c, _ = stripeServer(t, 503, `not json`)
	_, err = c.GetSubscription(t.Context(), "sub_1")
	if _, ok := errors.AsType[*Error](err); !ok || !Retryable(err) {
		t.Errorf("Retryable(%v) = false, want true for a 503", err)
	}
}

func TestInvoices(t *testing.T) {
	c, got := stripeServer(t, 200, `{"has_more":true,"data":[{"id":"in_1","status":"paid","total":2500,
		"currency":"gbp","hosted_invoice_url":"https://h","created":1767225600}]}`)
	inv, more, err := c.Invoices(t.Context(), InvoiceParams{SubscriptionID: "sub_1", After: "in_0", Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	if got.method != http.MethodGet || got.form.Get("limit") != "100" || got.form.Get("starting_after") != "in_0" {
		t.Errorf("sent %s %v", got.method, got.form)
	}
	if !more || len(inv) != 1 || inv[0].Currency != "GBP" || inv[0].Amount != 2500 ||
		!inv[0].PeriodStart.IsZero() || !inv[0].PeriodEnd.IsZero() {
		t.Errorf("returned %+v %v", inv, more)
	}
}

func TestInvoicesNeedASubscriptionOrACustomer(t *testing.T) {
	if _, _, err := refusingServer(t).Invoices(t.Context(), InvoiceParams{Status: InvoiceOpen}); err == nil {
		t.Error("listed invoices with no subscription or customer, which Stripe answers with every customer's")
	}
}

func TestInvoicesOfACustomerByStatus(t *testing.T) {
	c, got := stripeServer(t, 200, `{"data":[{"id":"in_1","status":"open","due_date":1767225600,
		"status_transitions":{"finalized_at":1764547200}}]}`)
	inv, _, err := c.Invoices(t.Context(), InvoiceParams{CustomerID: "cus_1", Status: InvoiceOpen})
	if err != nil {
		t.Fatal(err)
	}
	if got.form.Get("customer") != "cus_1" || got.form.Get("status") != "open" || got.form.Has("subscription") {
		t.Errorf("sent %v", got.form)
	}
	if len(inv) != 1 || !inv[0].Due.Equal(time.Unix(1767225600, 0)) {
		t.Errorf("returned %+v: an invoice's due date is when it is owed", inv)
	}
}

func TestLive(t *testing.T) {
	live := map[SubscriptionStatus]bool{
		SubscriptionActive: true, SubscriptionTrialing: true, SubscriptionPastDue: true,
		SubscriptionUnpaid: true, SubscriptionIncomplete: true, SubscriptionIncompleteExpired: false,
		SubscriptionCanceled: false, SubscriptionPaused: false, "a status Stripe adds later": false,
	}
	for status, want := range live {
		if got := (Subscription{Status: status}).Live(); got != want {
			t.Errorf("%s: Live = %v, want %v", status, got, want)
		}
	}
}

func TestInvoicesWithNoLimitLeaveItToStripe(t *testing.T) {
	c, got := stripeServer(t, 200, `{"data":[]}`)
	if _, _, err := c.Invoices(t.Context(), InvoiceParams{SubscriptionID: "sub_1"}); err != nil {
		t.Fatal(err)
	}
	if _, sent := got.form["limit"]; sent {
		t.Errorf("sent limit=%q", got.form.Get("limit"))
	}
}

func TestPortalCardOnly(t *testing.T) {
	c, got := stripeServer(t, 200, `{"url":"https://billing.stripe.com/p/session"}`)
	u, err := c.CreatePortalSession(t.Context(), PortalParams{CustomerID: "cus_1", ReturnURL: "https://app/billing", CardOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if u == "" || got.form.Get("flow_data[type]") != "payment_method_update" ||
		got.form.Get("flow_data[after_completion][redirect][return_url]") != "https://app/billing" {
		t.Errorf("sent %v", got.form)
	}
}

// testdata/subscription.json is stripe-mock's subscription, generated from Stripe's OpenAPI
// spec, with every field the current API sends.
func TestDecodeAWholeSubscription(t *testing.T) {
	body, err := os.ReadFile("testdata/subscription.json")
	if err != nil {
		t.Fatal(err)
	}
	var raw stripeSubscription
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	s, err := raw.decode()
	if err != nil {
		t.Fatal(err)
	}
	if s.ID == "" || s.CustomerID == "" || s.ItemID == "" || s.PriceID == "" || s.Status == "" ||
		s.CurrentPeriodEnd.IsZero() || s.Created.IsZero() || s.CollectionPause != PauseMarkUncollectible {
		t.Errorf("decoded %+v", s)
	}
}

func FuzzDecode(f *testing.F) {
	body, err := os.ReadFile("testdata/subscription.json")
	if err != nil {
		f.Fatal(err)
	}
	f.Add(body)
	f.Add([]byte(oneItem))
	f.Fuzz(func(t *testing.T, body []byte) {
		var raw stripeSubscription
		if json.Unmarshal(body, &raw) != nil {
			return
		}
		s, err := raw.decode()
		if err != nil {
			return
		}
		if s.ID != raw.ID || s.Status != raw.Status {
			t.Errorf("decode(%s) = %+v, lost its id or status", body, s)
		}
		if one := len(raw.Items.Data) == 1; one && s.ItemID != raw.Items.Data[0].ID || !one && s.ItemID != "" {
			t.Errorf("decode(%s) item %q, from %d items", body, s.ItemID, len(raw.Items.Data))
		}
		if paused := raw.PauseCollection != nil; !paused && s.CollectionPause != "" || paused && s.CollectionPause != raw.PauseCollection.Behavior {
			t.Errorf("decode(%s) pause %q", body, s.CollectionPause)
		}
		_ = s.Standing()
	})
}

func TestDecodeReadsThePause(t *testing.T) {
	cases := map[string]struct {
		pause    string
		behavior PauseBehavior
		resumes  time.Time
	}{
		"collecting":           {`null`, "", time.Time{}},
		"paused until resumed": {`{"behavior":"void","resumes_at":null}`, PauseVoid, time.Time{}},
		"paused until a time":  {`{"behavior":"keep_as_draft","resumes_at":1767225600}`, PauseKeepAsDraft, time.Unix(1767225600, 0).UTC()},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var raw stripeSubscription
			if err := json.Unmarshal([]byte(`{"id":"sub_1","status":"past_due","pause_collection":`+tc.pause+`}`), &raw); err != nil {
				t.Fatal(err)
			}
			s, err := raw.decode()
			if err != nil || s.CollectionPause != tc.behavior || !s.CollectionResumesAt.Equal(tc.resumes) || s.Status != SubscriptionPastDue {
				t.Errorf("decode = %+v, %v", s, err)
			}
		})
	}
}

func TestSetCollectionPaused(t *testing.T) {
	c, got := stripeServer(t, 200, oneItem)
	if _, err := c.SetCollectionPaused(t.Context(), "sub_1", CollectionParams{Paused: true, IdempotencyKey: "collection:sub_1:paused:1"}); err != nil {
		t.Fatal(err)
	}
	if got.method != http.MethodPost || got.path != "/v1/subscriptions/sub_1" ||
		got.form.Get("pause_collection[behavior]") != "void" || len(got.form) != 1 ||
		got.header.Get("Idempotency-Key") != "collection:sub_1:paused:1" {
		t.Errorf("pausing sent %s %s %v %v", got.method, got.path, got.form, got.header)
	}

	if _, err := c.SetCollectionPaused(t.Context(), "sub_1", CollectionParams{IdempotencyKey: "collection:sub_1:resumed:1"}); err != nil {
		t.Fatal(err)
	}
	if !got.form.Has("pause_collection") || got.form.Get("pause_collection") != "" || len(got.form) != 1 ||
		got.header.Get("Idempotency-Key") != "collection:sub_1:resumed:1" {
		t.Errorf("resuming sent %v %v, want pause_collection unset", got.form, got.header)
	}

	if _, err := c.SetCollectionPaused(t.Context(), "sub_1", CollectionParams{Paused: true}); err != nil {
		t.Fatal(err)
	}
	if got.header.Get("Idempotency-Key") != "" {
		t.Errorf("sent an idempotency key nobody gave: %v", got.header)
	}
	if _, err := refusingServer(t).SetCollectionPaused(t.Context(), "", CollectionParams{Paused: true}); err == nil {
		t.Error("SetCollectionPaused with no subscription succeeded")
	}
}

// Pausing only sets a field, so a pause that got no answer may be sent again without a key.
func TestAnUnansweredPauseIsRetryable(t *testing.T) {
	c, _ := stripeServer(t, http.StatusServiceUnavailable, `{}`)
	_, err := c.SetCollectionPaused(t.Context(), "sub_1", CollectionParams{Paused: true})
	if !Retryable(err) {
		t.Errorf("Retryable(%v) = false", err)
	}
}

func TestCreateCustomer(t *testing.T) {
	c, got := stripeServer(t, 200, `{"id":"cus_1"}`)
	id, err := c.CreateCustomer(t.Context(), CustomerParams{
		Name: "Studio", Email: "owner@example.com", Metadata: map[string]string{"org": "42"}, IdempotencyKey: "org:42",
	})
	if err != nil || id != "cus_1" {
		t.Fatalf("CreateCustomer = %q, %v", id, err)
	}
	if got.path != "/v1/customers" || got.form.Get("name") != "Studio" || got.form.Get("email") != "owner@example.com" ||
		got.form.Get("metadata[org]") != "42" || got.header.Get("Idempotency-Key") != "org:42" {
		t.Errorf("sent %s %v %v", got.path, got.form, got.header)
	}

	c, got = stripeServer(t, 200, `{"id":"cus_2"}`)
	if _, err := c.CreateCustomer(t.Context(), CustomerParams{Name: "No email"}); err != nil {
		t.Fatal(err)
	}
	if got.form.Has("email") || got.header.Get("Idempotency-Key") != "" {
		t.Errorf("sent %v %v", got.form, got.header)
	}

	c, _ = stripeServer(t, 400, `{"error":{"message":"bad"}}`)
	if _, err := c.CreateCustomer(t.Context(), CustomerParams{Name: "x"}); err == nil {
		t.Error("no error")
	}
}

func TestCancelNow(t *testing.T) {
	c, got := stripeServer(t, 200, strings.Replace(oneItem, `"active"`, `"canceled"`, 1))
	s, err := c.CancelSubscription(t.Context(), "sub_1")
	if err != nil {
		t.Fatal(err)
	}
	if got.method != http.MethodDelete || got.path != "/v1/subscriptions/sub_1" || s.Status != SubscriptionCanceled ||
		s.Standing().Allows(entitlement.Read) {
		t.Errorf("sent %s %s, got %+v", got.method, got.path, s)
	}
}

func TestPortalWithEverything(t *testing.T) {
	c, got := stripeServer(t, 200, `{"url":"https://billing.stripe.com/p/session"}`)
	if _, err := c.CreatePortalSession(t.Context(), PortalParams{CustomerID: "cus_1", ReturnURL: "https://app/billing"}); err != nil {
		t.Fatal(err)
	}
	if got.form.Has("flow_data[type]") || got.form.Get("return_url") != "https://app/billing" {
		t.Errorf("sent %v", got.form)
	}
	c, _ = stripeServer(t, 500, ``)
	if _, err := c.CreatePortalSession(t.Context(), PortalParams{CustomerID: "cus_1", ReturnURL: "https://app/billing"}); err == nil {
		t.Error("no error")
	}
}

func TestErrorMessages(t *testing.T) {
	cases := map[string]*Error{
		"stripe: 402 card_declined: Your card was declined.": {HTTPStatus: 402, Code: "card_declined", Message: "Your card was declined."},
		"stripe: 400: bad request":                           {HTTPStatus: 400, Message: "bad request"},
		"stripe: 404 resource_missing: Not Found":            {HTTPStatus: 404, Code: "resource_missing"},
	}
	for want, e := range cases {
		t.Run(want, func(t *testing.T) {
			if got := e.Error(); got != want {
				t.Errorf("Error() = %q, want %q", got, want)
			}
		})
	}
}

func TestTheZeroProrationIsStripesDefault(t *testing.T) {
	c, got := stripeServer(t, 200, oneItem)
	if _, err := c.SetQuantity(t.Context(), Subscription{ID: "sub_1", ItemID: "si_1"}, QuantityParams{Quantity: 6, IdempotencyKey: "k"}); err != nil {
		t.Fatal(err)
	}
	if _, sent := got.form["proration_behavior"]; sent {
		t.Errorf("sent proration_behavior=%q", got.form.Get("proration_behavior"))
	}
}

func TestMetadataKeysWithBracketsAreRefused(t *testing.T) {
	c := refusingServer(t)
	for _, key := range []string{"org]", "a[b", ""} {
		md := map[string]string{key: "1"}
		if _, err := c.CreateCustomer(t.Context(), CustomerParams{Name: "x", Metadata: md}); err == nil {
			t.Errorf("CreateCustomer with metadata key %q succeeded", key)
		}
		if _, err := c.CreateSubscription(t.Context(), SubscriptionParams{Quantity: 1, Metadata: md}); err == nil {
			t.Errorf("CreateSubscription with metadata key %q succeeded", key)
		}
	}
}
