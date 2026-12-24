package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/shutthegoatup/billing/entitlement"
)

// SubscriptionStatus is a Stripe subscription's status. Stripe moves it, as
// https://docs.stripe.com/billing/subscriptions/overview#subscription-statuses describes,
// and [Subscription.Standing] says what each allows.
type SubscriptionStatus string

// The statuses a subscription can have.
const (
	SubscriptionTrialing          SubscriptionStatus = "trialing"
	SubscriptionActive            SubscriptionStatus = "active"
	SubscriptionPastDue           SubscriptionStatus = "past_due"
	SubscriptionUnpaid            SubscriptionStatus = "unpaid"
	SubscriptionIncomplete        SubscriptionStatus = "incomplete"
	SubscriptionIncompleteExpired SubscriptionStatus = "incomplete_expired"
	SubscriptionCanceled          SubscriptionStatus = "canceled"
	SubscriptionPaused            SubscriptionStatus = "paused"
)

// Subscription is a Stripe subscription with one item, the only shape this package
// creates: one price, bought in some quantity.
type Subscription struct {
	ID         string
	CustomerID string
	Status     SubscriptionStatus
	ItemID     string
	PriceID    string
	Quantity   int
	// CurrentPeriodEnd and TrialEnd are zero when Stripe sends none.
	CurrentPeriodEnd  time.Time
	TrialEnd          time.Time
	CancelAtPeriodEnd bool
	Metadata          map[string]string
	Created           time.Time
}

// Standing returns what the subscription's status blocks, named by the status. A trial and a
// paid-up subscription block nothing, and nor does one whose renewal failed (past_due)
// while Stripe retries the payment: the retry schedule is the grace period. Configure
// Stripe to cancel the subscription or mark it unpaid when the retries run out, or
// past_due lasts for ever. Every other status, including one whose first payment never
// cleared, blocks the plan.
func (s Subscription) Standing() entitlement.Standing {
	switch s.Status {
	case SubscriptionActive, SubscriptionTrialing, SubscriptionPastDue:
		return entitlement.Standing{Stage: string(s.Status)}
	default:
		return entitlement.Standing{Stage: string(s.Status), Block: entitlement.BlockPlan}
	}
}

type stripeSubscription struct {
	ID                string             `json:"id"`
	Customer          json.RawMessage    `json:"customer"`
	Status            SubscriptionStatus `json:"status"`
	CurrentPeriodEnd  int64              `json:"current_period_end"`
	TrialEnd          int64              `json:"trial_end"`
	CancelAtPeriodEnd bool               `json:"cancel_at_period_end"`
	Metadata          map[string]string  `json:"metadata"`
	Created           int64              `json:"created"`
	Items             struct {
		Data []struct {
			ID               string `json:"id"`
			Quantity         int    `json:"quantity"`
			CurrentPeriodEnd int64  `json:"current_period_end"`
			Price            struct {
				ID string `json:"id"`
			} `json:"price"`
		} `json:"data"`
	} `json:"items"`
}

// ErrNotOneItem is a subscription with more or fewer than one item, such as one given a
// second price in Stripe's dashboard. Retrying will not help.
var ErrNotOneItem = errors.New("billing: subscription does not have exactly one item")

func (raw stripeSubscription) decode() (Subscription, error) {
	if len(raw.Items.Data) != 1 {
		return Subscription{}, fmt.Errorf("%w: %s has %d", ErrNotOneItem, raw.ID, len(raw.Items.Data))
	}
	item := raw.Items.Data[0]
	s := Subscription{
		ID:                raw.ID,
		CustomerID:        objectID(raw.Customer),
		Status:            raw.Status,
		ItemID:            item.ID,
		PriceID:           item.Price.ID,
		Quantity:          item.Quantity,
		CancelAtPeriodEnd: raw.CancelAtPeriodEnd,
		Metadata:          raw.Metadata,
		Created:           unixTime(raw.Created),
	}
	// Since 2025-03-31.basil the period is on the item; before, on the subscription.
	periodEnd := item.CurrentPeriodEnd
	if periodEnd == 0 {
		periodEnd = raw.CurrentPeriodEnd
	}
	s.CurrentPeriodEnd = unixTime(periodEnd)
	s.TrialEnd = unixTime(raw.TrialEnd)
	return s, nil
}

// objectID is the id of a field Stripe sends as an id, or as the object when expanded.
func objectID(raw json.RawMessage) string {
	var id string
	if json.Unmarshal(raw, &id) == nil {
		return id
	}
	var obj struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &obj)
	return obj.ID
}

func unixTime(sec int64) time.Time {
	if sec == 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0).UTC()
}

