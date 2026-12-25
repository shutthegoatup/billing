package stripe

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
// and [Subscription.Live] says whether each is a plan still in force.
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

// Subscription is a Stripe subscription. This package creates one with a single item, one
// price bought in some quantity. One given more items in Stripe's dashboard still reads,
// with ItemID, PriceID and Quantity zero, and [Client.SetQuantity] refuses it.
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
	// CollectionPause is what Stripe does with invoices while collection is paused, and
	// empty while it collects. [Client.SetCollectionPaused] pauses with [PauseVoid]; a pause
	// made another way, such as in Stripe's dashboard, may still accrue or forgive.
	CollectionPause PauseBehavior
	// CollectionResumesAt is when a paused collection resumes by itself, and zero if it
	// waits to be resumed.
	CollectionResumesAt time.Time
	Metadata            map[string]string
	Created             time.Time
}

// PauseBehavior is what Stripe does with the invoices a subscription raises while its
// collection is paused. Pausing collection leaves the subscription's status as it was.
type PauseBehavior string

const (
	// PauseVoid voids them, so nothing accrues for the paused period.
	PauseVoid PauseBehavior = "void"
	// PauseKeepAsDraft keeps them as drafts, to be finalised once collection resumes.
	PauseKeepAsDraft PauseBehavior = "keep_as_draft"
	// PauseMarkUncollectible marks them uncollectible, which [Client.UnpaidSince] does not
	// count as owed.
	PauseMarkUncollectible PauseBehavior = "mark_uncollectible"
)

// Live reports whether the subscription is a contract still in force, paid up or not: a
// trial, or a subscription that is active, past due, unpaid or whose first payment has not
// cleared yet. One canceled, paused or whose first payment expired is not. Whether a live
// subscription's tenant is behind on paying is a separate question, which
// [Client.UnpaidSince] and the host's [entitlement.Policy] answer.
func (s Subscription) Live() bool {
	switch s.Status {
	case SubscriptionTrialing, SubscriptionActive, SubscriptionPastDue, SubscriptionUnpaid, SubscriptionIncomplete:
		return true
	default:
		return false
	}
}

