package stripe

import (
	"errors"
	"net/http"
	"testing"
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
