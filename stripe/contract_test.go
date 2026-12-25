package stripe

import (
	"os"
	"testing"
	"time"
)

// stripeMock is a client of stripe-mock (github.com/stripe/stripe-mock), which serves
// Stripe's OpenAPI spec and refuses a request the spec does not allow. It skips the test
// unless STRIPE_MOCK_URL names one.
func stripeMock(t *testing.T) *Client {
	t.Helper()
	base := os.Getenv("STRIPE_MOCK_URL")
	if base == "" {
		t.Skip("STRIPE_MOCK_URL is not set")
	}
	return &Client{APIKey: "sk_test_123", BaseURL: base}
}

func TestEveryRequestIsOneStripeAccepts(t *testing.T) {
	c := stripeMock(t)
	ctx := t.Context()

	customer, err := c.CreateCustomer(ctx, CustomerParams{
		Name: "Studio", Email: "owner@example.com", Metadata: map[string]string{"org": "42"}, IdempotencyKey: "org:42",
	})
	if err != nil || customer == "" {
		t.Fatalf("CreateCustomer: %q %v", customer, err)
	}

	sub, err := c.CreateSubscription(ctx, SubscriptionParams{
		CustomerID: customer, PriceID: "price_1", Quantity: 6, TrialEnd: time.Now().Add(14 * 24 * time.Hour),
		WithoutCard: TrialEndPause,
		Metadata:    map[string]string{"org": "42"}, IdempotencyKey: "subscribe:attempt-42",
	})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}
	if sub.ID == "" || sub.ItemID == "" || sub.PriceID == "" || sub.CurrentPeriodEnd.IsZero() {
		t.Errorf("CreateSubscription decoded %+v", sub)
	}

	steps := map[string]func() error{
		"GetSubscription": func() error { _, err := c.GetSubscription(ctx, sub.ID); return err },
		"Refresh": func() error {
			_, err := c.Refresh(ctx, Event{Type: "customer.subscription.updated", Object: []byte(`{"id":"` + sub.ID + `"}`)})
			return err
		},
		"SetQuantity": func() error {
			_, err := c.SetQuantity(ctx, sub, QuantityParams{Quantity: 7, Proration: ProrateNextInvoice, IdempotencyKey: "membership:9:joined"})
			return err
		},
		"CancelAtPeriodEnd": func() error { _, err := c.CancelSubscriptionAtPeriodEnd(ctx, sub.ID); return err },
		"KeepRenewing":      func() error { _, err := c.KeepRenewing(ctx, sub.ID); return err },
		"Cancel":            func() error { _, err := c.CancelSubscription(ctx, sub.ID); return err },
		"SetCollectionPaused": func() error {
			_, err := c.SetCollectionPaused(ctx, sub.ID, CollectionParams{Paused: true, IdempotencyKey: "collection:paused:1"})
			return err
		},
		"SetCollectionPaused, resuming": func() error {
			_, err := c.SetCollectionPaused(ctx, sub.ID, CollectionParams{IdempotencyKey: "collection:resumed:1"})
			return err
		},
		"CreatePortalSession": func() error {
			_, err := c.CreatePortalSession(ctx, PortalParams{CustomerID: customer, ReturnURL: "https://app.example/billing"})
			return err
		},
		"CreatePortalSession, card only": func() error {
			_, err := c.CreatePortalSession(ctx, PortalParams{CustomerID: customer, ReturnURL: "https://app.example/billing", CardOnly: true})
			return err
		},
		"Invoices": func() error {
			_, _, err := c.Invoices(ctx, InvoiceParams{SubscriptionID: sub.ID, Limit: 10})
			return err
		},
		"Invoices of a customer, by status": func() error {
			_, _, err := c.Invoices(ctx, InvoiceParams{CustomerID: customer, Status: InvoiceOpen})
			return err
		},
		"UnpaidSince": func() error { _, err := c.UnpaidSince(ctx, customer); return err },
		"GetCustomer": func() error { _, err := c.GetCustomer(ctx, customer); return err },
		"MarkPaidOutOfBand": func() error {
			_, err := c.MarkPaidOutOfBand(ctx, PaidOutOfBandParams{InvoiceID: "in_1", IdempotencyKey: "cash:1"})
			return err
		},
	}
	for name, step := range steps {
		t.Run(name, func(t *testing.T) {
			if err := step(); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestAnUnknownProrationIsRefused(t *testing.T) {
	c := stripeMock(t)
	if _, err := c.SetQuantity(t.Context(), Subscription{ID: "sub_1", ItemID: "si_1"}, QuantityParams{Quantity: 1, Proration: "not_a_proration"}); err == nil {
		t.Error("stripe-mock accepted a proration_behavior Stripe does not have")
	}
}