// Standing returns what the subscription's status blocks, named by the status. A trial and a
// paid-up subscription block nothing, and nor does one whose renewal failed (past_due)
// while Stripe retries the payment: the retry schedule is the grace period. Configure
// Stripe to cancel the subscription or mark it unpaid when the retries run out, or
// past_due lasts for ever. Every other status, including one whose first payment never
// cleared, blocks the plan.
//
// Deprecated: a subscription's status is how Stripe's collection is going, not what the
// tenant may do, and taking one for the other cuts a customer off on Stripe's retry
// schedule rather than the host's terms for it. Use [Subscription.Live] for whether there
// is a plan, and an [entitlement.Policy] measured from [Client.UnpaidSince] for what being
// behind on paying blocks.
func (s Subscription) Standing() entitlement.Standing {
	switch s.Status {
	case SubscriptionActive, SubscriptionTrialing, SubscriptionPastDue:
		return entitlement.Standing{Stage: string(s.Status)}
	default:
		return entitlement.Standing{Stage: string(s.Status), Block: entitlement.BlockEntitlement}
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
	PauseCollection   *struct {
		Behavior  PauseBehavior `json:"behavior"`
		ResumesAt int64         `json:"resumes_at"`
	} `json:"pause_collection"`
	Items struct {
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

// ErrNotOneItem is [Client.SetQuantity] given a subscription with more or fewer than one
// item, such as one given a second price in Stripe's dashboard. Retrying will not help.
var ErrNotOneItem = errors.New("stripe: subscription does not have exactly one item")

// decode reads a subscription whatever its items, so that its status is always stored:
// one that failed to read would keep the access it had.
func (raw stripeSubscription) decode() (Subscription, error) {
	if raw.ID == "" {
		return Subscription{}, errors.New("stripe: subscription has no id")
	}
	s := Subscription{
		ID:                raw.ID,
		CustomerID:        objectID(raw.Customer),
		Status:            raw.Status,
		CancelAtPeriodEnd: raw.CancelAtPeriodEnd,
		Metadata:          raw.Metadata,
		Created:           unixTime(raw.Created),
		CurrentPeriodEnd:  unixTime(raw.CurrentPeriodEnd),
		TrialEnd:          unixTime(raw.TrialEnd),
	}
	if p := raw.PauseCollection; p != nil {
		s.CollectionPause, s.CollectionResumesAt = p.Behavior, unixTime(p.ResumesAt)
	}
	if len(raw.Items.Data) == 1 {
		item := raw.Items.Data[0]
		s.ItemID, s.PriceID, s.Quantity = item.ID, item.Price.ID, item.Quantity
	}
	// Since 2025-03-31.basil the period is on the items, which share one billing cycle;
	// before, it was on the subscription.
	if len(raw.Items.Data) > 0 && raw.Items.Data[0].CurrentPeriodEnd != 0 {
		s.CurrentPeriodEnd = unixTime(raw.Items.Data[0].CurrentPeriodEnd)
	}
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
	// WithoutCard is what happens when the trial ends and the customer has given no card.
	WithoutCard TrialEnd
	// Metadata should name the host's own subscription and tenant, so a webhook can be
	// matched to them.
	Metadata map[string]string
	// IdempotencyKey should be the id of the host's own record of this attempt to
	// subscribe, so a retry within a day returns the first attempt's answer, not a second
	// subscription. A key that names the tenant instead would answer a tenant that
	// cancels and subscribes again the same day with its canceled subscription. See
	// [Client] for what it cannot do.
	IdempotencyKey string
}

// TrialEnd is what Stripe does when a trial ends with no card to charge. The zero value
// leaves it to Stripe's default, [TrialEndInvoice].
type TrialEnd string

const (
	// TrialEndInvoice invoices anyway. The invoice cannot be paid, so the subscription is
	// past_due, which blocks nothing until Stripe's retries run out.
	TrialEndInvoice TrialEnd = "create_invoice"
	// TrialEndCancel cancels the subscription.
	TrialEndCancel TrialEnd = "cancel"
	// TrialEndPause pauses the subscription until it is resumed.
	TrialEndPause TrialEnd = "pause"
)

// CreateSubscription starts a subscription to one price.
func (c *Client) CreateSubscription(ctx context.Context, p SubscriptionParams) (Subscription, error) {
	if p.Quantity < 1 {
		return Subscription{}, fmt.Errorf("stripe: quantity %d is less than 1", p.Quantity)
	}
	form := url.Values{
		"customer":           {p.CustomerID},
		"items[0][price]":    {p.PriceID},
		"items[0][quantity]": {strconv.Itoa(p.Quantity)},
	}
	if !p.TrialEnd.IsZero() {
		form.Set("trial_end", strconv.FormatInt(p.TrialEnd.Unix(), 10))
	}
	if p.WithoutCard != "" {
		form.Set("trial_settings[end_behavior][missing_payment_method]", string(p.WithoutCard))
	}
	if err := setMetadata(form, p.Metadata); err != nil {
		return Subscription{}, err
	}
	return c.decodeSubscription(ctx, call{method: http.MethodPost, path: "/v1/subscriptions", form: form, idempotencyKey: p.IdempotencyKey})
}

// GetSubscription returns the subscription as Stripe has it now.
func (c *Client) GetSubscription(ctx context.Context, id string) (Subscription, error) {
	return c.subscription(ctx, id, call{method: http.MethodGet})
}

// Proration is how Stripe charges for a change part-way through a period. The zero value
// leaves it to Stripe's default, [ProrateNextInvoice], which suits seats: each seat added
// mid-period is charged with the next invoice, not as a payment of its own whose card fee
// may be most of it. If the invoice is not paid, the host's terms for a customer behind on
// paying, measured from [Client.UnpaidSince], decide what follows.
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
	// IdempotencyKey should name the subscription and the version of what Quantity was
	// counted from, such as a counter the host bumps whenever a member joins or leaves.
	IdempotencyKey string
}

// SetQuantity changes how many of its price s is charged for, such as when a seat is added.
//
// Quantity is absolute, so changes must not race: run them one subscription at a time, as
// one queued job per subscription, that counts the quantity when it runs and keys it with
// the version it counted. A retry of an unchanged count is then the same request, and a
// retry after a later change sends the later count under a new key, where a retry of a
// stale count would undo the later change.
func (c *Client) SetQuantity(ctx context.Context, s Subscription, p QuantityParams) (Subscription, error) {
	if s.ItemID == "" {
		return Subscription{}, fmt.Errorf("%w: %s", ErrNotOneItem, s.ID)
	}
	if p.Quantity < 1 {
		return Subscription{}, fmt.Errorf("stripe: quantity %d is less than 1", p.Quantity)
	}
	form := url.Values{
		"items[0][id]":       {s.ItemID},
		"items[0][quantity]": {strconv.Itoa(p.Quantity)},
	}
	if p.Proration != "" {
		form.Set("proration_behavior", string(p.Proration))
	}
	return c.subscription(ctx, s.ID, call{method: http.MethodPost, form: form, idempotencyKey: p.IdempotencyKey})
}

// CancelSubscription ends the subscription now.
func (c *Client) CancelSubscription(ctx context.Context, id string) (Subscription, error) {
	return c.subscription(ctx, id, call{method: http.MethodDelete})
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
	return c.subscription(ctx, id, call{method: http.MethodPost, form: form, sets: true})
}

// CollectionParams is what [Client.SetCollectionPaused] asks Stripe for.
type CollectionParams struct {
	// Paused pauses collection with [PauseVoid], or resumes it when false.
	Paused bool
	// IdempotencyKey should name this one change, such as the id of the host's job that
	// makes it, and its direction. Stripe answers a reused key with its first reply, so a
	// resume keyed like the pause it undoes does nothing.
	IdempotencyKey string
}

// SetCollectionPaused pauses or resumes collecting a subscription's payments: what a host
// does while a standing has [entitlement.BlockBilling], Kill Bill's blockBilling. While
// paused, each invoice the subscription raises is voided, so nothing accrues for the
// period, and its status stays as it was. An invoice raised before the pause is still open and still
// retried, and paying it is what ends the standing that paused collection.
//
// Nothing calls it for the host: compare the stored [Subscription.CollectionPause] with
// [PauseVoid] on each change of standing, and at [entitlement.Standing.Next], and call it
// when they differ.
func (c *Client) SetCollectionPaused(ctx context.Context, id string, p CollectionParams) (Subscription, error) {
	form := url.Values{"pause_collection": {""}}
	if p.Paused {
		form = url.Values{"pause_collection[behavior]": {string(PauseVoid)}}
	}
	return c.subscription(ctx, id, call{method: http.MethodPost, form: form, idempotencyKey: p.IdempotencyKey, sets: true})
}

// subscription calls one subscription's endpoint. An empty id would name the collection,
// where a GET lists subscriptions and a POST creates one.
func (c *Client) subscription(ctx context.Context, id string, r call) (Subscription, error) {
	if id == "" {
		return Subscription{}, errors.New("stripe: no subscription id")
	}
	r.path = "/v1/subscriptions/" + url.PathEscape(id)
	return c.decodeSubscription(ctx, r)
}

func (c *Client) decodeSubscription(ctx context.Context, r call) (Subscription, error) {
	var raw stripeSubscription
	if err := c.do(ctx, r, &raw); err != nil {
		return Subscription{}, err
	}
	return raw.decode()
}
