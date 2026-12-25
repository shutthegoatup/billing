package stripe

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestGetCustomer(t *testing.T) {
	cases := map[string]struct {
		reply  string
		want   Customer
		paying bool
	}{
		"a default card": {
			`{"id":"cus_1","object":"customer","email":"a@example.com","invoice_settings":{"default_payment_method":"pm_1"},"default_source":null}`,
			Customer{ID: "cus_1", Email: "a@example.com", DefaultPaymentMethod: "pm_1"}, true,
		},
		"an expanded default card": {
			`{"id":"cus_1","invoice_settings":{"default_payment_method":{"id":"pm_1","object":"payment_method"}}}`,
			Customer{ID: "cus_1", DefaultPaymentMethod: "pm_1"}, true,
		},
		"only an older source": {
			`{"id":"cus_1","invoice_settings":{"default_payment_method":null},"default_source":"card_1"}`,
			Customer{ID: "cus_1", DefaultPaymentMethod: "card_1"}, true,
		},
		"no card": {
			`{"id":"cus_1","invoice_settings":{"default_payment_method":null},"default_source":null}`,
			Customer{ID: "cus_1"}, false,
		},
		"deleted": {
			`{"id":"cus_1","object":"customer","deleted":true}`,
			Customer{ID: "cus_1", Deleted: true}, false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c, got := stripeServer(t, http.StatusOK, tc.reply)
			cus, err := c.GetCustomer(t.Context(), "cus/1")
			if err != nil {
				t.Fatal(err)
			}
			if got.method != http.MethodGet || got.rawPath != "/v1/customers/cus%2F1" {
				t.Errorf("asked %s %s", got.method, got.rawPath)
			}
			if cus != tc.want {
				t.Errorf("GetCustomer = %+v, want %+v", cus, tc.want)
			}
			if cus.HasPaymentMethod() != tc.paying {
				t.Errorf("HasPaymentMethod = %v, want %v", cus.HasPaymentMethod(), tc.paying)
			}
		})
	}
}

func TestADeletedCustomerHasNoPaymentMethodWhateverItKept(t *testing.T) {
	if (Customer{DefaultPaymentMethod: "pm_1", Deleted: true}).HasPaymentMethod() {
		t.Error("a deleted customer can be charged")
	}
}

func TestGetCustomerNeedsAnID(t *testing.T) {
	if _, err := refusingServer(t).GetCustomer(t.Context(), ""); err == nil {
		t.Error("GetCustomer with no id succeeded")
	}
}

func TestGetCustomerReturnsStripesRefusal(t *testing.T) {
	c, _ := stripeServer(t, http.StatusNotFound, `{"error":{"type":"invalid_request_error","code":"resource_missing","message":"No such customer"}}`)
	if _, err := c.GetCustomer(t.Context(), "cus_1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetCustomer = %v, want ErrNotFound", err)
	}
}

func TestCustomerID(t *testing.T) {
	cases := map[string]struct {
		e    Event
		want string
	}{
		"a customer event":     {Event{Type: "customer.updated", Object: []byte(`{"id":"cus_1","object":"customer"}`)}, "cus_1"},
		"a subscription event": {Event{Type: "customer.subscription.updated", Object: []byte(`{"id":"sub_1","object":"subscription","customer":"cus_1"}`)}, "cus_1"},
		"an expanded customer": {Event{Type: "invoice.paid", Object: []byte(`{"id":"in_1","object":"invoice","customer":{"id":"cus_1"}}`)}, "cus_1"},
		"a payment method":     {Event{Type: "payment_method.attached", Object: []byte(`{"id":"pm_1","object":"payment_method","customer":"cus_1"}`)}, "cus_1"},
		"a detached method":    {Event{Type: "payment_method.detached", Object: []byte(`{"id":"pm_1","object":"payment_method","customer":null}`)}, ""},
		"no object":            {Event{Type: "customer.updated", Object: []byte(`"cus_1"`)}, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			id, err := tc.e.CustomerID()
			if id != tc.want || (tc.want == "") != (err != nil) {
				t.Errorf("CustomerID = %q, %v", id, err)
			}
		})
	}
}

func TestRefreshCustomerAsksForTheEventsCustomer(t *testing.T) {
	c, got := stripeServer(t, http.StatusOK, `{"id":"cus_1","invoice_settings":{"default_payment_method":"pm_2"}}`)
	cus, err := c.RefreshCustomer(t.Context(), Event{Type: "customer.updated", Object: []byte(`{"id":"cus_1","object":"customer","invoice_settings":{"default_payment_method":null}}`)})
	if err != nil {
		t.Fatal(err)
	}
	if got.path != "/v1/customers/cus_1" || cus.DefaultPaymentMethod != "pm_2" {
		t.Errorf("asked %s, got %+v: want Stripe's current customer, not the event's", got.path, cus)
	}
	if _, err := refusingServer(t).RefreshCustomer(t.Context(), Event{Type: "customer.updated", Object: []byte(`{}`)}); err == nil {
		t.Error("RefreshCustomer of an event naming no customer succeeded")
	}
}

