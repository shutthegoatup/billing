package billing_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/shutthegoatup/billing"
	"github.com/shutthegoatup/billing/entitlement"
)

// stripeAPI stands in for api.stripe.com in the examples.
func stripeAPI() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"id":"sub_1","customer":"cus_1","status":"active",
			"items":{"data":[{"id":"si_1","quantity":6,"current_period_end":1775001600,"price":{"id":"price_seat"}}]}}`)
	}))
}

func ExampleClient_CreateSubscription() {
	stripe := stripeAPI()
	defer stripe.Close()
	c := &billing.Client{APIKey: "sk_test_…", BaseURL: stripe.URL}

	sub, err := c.CreateSubscription(context.Background(), billing.SubscriptionParams{
		CustomerID:     "cus_1",
		PriceID:        "price_seat",
		Quantity:       6,
		Metadata:       map[string]string{"org": "42"},
		IdempotencyKey: "subscription:42",
	})
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(sub.ID, sub.Status, sub.Quantity, sub.CurrentPeriodEnd.Format(time.DateOnly))
	// Output: sub_1 active 6 2026-04-01
}

func ExampleClient_SetQuantity() {
	stripe := stripeAPI()
	defer stripe.Close()
	c := &billing.Client{APIKey: "sk_test_…", BaseURL: stripe.URL}
	sub := billing.Subscription{ID: "sub_1", ItemID: "si_1", Quantity: 5}

	// The key names the membership that joined, so a retry is the same change, and a later
	// join after a leave is a new one.
	sub, err := c.SetQuantity(context.Background(), sub, billing.QuantityParams{Quantity: 6, Proration: billing.ProrateNextInvoice, IdempotencyKey: "membership:9:joined"})
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(sub.Quantity)
	// Output: 6
}

func ExampleWebhook_Parse() {
	const secret = "whsec_example"
	at := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	body := []byte(`{"id":"evt_1","type":"customer.subscription.updated","created":1772355600,
		"data":{"object":{"id":"sub_1","status":"past_due",
		"items":{"data":[{"id":"si_1","quantity":6,"price":{"id":"price_seat"}}]}}}}`)
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "%d.%s", at.Unix(), body)
	signature := fmt.Sprintf("t=%d,v1=%s", at.Unix(), hex.EncodeToString(mac.Sum(nil)))

	hook := billing.Webhook{Secrets: []string{secret}, Now: func() time.Time { return at }}
	e, err := hook.Parse(body, signature)
	if err != nil {
		fmt.Println(err)
		return
	}
	sub, err := e.Subscription()
	if err != nil {
		fmt.Println(err)
		return
	}
	st := sub.Standing()
	fmt.Println(e.Type, sub.ID, st.Stage, st.Allows(entitlement.Write))
	// Output: customer.subscription.updated sub_1 past_due true
}

func ExampleClient_AllInvoices() {
	stripe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("starting_after") == "" {
			_, _ = io.WriteString(w, `{"has_more":true,"data":[{"id":"in_2","total":3000,"currency":"gbp"}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"has_more":false,"data":[{"id":"in_1","total":2500,"currency":"gbp"}]}`)
	}))
	defer stripe.Close()
	c := &billing.Client{APIKey: "sk_test_…", BaseURL: stripe.URL}

	for inv, err := range c.AllInvoices(context.Background(), "sub_1") {
		if err != nil {
			fmt.Println(err)
			return
		}
		fmt.Println(inv.ID, inv.Amount, inv.Currency)
	}
	// Output:
	// in_2 3000 GBP
	// in_1 2500 GBP
}

func ExampleClient_Refresh() {
	stripe := stripeAPI()
	defer stripe.Close()
	c := &billing.Client{APIKey: "sk_test_…", BaseURL: stripe.URL}

	// e is an event from Webhook.Parse. Its snapshot says past_due, but by the time it
	// arrives the customer has paid: Refresh stores what Stripe has now.
	e := billing.Event{ID: "evt_1", Type: "customer.subscription.updated",
		Object: []byte(`{"id":"sub_1","status":"past_due"}`)}
	sub, err := c.Refresh(context.Background(), e)
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(sub.ID, sub.Status)
	// Output: sub_1 active
}

// A webhook handler that queues its work verifies the event first, while its signature is
// fresh, and queues only the subscription's id.
func ExampleEvent_SubscriptionID() {
	e := billing.Event{ID: "evt_1", Type: "customer.subscription.updated",
		Object: []byte(`{"id":"sub_1","status":"past_due"}`)}

	id, err := e.SubscriptionID()
	if err != nil {
		fmt.Println(err)
		return
	}
	// For example, with drover:
	//	c.Send(ctx, "stripe", RefreshSubscription{ID: id}, drover.UniqueWhileQueued("stripe-sub:"+id))
	fmt.Println(id)
	// Output: sub_1
}

func ExampleRetryable() {
	stripe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer stripe.Close()
	c := &billing.Client{APIKey: "sk_test_…", BaseURL: stripe.URL}

	_, err := c.SetQuantity(context.Background(), billing.Subscription{ID: "sub_1", ItemID: "si_1"}, billing.QuantityParams{Quantity: 6, IdempotencyKey: "membership:9:joined"})
	if billing.Retryable(err) {
		// Queue it again with the same key: Stripe makes the change at most once.
		fmt.Println("retry later:", err)
	}
	// Output: retry later: billing: stripe 503: Service Unavailable
}
