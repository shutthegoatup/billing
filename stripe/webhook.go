package stripe

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// DefaultTolerance is how far a webhook's signed timestamp may be from now, as in
// Stripe's own libraries.
const DefaultTolerance = 5 * time.Minute

var (
	// ErrNoSecret is a [Webhook] with no secrets, or an empty one, such as from an unset
	// environment variable: an empty key is one anyone can sign with.
	ErrNoSecret = errors.New("stripe: webhook: a signing secret is missing")
	// ErrNoSignature is a Stripe-Signature header without a timestamp or a v1 signature.
	ErrNoSignature = errors.New("stripe: webhook: no signature")
	// ErrBadSignature is a body that none of the secrets signed.
	ErrBadSignature = errors.New("stripe: webhook: signature does not match")
	// ErrStale is a signed body whose timestamp is further from now than the tolerance,
	// such as one replayed.
	ErrStale = errors.New("stripe: webhook: timestamp outside tolerance")
	// ErrNotSubscription is an event that is not about a subscription.
	ErrNotSubscription = errors.New("stripe: webhook: not a subscription event")
)

// Webhook verifies and reads the events Stripe sends to one endpoint.
type Webhook struct {
	// Secrets are the endpoint's signing secrets (whsec_…). While a secret is being rolled
	// both are valid, and an event signed with either is accepted.
	Secrets []string
	// Tolerance is [DefaultTolerance] when zero or negative.
	Tolerance time.Duration
	// Now returns the time a signature's timestamp is checked against. If nil, it is
	// time.Now. Verify an event as it arrives, before queueing any work for it: a signature
	// goes stale after Tolerance.
	Now func() time.Time
}

// Event is one event Stripe sent.
type Event struct {
	ID         string
	Type       string
	Created    time.Time
	APIVersion string
	Object     json.RawMessage
}

// Parse checks that body was signed by Stripe recently, from the request's Stripe-Signature
// header, and reads it. Pass the body exactly as it arrived: any change breaks the signature.
func (w Webhook) Parse(body []byte, header string) (Event, error) {
	if err := w.verify(body, header); err != nil {
		return Event{}, err
	}
	var raw struct {
		ID         string `json:"id"`
		Type       string `json:"type"`
		Created    int64  `json:"created"`
		APIVersion string `json:"api_version"`
		Data       struct {
			Object json.RawMessage `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return Event{}, fmt.Errorf("stripe: webhook: %w", err)
	}
	return Event{
		ID:         raw.ID,
		Type:       raw.Type,
		Created:    unixTime(raw.Created),
		APIVersion: raw.APIVersion,
		Object:     raw.Data.Object,
	}, nil
}

func (w Webhook) verify(body []byte, header string) error {
	if len(w.Secrets) == 0 || slices.Contains(w.Secrets, "") {
		return ErrNoSecret
	}
	var ts int64
	var sigs [][]byte
	for part := range strings.SplitSeq(header, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch k {
		case "t":
			ts, _ = strconv.ParseInt(v, 10, 64)
		case "v1":
			if sig, err := hex.DecodeString(v); err == nil {
				sigs = append(sigs, sig)
			}
		}
	}
	if ts == 0 || len(sigs) == 0 {
		return ErrNoSignature
	}
	for _, secret := range w.Secrets {
		mac := hmac.New(sha256.New, []byte(secret))
		fmt.Fprintf(mac, "%d.", ts)
		mac.Write(body)
		want := mac.Sum(nil)
		for _, sig := range sigs {
			if hmac.Equal(want, sig) {
				return w.fresh(ts)
			}
		}
	}
	return ErrBadSignature
}

// fresh checks the timestamp only once it is known to be Stripe's, so a forgery is reported
// as one however old it claims to be.
func (w Webhook) fresh(ts int64) error {
	now := time.Now
	if w.Now != nil {
		now = w.Now
	}
	tolerance := w.Tolerance
	if tolerance <= 0 {
		tolerance = DefaultTolerance
	}
	if now().Sub(time.Unix(ts, 0)).Abs() > tolerance {
		return ErrStale
	}
	return nil
}

// IsSubscription reports whether the event is about a subscription, such as
// customer.subscription.updated, so that [Event.Subscription] can read it.
func (e Event) IsSubscription() bool {
	return strings.HasPrefix(e.Type, "customer.subscription.")
}

// Subscription returns the subscription the event carries, as it was when the event was
// created. Stripe does not deliver events in order, and Created is in whole seconds, so two
// events can tie: to store what a subscription is now, use [Client.Refresh].
func (e Event) Subscription() (Subscription, error) {
	if !e.IsSubscription() {
		return Subscription{}, fmt.Errorf("%w: %s", ErrNotSubscription, e.Type)
	}
	var raw stripeSubscription
	if err := json.Unmarshal(e.Object, &raw); err != nil {
		return Subscription{}, fmt.Errorf("stripe: webhook: %w", err)
	}
	return raw.decode()
}

// Refresh returns the subscription a subscription event is about, as Stripe has it now. A host
// that stores what Refresh returns, for every event, needs no ordering: a late or repeated
// event fetches the same current state, and a missed one is made good by the next.
//
// [ErrNotFound] means the client's key cannot see the subscription: a key for the wrong
// account or mode, which redelivery heals once it is fixed.
func (c *Client) Refresh(ctx context.Context, e Event) (Subscription, error) {
	id, err := e.SubscriptionID()
	if err != nil {
		return Subscription{}, err
	}
	return c.GetSubscription(ctx, id)
}

// SubscriptionID returns the id of the subscription the event is about, without asking
// Stripe. A host that queues the work for an event can queue this id, deduplicated, and
// [Client.GetSubscription] it when the job runs: many events about one subscription then
// make one fetch of its current state.
func (e Event) SubscriptionID() (string, error) {
	if !e.IsSubscription() {
		return "", fmt.Errorf("%w: %s", ErrNotSubscription, e.Type)
	}
	var object struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(e.Object, &object); err != nil {
		return "", fmt.Errorf("stripe: webhook %s: %w", e.ID, err)
	}
	if object.ID == "" {
		return "", fmt.Errorf("stripe: webhook %s names no subscription", e.ID)
	}
	return object.ID, nil
}

// CustomerID returns the id of the customer the event is about, without asking Stripe: the
// customer itself for a customer event, such as the customer.updated a new default card
// sends, and otherwise the customer the event's object belongs to, such as a subscription's
// or an invoice's.
func (e Event) CustomerID() (string, error) {
	var object struct {
		Object   string          `json:"object"`
		ID       string          `json:"id"`
		Customer json.RawMessage `json:"customer"`
	}
	if err := json.Unmarshal(e.Object, &object); err != nil {
		return "", fmt.Errorf("stripe: webhook %s: %w", e.ID, err)
	}
	id := objectID(object.Customer)
	if object.Object == "customer" {
		id = object.ID
	}
	if id == "" {
		return "", fmt.Errorf("stripe: webhook %s names no customer", e.ID)
	}
	return id, nil
}

// RefreshCustomer returns the customer an event is about, as Stripe has it now, which is
// what to store for every customer.updated, in whatever order they arrive.
func (c *Client) RefreshCustomer(ctx context.Context, e Event) (Customer, error) {
	id, err := e.CustomerID()
	if err != nil {
		return Customer{}, err
	}
	return c.GetCustomer(ctx, id)
}