// invoicesByStatus answers GET /v1/invoices with the pages given for each status, a page
// per starting_after, and records every query asked.
func invoicesByStatus(t *testing.T, pages map[string][]string) (*Client, *[]url.Values) {
	t.Helper()
	var asked []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		asked = append(asked, q)
		status := pages[q.Get("status")]
		page := 0
		if after := q.Get("starting_after"); after != "" {
			page, _ = strconv.Atoi(strings.TrimPrefix(after, q.Get("status")+"_"))
		}
		if page >= len(status) {
			_, _ = io.WriteString(w, `{"data":[]}`)
			return
		}
		more := page+1 < len(status)
		fmt.Fprintf(w, `{"has_more":%v,"data":[%s]}`, more, status[page])
	}))
	t.Cleanup(srv.Close)
	return &Client{APIKey: "sk_test", BaseURL: srv.URL}, &asked
}

func TestUnpaidSinceIsWhenTheOldestInvoiceOwedWasDue(t *testing.T) {
	c, asked := invoicesByStatus(t, map[string][]string{
		"open": {
			`{"id":"open_1","status":"open","status_transitions":{"finalized_at":1767225600}}`,
			`{"id":"open_2","status":"open","due_date":1764547200,"status_transitions":{"finalized_at":1761955200}}`,
		},
	})
	since, err := c.UnpaidSince(t.Context(), "cus_1")
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Unix(1764547200, 0); !since.Equal(want) {
		t.Errorf("UnpaidSince = %v, want %v: an invoice's due date, on a later page, not its finalising", since, want)
	}
	for _, q := range *asked {
		if q.Get("customer") != "cus_1" || q.Get("limit") != "100" || q.Get("status") != "open" {
			t.Errorf("asked %v", q)
		}
	}
	if len(*asked) != 2 {
		t.Errorf("asked %d pages, want both pages of open invoices", len(*asked))
	}
}

// Marking an invoice uncollectible is how a host forgives it, as Kill Bill's write-off.
func TestAnUncollectibleInvoiceIsNotOwed(t *testing.T) {
	c, asked := invoicesByStatus(t, map[string][]string{
		"open":          {`{"id":"open_1","status":"open","status_transitions":{"finalized_at":1769904000}}`},
		"uncollectible": {`{"id":"uncollectible_1","status":"uncollectible","status_transitions":{"finalized_at":1700000000}}`},
	})
	if since, err := c.UnpaidSince(t.Context(), "cus_1"); err != nil || !since.Equal(time.Unix(1769904000, 0)) {
		t.Errorf("UnpaidSince = %v, %v: an older written-off invoice still counted", since, err)
	}
	for _, q := range *asked {
		if q.Get("status") == "uncollectible" {
			t.Errorf("asked for uncollectible invoices: %v", q)
		}
	}
}

func TestACustomerOwingNothingIsUnpaidSinceNever(t *testing.T) {
	c, _ := invoicesByStatus(t, map[string][]string{})
	if since, err := c.UnpaidSince(t.Context(), "cus_1"); err != nil || !since.IsZero() {
		t.Errorf("UnpaidSince = %v, %v, want zero", since, err)
	}
}

func TestUnpaidSinceNeedsACustomerAndReturnsStripesRefusal(t *testing.T) {
	if _, err := refusingServer(t).UnpaidSince(t.Context(), ""); err == nil {
		t.Error("UnpaidSince with no customer succeeded")
	}
	c, _ := stripeServer(t, http.StatusUnauthorized, `{"error":{"type":"invalid_request_error","message":"Invalid API Key"}}`)
	if since, err := c.UnpaidSince(t.Context(), "cus_1"); err == nil || !since.IsZero() {
		t.Errorf("UnpaidSince = %v, %v: a failed read is not owing nothing", since, err)
	}
}

func TestMarkPaidOutOfBand(t *testing.T) {
	c, got := stripeServer(t, http.StatusOK, `{"id":"in_1","status":"paid","total":2500,"currency":"gbp"}`)
	inv, err := c.MarkPaidOutOfBand(t.Context(), PaidOutOfBandParams{InvoiceID: "in/1", IdempotencyKey: "cash:7"})
	if err != nil {
		t.Fatal(err)
	}
	if got.method != http.MethodPost || got.rawPath != "/v1/invoices/in%2F1/pay" || got.form.Get("paid_out_of_band") != "true" {
		t.Errorf("sent %s %s %v", got.method, got.rawPath, got.form)
	}
	if got.header.Get("Idempotency-Key") != "cash:7" {
		t.Errorf("Idempotency-Key %q", got.header.Get("Idempotency-Key"))
	}
	if inv.Status != InvoicePaid || inv.Currency != "GBP" {
		t.Errorf("returned %+v", inv)
	}
	if _, err := refusingServer(t).MarkPaidOutOfBand(t.Context(), PaidOutOfBandParams{}); err == nil {
		t.Error("MarkPaidOutOfBand with no invoice succeeded")
	}
}

func TestMarkPaidOutOfBandReturnsStripesRefusal(t *testing.T) {
	c, _ := stripeServer(t, http.StatusBadRequest, `{"error":{"type":"invalid_request_error","code":"invoice_already_paid","message":"Invoice is already paid"}}`)
	_, err := c.MarkPaidOutOfBand(t.Context(), PaidOutOfBandParams{InvoiceID: "in_1", IdempotencyKey: "cash:7"})
	if e, ok := errors.AsType[*Error](err); !ok || e.Code != "invoice_already_paid" {
		t.Errorf("MarkPaidOutOfBand = %v, want Stripe's refusal", err)
	}
}
