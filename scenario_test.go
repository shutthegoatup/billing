package billing_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shutthegoatup/billing"
	"github.com/shutthegoatup/billing/entitlement"
)

const secret = "whsec_scenario"

// fakeStripe is enough of Stripe Billing, in memory, to play a subscription's life through:
// it answers the client's requests and, as the test moves its clock, says what happened
// as signed webhook events.
type fakeStripe struct {
	t   *testing.T
	mu  sync.Mutex
	now time.Time
	ids int
	// subs is each subscription as Stripe holds it: its JSON object.
	subs map[string]map[string]any
	// replays is the response each idempotency key got.
	replays map[string][]byte
}

func newFakeStripe(t *testing.T, now time.Time) (*fakeStripe, *billing.Client) {
	t.Helper()
	f := &fakeStripe{t: t, now: now, subs: map[string]map[string]any{}, replays: map[string][]byte{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, &billing.Client{APIKey: "sk_test", BaseURL: srv.URL}
}

func (f *fakeStripe) id(prefix string) string {
	f.ids++
	return prefix + "_" + strconv.Itoa(f.ids)
}

func (f *fakeStripe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := r.Header.Get("Idempotency-Key")
	if body, ok := f.replays[key]; ok && key != "" {
		_, _ = w.Write(body)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var out any
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/customers":
		out = map[string]any{"id": f.id("cus"), "name": r.PostForm.Get("name")}
	case r.Method == http.MethodPost && r.URL.Path == "/v1/subscriptions":
		quantity, _ := strconv.Atoi(r.PostForm.Get("items[0][quantity]"))
		status := "active"
		end := f.now.AddDate(0, 1, 0)
		if trial := r.PostForm.Get("trial_end"); trial != "" {
			status = "trialing"
			sec, _ := strconv.ParseInt(trial, 10, 64)
			end = time.Unix(sec, 0)
		}
		id := f.id("sub")
		f.subs[id] = map[string]any{
			"id": id, "object": "subscription", "customer": r.PostForm.Get("customer"), "status": status,
			"created": f.now.Unix(), "cancel_at_period_end": false,
			"metadata": map[string]string{"org": r.PostForm.Get("metadata[org]")},
			"items": map[string]any{"data": []map[string]any{{
				"id": f.id("si"), "quantity": quantity, "current_period_end": end.Unix(),
				"price": map[string]any{"id": r.PostForm.Get("items[0][price]")},
			}}},
		}
		out = f.subs[id]
	case strings.HasPrefix(r.URL.Path, "/v1/subscriptions/"):
		sub, ok := f.subs[strings.TrimPrefix(r.URL.Path, "/v1/subscriptions/")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","code":"resource_missing","message":"No such subscription"}}`))
			return
		}
		switch r.Method {
		case http.MethodDelete:
			sub["status"] = "canceled"
		case http.MethodPost:
			if q := r.PostForm.Get("items[0][quantity]"); q != "" {
				n, _ := strconv.Atoi(q)
				f.item(sub)["quantity"] = n
			}
			if c := r.PostForm.Get("cancel_at_period_end"); c != "" {
				sub["cancel_at_period_end"] = c == "true"
			}
		}
		out = sub
	default:
		http.NotFound(w, r)
		return
	}
	body, err := json.Marshal(out)
	if err != nil {
		f.t.Error(err)
	}
	if key != "" {
		f.replays[key] = body
	}
	_, _ = w.Write(body)
}

func (f *fakeStripe) item(sub map[string]any) map[string]any {
	return sub["items"].(map[string]any)["data"].([]map[string]any)[0]
}

// stripeMoves is how Stripe moves a subscription between statuses
// (docs.stripe.com/billing/subscriptions/overview, "Subscription statuses"). The fake refuses
// any other move, so a scenario cannot pass on a life no subscription has.
var stripeMoves = map[string][]string{
	"incomplete": {"active", "incomplete_expired"},
	"trialing":   {"active", "past_due", "canceled", "paused"},
	"active":     {"past_due", "canceled"},
	"past_due":   {"active", "unpaid", "canceled"},
	"unpaid":     {"active", "canceled"},
	"paused":     {"active", "canceled"},
}

// delivery is one webhook request: its body and its Stripe-Signature header.
type delivery struct {
	body      []byte
	signature string
}

// event moves the subscription to status as of the fake's clock, as Stripe's billing would,
// and returns the signed customer.subscription.updated event it sends.
func (f *fakeStripe) event(id, status string, renews bool) delivery {
	f.mu.Lock()
	defer f.mu.Unlock()
	sub := f.subs[id]
	if from := sub["status"].(string); from != status && !slices.Contains(stripeMoves[from], status) {
		f.t.Fatalf("Stripe never moves a subscription from %s to %s", from, status)
	}
	sub["status"] = status
	if renews {
		f.item(sub)["current_period_end"] = f.now.AddDate(0, 1, 0).Unix()
	}
	snapshot, err := json.Marshal(sub)
	if err != nil {
		f.t.Fatal(err)
	}
	body := fmt.Appendf(nil, `{"id":%q,"type":"customer.subscription.updated","created":%d,"api_version":%q,"data":{"object":%s}}`,
		f.id("evt"), f.now.Unix(), billing.APIVersion, snapshot)
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "%d.%s", f.now.Unix(), body)
	return delivery{body, fmt.Sprintf("t=%d,v1=%s", f.now.Unix(), hex.EncodeToString(mac.Sum(nil)))}
}

func (f *fakeStripe) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

func (f *fakeStripe) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

// host is a product, as the package asks one to be: each event is a poke, and what it
// stores is the subscription as Stripe has it now.
type host struct {
	client *billing.Client
	hook   billing.Webhook
	latest map[string]billing.Subscription
}

func newHost(f *fakeStripe, c *billing.Client) *host {
	return &host{
		client: c,
		hook:   billing.Webhook{Secrets: []string{secret}, Now: f.clock},
		latest: map[string]billing.Subscription{},
	}
}

// handle is the webhook handler the package documents, answering with an HTTP status.
func (h *host) handle(d delivery) (int, error) {
	e, err := h.hook.Parse(d.body, d.signature)
	if err != nil {
		return http.StatusBadRequest, err
	}
	sub, err := h.client.Refresh(context.Background(), e)
	if errors.Is(err, billing.ErrNotOneItem) {
		return http.StatusOK, nil
	}
	if err != nil {
		return http.StatusInternalServerError, err
	}
	h.latest[sub.ID] = sub
	return http.StatusOK, nil
}

func (h *host) receive(t *testing.T, d delivery) {
	t.Helper()
	if status, err := h.handle(d); status != http.StatusOK {
		t.Fatalf("answered %d: %v", status, err)
	}
}

func (h *host) createProject(subscription string) error {
	return h.latest[subscription].Standing().Check(entitlement.Write)
}

func TestASeatSubscriptionsLife(t *testing.T) {
	ctx := t.Context()
	start := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	stripe, c := newFakeStripe(t, start)
	h := newHost(stripe, c)

	customer, err := c.CreateCustomer(ctx, billing.CustomerParams{Name: "Studio", IdempotencyKey: "org:42"})
	if err != nil {
		t.Fatal(err)
	}
	again, err := c.CreateCustomer(ctx, billing.CustomerParams{Name: "Studio", IdempotencyKey: "org:42"})
	if err != nil || again != customer {
		t.Fatalf("a retried CreateCustomer made %q beside %q", again, customer)
	}

	sub, err := c.CreateSubscription(ctx, billing.SubscriptionParams{
		CustomerID: customer, PriceID: "price_seat", Quantity: 5, TrialEnd: start.Add(14 * 24 * time.Hour),
		Metadata: map[string]string{"org": "42"}, IdempotencyKey: "subscription:42",
	})
	if err != nil {
		t.Fatal(err)
	}
	h.latest[sub.ID] = sub

	steps := []struct {
		name    string
		advance time.Duration
		status  string
		renews  bool
		allowed bool
	}{
		{"trialing", 0, "trialing", false, true},
		{"the trial converts", 14 * 24 * time.Hour, "active", true, true},
		{"the renewal is declined", 31 * 24 * time.Hour, "past_due", true, true},
		{"the retries run out", 14 * 24 * time.Hour, "unpaid", false, false},
		{"they pay", 2 * 24 * time.Hour, "active", false, true},
	}
	for _, step := range steps {
		stripe.advance(step.advance)
		h.receive(t, stripe.event(sub.ID, step.status, step.renews))
		err := h.createProject(sub.ID)
		if allowed := err == nil; allowed != step.allowed {
			t.Fatalf("%s: creating a project allowed = %v (%v)", step.name, allowed, err)
		}
		if err != nil {
			d, ok := errors.AsType[*entitlement.Denial](err)
			if !ok || d.Reason != entitlement.ReasonStanding || d.Stage != step.status {
				t.Fatalf("%s: denial %+v", step.name, d)
			}
		}
	}

	// A sixth member joins, and the retry of the same change is not charged twice.
	joined, err := c.SetQuantity(ctx, h.latest[sub.ID], billing.QuantityParams{Quantity: 6, Proration: billing.ProrateNextInvoice, IdempotencyKey: "membership:6:joined"})
	if err != nil || joined.Quantity != 6 {
		t.Fatalf("SetQuantity = %+v, %v", joined, err)
	}
	left, err := c.SetQuantity(ctx, joined, billing.QuantityParams{Quantity: 5, Proration: billing.ProrateNextInvoice, IdempotencyKey: "membership:6:left"})
	if err != nil || left.Quantity != 5 {
		t.Fatalf("SetQuantity = %+v, %v", left, err)
	}
	if _, err := c.SetQuantity(ctx, left, billing.QuantityParams{Quantity: 6, Proration: billing.ProrateNextInvoice, IdempotencyKey: "membership:7:joined"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := c.GetSubscription(ctx, sub.ID); got.Quantity != 6 {
		t.Fatalf("after join, leave, join: quantity %d, want 6", got.Quantity)
	}

	if _, err := c.CancelSubscriptionAtPeriodEnd(ctx, sub.ID); err != nil {
		t.Fatal(err)
	}
	stripe.advance(30 * 24 * time.Hour)
	h.receive(t, stripe.event(sub.ID, "canceled", false))
	if err := h.createProject(sub.ID); err == nil {
		t.Fatal("a canceled subscription still creates projects")
	}
}

func TestEventsDeliveredLateDoNotUndoLaterOnes(t *testing.T) {
	ctx := t.Context()
	stripe, c := newFakeStripe(t, time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	h := newHost(stripe, c)
	sub, err := c.CreateSubscription(ctx, billing.SubscriptionParams{CustomerID: "cus_1", PriceID: "price_1", Quantity: 1})
	if err != nil {
		t.Fatal(err)
	}

	stripe.advance(time.Hour)
	stripe.event(sub.ID, "past_due", true)
	unpaid := stripe.event(sub.ID, "unpaid", false)
	stripe.advance(time.Hour)
	paid := stripe.event(sub.ID, "active", false)

	h.receive(t, paid)
	h.hook.Tolerance = 3 * time.Hour
	h.receive(t, unpaid)
	if err := h.createProject(sub.ID); err != nil {
		t.Fatalf("the late unpaid event won: %v", err)
	}
}

func TestEventsInOneSecondEndAtTheCurrentState(t *testing.T) {
	ctx := t.Context()
	stripe, c := newFakeStripe(t, time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	h := newHost(stripe, c)
	sub, err := c.CreateSubscription(ctx, billing.SubscriptionParams{CustomerID: "cus_1", PriceID: "price_1", Quantity: 1})
	if err != nil {
		t.Fatal(err)
	}
	stripe.advance(time.Hour)
	pastDue := stripe.event(sub.ID, "past_due", false)
	unpaid := stripe.event(sub.ID, "unpaid", false)
	paid := stripe.event(sub.ID, "active", false)

	for _, d := range []delivery{paid, unpaid, pastDue} {
		h.receive(t, d)
	}
	if got := h.latest[sub.ID].Status; got != billing.SubscriptionActive {
		t.Fatalf("after three events in one second, delivered out of order: %s, want active", got)
	}
}

// Why the package does not ask a host to keep the newest event's snapshot: Created is in
// whole seconds, so it cannot order two events in one.
func TestTheNewestSnapshotCannotOrderASecond(t *testing.T) {
	stripe, c := newFakeStripe(t, time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	sub, err := c.CreateSubscription(t.Context(), billing.SubscriptionParams{CustomerID: "cus_1", PriceID: "price_1", Quantity: 1})
	if err != nil {
		t.Fatal(err)
	}
	stripe.advance(time.Hour)
	stripe.event(sub.ID, "past_due", true)
	unpaid := stripe.event(sub.ID, "unpaid", false)
	paid := stripe.event(sub.ID, "active", false)

	hook := billing.Webhook{Secrets: []string{secret}, Now: stripe.clock}
	first, err := hook.Parse(paid.body, paid.signature)
	if err != nil {
		t.Fatal(err)
	}
	second, err := hook.Parse(unpaid.body, unpaid.signature)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Created.Equal(second.Created) {
		t.Fatalf("the events are %s and %s apart", first.Created, second.Created)
	}
}

func TestRefreshNeedsASubscriptionEvent(t *testing.T) {
	_, c := newFakeStripe(t, time.Now())
	cases := map[string]billing.Event{
		"another type":   {Type: "invoice.paid", Object: []byte(`{"id":"in_1"}`)},
		"no id":          {Type: "customer.subscription.updated", Object: []byte(`{}`)},
		"not an object":  {Type: "customer.subscription.updated", Object: []byte(`"sub_1"`)},
		"a deleted one?": {Type: "customer.subscription.updated", Object: []byte(`{"id":"sub_gone"}`)},
	}
	for name, e := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := c.Refresh(t.Context(), e); err == nil {
				t.Error("no error")
			}
		})
	}
	_, err := c.Refresh(t.Context(), cases["a deleted one?"])
	if !errors.Is(err, billing.ErrNotFound) {
		t.Errorf("a subscription Stripe does not have: %v, want not found", err)
	}
}

func TestAReplayedEventIsRefused(t *testing.T) {
	stripe, c := newFakeStripe(t, time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	h := newHost(stripe, c)
	sub, err := c.CreateSubscription(t.Context(), billing.SubscriptionParams{CustomerID: "cus_1", PriceID: "price_1", Quantity: 1})
	if err != nil {
		t.Fatal(err)
	}
	stripe.advance(time.Minute)
	d := stripe.event(sub.ID, "active", false)
	stripe.advance(billing.DefaultTolerance + time.Second)
	if _, err := h.hook.Parse(d.body, d.signature); !errors.Is(err, billing.ErrStale) {
		t.Fatalf("a replay %v, want ErrStale", err)
	}
}

func TestAStudioInvoicedByHandLapses(t *testing.T) {
	const day = 24 * time.Hour
	policy := entitlement.Policy{
		{Name: "grace"},
		{Name: "read_only", After: 7 * day, Block: entitlement.BlockChanges},
		{Name: "locked", After: 37 * day, Block: entitlement.BlockChanges | entitlement.BlockPlan},
	}
	due := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	steps := []struct {
		at            time.Duration
		reads, writes bool
	}{
		{-day, true, true},
		{0, true, true},
		{7 * day, true, false},
		{37 * day, false, false},
	}
	for _, step := range steps {
		st := policy.At(due, due.Add(step.at))
		readErr, writeErr := st.Check(entitlement.Read), st.Check(entitlement.Write)
		if (readErr == nil) != step.reads || (writeErr == nil) != step.writes {
			t.Errorf("at %s: %s reads %v writes %v", step.at, st.Stage, readErr, writeErr)
		}
	}
	// Paying on day 25, while read-only, moves the due date to the next renewal.
	if st := policy.At(due.AddDate(0, 1, 0), due.Add(25*day)); st.Block != 0 || st.Stage != "active" {
		t.Errorf("after paying, %+v", st)
	}
}

func TestASubscriptionGivenASecondPriceIsAcknowledged(t *testing.T) {
	f, c := newFakeStripe(t, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	h := newHost(f, c)
	sub, err := c.CreateSubscription(t.Context(), billing.SubscriptionParams{CustomerID: "cus_1", PriceID: "price_seat", Quantity: 1})
	if err != nil {
		t.Fatal(err)
	}
	h.receive(t, f.event(sub.ID, "active", false))

	f.mu.Lock()
	items := f.subs[sub.ID]["items"].(map[string]any)
	items["data"] = append(items["data"].([]map[string]any), map[string]any{"id": "si_addon", "quantity": 1, "price": map[string]any{"id": "price_addon"}})
	f.mu.Unlock()

	if status, err := h.handle(f.event(sub.ID, "active", false)); status != http.StatusOK {
		t.Errorf("answered %d (%v): Stripe would send it again for days, and fail the same way each time", status, err)
	}
	if h.latest[sub.ID].Quantity != 1 {
		t.Errorf("stored %+v, want what was stored before the second price", h.latest[sub.ID])
	}
}