// SubscriptionParams is what [Client.CreateSubscription] asks Stripe for.
type SubscriptionParams struct {
	CustomerID string
	PriceID    string
	Quantity   int
	// TrialEnd, when set, starts the subscription trialing until then.
	TrialEnd time.Time
	// Metadata should name the host's own subscription and tenant, so a webhook can be
	// matched to them.
	Metadata map[string]string
	// IdempotencyKey should be the host's own subscription id, so a retry within a day
	// returns the first attempt's answer, not a second subscription. See [Client] for what
	// it cannot do.
	IdempotencyKey string
}

// CreateSubscription starts a subscription to one price.
func (c *Client) CreateSubscription(ctx context.Context, p SubscriptionParams) (Subscription, error) {
	if p.Quantity < 1 {
		return Subscription{}, fmt.Errorf("billing: quantity %d is less than 1", p.Quantity)
	}
	form := url.Values{
		"customer":           {p.CustomerID},
		"items[0][price]":    {p.PriceID},
		"items[0][quantity]": {strconv.Itoa(p.Quantity)},
	}
	if !p.TrialEnd.IsZero() {
		form.Set("trial_end", strconv.FormatInt(p.TrialEnd.Unix(), 10))
	}
	if err := setMetadata(form, p.Metadata); err != nil {
		return Subscription{}, err
	}
	return c.decodeSubscription(ctx, http.MethodPost, "/v1/subscriptions", form, p.IdempotencyKey)
}

// GetSubscription returns the subscription as Stripe has it now.
func (c *Client) GetSubscription(ctx context.Context, id string) (Subscription, error) {
	return c.subscription(ctx, http.MethodGet, id, nil, "")
}

// Proration is how Stripe charges for a change part-way through a period. The zero value
// leaves it to Stripe's default, [ProrateNextInvoice].
type Proration string

const (
	// ProrateNextInvoice adds the difference to the next invoice.
	ProrateNextInvoice Proration = "create_prorations"
	// ProrateNow invoices the difference straight away.
	ProrateNow Proration = "always_invoice"
	// ProrateNone charges the new quantity from the next period.
	ProrateNone Proration = "none"
)

// QuantityParams is what [Client.SetQuantity] asks Stripe for.
type QuantityParams struct {
	Quantity  int
	Proration Proration
	// IdempotencyKey should name the event that changed the quantity, such as a
	// membership's id and whether it joined or left. A key built from the new quantity is
	// reused when a seat is added, removed and added again, and Stripe answers the third
	// with the first's reply.
	IdempotencyKey string
}

// SetQuantity changes how many of its price s is charged for, such as when a seat is added.
func (c *Client) SetQuantity(ctx context.Context, s Subscription, p QuantityParams) (Subscription, error) {
	if p.Quantity < 1 {
		return Subscription{}, fmt.Errorf("billing: quantity %d is less than 1", p.Quantity)
	}
	form := url.Values{
		"items[0][id]":       {s.ItemID},
		"items[0][quantity]": {strconv.Itoa(p.Quantity)},
	}
	if p.Proration != "" {
		form.Set("proration_behavior", string(p.Proration))
	}
	return c.subscription(ctx, http.MethodPost, s.ID, form, p.IdempotencyKey)
}

// CancelSubscription ends the subscription now.
func (c *Client) CancelSubscription(ctx context.Context, id string) (Subscription, error) {
	return c.subscription(ctx, http.MethodDelete, id, nil, "")
}

// CancelSubscriptionAtPeriodEnd ends the subscription when its paid period runs out.
func (c *Client) CancelSubscriptionAtPeriodEnd(ctx context.Context, id string) (Subscription, error) {
	return c.setCancelAtPeriodEnd(ctx, id, true)
}

// KeepRenewing takes back a [Client.CancelSubscriptionAtPeriodEnd] whose period has not yet
// run out.
func (c *Client) KeepRenewing(ctx context.Context, id string) (Subscription, error) {
	return c.setCancelAtPeriodEnd(ctx, id, false)
}

func (c *Client) setCancelAtPeriodEnd(ctx context.Context, id string, cancel bool) (Subscription, error) {
	form := url.Values{"cancel_at_period_end": {strconv.FormatBool(cancel)}}
	return c.subscription(ctx, http.MethodPost, id, form, "")
}

// subscription calls one subscription's endpoint. An empty id would name the collection,
// where a GET lists subscriptions and a POST creates one.
func (c *Client) subscription(ctx context.Context, method, id string, form url.Values, idempotencyKey string) (Subscription, error) {
	if id == "" {
		return Subscription{}, errors.New("billing: no subscription id")
	}
	return c.decodeSubscription(ctx, method, "/v1/subscriptions/"+url.PathEscape(id), form, idempotencyKey)
}

func (c *Client) decodeSubscription(ctx context.Context, method, path string, form url.Values, idempotencyKey string) (Subscription, error) {
	var raw stripeSubscription
	if err := c.do(ctx, method, path, form, idempotencyKey, &raw); err != nil {
		return Subscription{}, err
	}
	return raw.decode()
}
