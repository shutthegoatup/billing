package stripe_test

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

	"github.com/shutthegoatup/billing/entitlement"
	"github.com/shutthegoatup/billing/stripe"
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
	// invoices is each invoice as Stripe holds it, in the order Stripe made them.
	invoices []map[string]any
	// replays is the response each idempotency key got.
	replays map[string][]byte
}

func newFakeStripe(t *testing.T, now time.Time) (*fakeStripe, *stripe.Client) {
	t.Helper()
	f := &fakeStripe{t: t, now: now, subs: map[string]map[string]any{}, replays: map[string][]byte{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, &stripe.Client{APIKey: "sk_test", BaseURL: srv.URL}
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
	case r.Method == http.MethodGet && r.URL.Path == "/v1/invoices":
		var page []map[string]any
		for _, inv := range slices.Backward(f.invoices) {
			if inv["customer"] == r.Form.Get("customer") && inv["status"] == r.Form.Get("status") {
				page = append(page, inv)
			}
		}
		out = map[string]any{"has_more": false, "data": page}
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/invoices/") && strings.HasSuffix(r.URL.Path, "/pay"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/invoices/"), "/pay")
		i := slices.IndexFunc(f.invoices, func(inv map[string]any) bool { return inv["id"] == id })
		if i < 0 || r.PostForm.Get("paid_out_of_band") != "true" {
			http.NotFound(w, r)
			return
		}
		f.invoices[i]["status"] = "paid"
		out = f.invoices[i]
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
			if r.PostForm.Has("pause_collection") {
				sub["pause_collection"] = nil
			}
			if b := r.PostForm.Get("pause_collection[behavior]"); b != "" {
				sub["pause_collection"] = map[string]any{"behavior": b, "resumes_at": nil}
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
	switch {
	case status == "past_due" && (sub["status"] != "past_due" || renews):
		invoice := "open"
		if p, ok := sub["pause_collection"].(map[string]any); ok && p["behavior"] == "void" {
			invoice = "void"
		}
		f.invoices = append(f.invoices, map[string]any{
			"id": f.id("in"), "object": "invoice", "customer": sub["customer"], "status": invoice,
			"status_transitions": map[string]any{"finalized_at": f.now.Unix()},
		})
	case status == "active":
		for _, inv := range f.invoices {
			if inv["customer"] == sub["customer"] && inv["status"] == "open" {
				inv["status"] = "paid"
			}
		}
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
		f.id("evt"), f.now.Unix(), stripe.APIVersion, snapshot)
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
// stores is the subscription as Stripe has it now and when its customer started owing.
// What being behind on paying blocks is the host's policy for that customer, not Stripe's.
type host struct {
	client *stripe.Client
	hook   stripe.Webhook
	now    func() time.Time
	latest map[string]stripe.Subscription
	unpaid map[string]time.Time
	// terms is a customer's own policy, such as an enterprise customer's longer one.
	terms   map[string]entitlement.Policy
	waivers map[string][]entitlement.Waiver
}

var readOnlyAfterAWeek = entitlement.Policy{
	{Name: "grace"},
	{Name: "read_only", After: 7 * 24 * time.Hour, Block: entitlement.BlockWrites},
}

func newHost(f *fakeStripe, c *stripe.Client) *host {
	return &host{
		client:  c,
		hook:    stripe.Webhook{Secrets: []string{secret}, Now: f.clock},
		now:     f.clock,
		latest:  map[string]stripe.Subscription{},
		unpaid:  map[string]time.Time{},
		terms:   map[string]entitlement.Policy{},
		waivers: map[string][]entitlement.Waiver{},
	}
}

// handle is the webhook handler the package documents, answering with an HTTP status.
func (h *host) handle(d delivery) (int, error) {
	e, err := h.hook.Parse(d.body, d.signature)
	if err != nil {
		return http.StatusBadRequest, err
	}
	sub, err := h.client.Refresh(context.Background(), e)
	if err != nil {
		return http.StatusInternalServerError, err
	}
	since, err := h.client.UnpaidSince(context.Background(), sub.CustomerID)
	if err != nil {
		return http.StatusInternalServerError, err
	}
	h.latest[sub.ID], h.unpaid[sub.CustomerID] = sub, since
	return http.StatusOK, nil
}

func (h *host) receive(t *testing.T, d delivery) {
	t.Helper()
	if status, err := h.handle(d); status != http.StatusOK {
		t.Fatalf("answered %d: %v", status, err)
	}
}

func (h *host) standing(sub stripe.Subscription) entitlement.Standing {
	if !sub.Live() {
		return entitlement.Standing{Stage: string(sub.Status), Block: entitlement.BlockEntitlement}
	}
	policy, ok := h.terms[sub.CustomerID]
	if !ok {
		policy = readOnlyAfterAWeek
	}
	now := h.now()
	return policy.At(h.unpaid[sub.CustomerID], now).Waive(now, h.waivers[sub.CustomerID]...)
}

func (h *host) createProject(subscription string) error {
	return h.standing(h.latest[subscription]).Check(entitlement.Write)
}

// reconcile is what the host runs on each change of standing and at its Next: Stripe stops
// charging while the standing blocks billing, and only while it does.
func (h *host) reconcile(t *testing.T, subscription string) {
	t.Helper()
	sub := h.latest[subscription]
	hold := h.standing(sub).Blocks(entitlement.BlockBilling)
	if hold == (sub.CollectionPause == stripe.PauseVoid) {
		return
	}
	key := fmt.Sprintf("collection:%s:%t:%d", sub.ID, hold, h.now().Unix())
	got, err := h.client.SetCollectionPaused(context.Background(), sub.ID, stripe.CollectionParams{Paused: hold, IdempotencyKey: key})
	if err != nil {
		t.Fatal(err)
	}
	h.latest[sub.ID] = got
}

func TestASeatSubscriptionsLife(t *testing.T) {
	ctx := t.Context()
	start := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	fake, c := newFakeStripe(t, start)
	h := newHost(fake, c)

	customer, err := c.CreateCustomer(ctx, stripe.CustomerParams{Name: "Studio", IdempotencyKey: "org:42"})
	if err != nil {
		t.Fatal(err)
	}
	again, err := c.CreateCustomer(ctx, stripe.CustomerParams{Name: "Studio", IdempotencyKey: "org:42"})
	if err != nil || again != customer {
		t.Fatalf("a retried CreateCustomer made %q beside %q", again, customer)
	}

	sub, err := c.CreateSubscription(ctx, stripe.SubscriptionParams{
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
		// refused is the stage that refuses a new project, or empty if one is allowed.
		refused string
	}{
		{"trialing", 0, "trialing", false, ""},
		{"the trial converts", 14 * 24 * time.Hour, "active", true, ""},
		{"the renewal is declined", 31 * 24 * time.Hour, "past_due", true, ""},
		{"a week behind", 7 * 24 * time.Hour, "past_due", false, "read_only"},
		{"the retries run out", 7 * 24 * time.Hour, "unpaid", false, "read_only"},
		{"they pay", 2 * 24 * time.Hour, "active", false, ""},
	}
	for _, step := range steps {
		fake.advance(step.advance)
		h.receive(t, fake.event(sub.ID, step.status, step.renews))
		err := h.createProject(sub.ID)
		if allowed := err == nil; allowed != (step.refused == "") {
			t.Fatalf("%s: creating a project allowed = %v (%v)", step.name, allowed, err)
		}
		if err != nil {
			d, ok := errors.AsType[*entitlement.Denial](err)
			if !ok || d.Reason() != entitlement.ReasonStanding || d.Stage() != step.refused {
				t.Fatalf("%s: denial %+v", step.name, d)
			}
		}
	}

	// A sixth member joins, and the retry of the same change is not charged twice.
	joined, err := c.SetQuantity(ctx, h.latest[sub.ID], stripe.QuantityParams{Quantity: 6, Proration: stripe.ProrateNextInvoice, IdempotencyKey: "seats:v1"})
	if err != nil || joined.Quantity != 6 {
		t.Fatalf("SetQuantity = %+v, %v", joined, err)
	}
	left, err := c.SetQuantity(ctx, joined, stripe.QuantityParams{Quantity: 5, Proration: stripe.ProrateNextInvoice, IdempotencyKey: "seats:v2"})
	if err != nil || left.Quantity != 5 {
		t.Fatalf("SetQuantity = %+v, %v", left, err)
	}
	if _, err := c.SetQuantity(ctx, left, stripe.QuantityParams{Quantity: 6, Proration: stripe.ProrateNextInvoice, IdempotencyKey: "seats:v3"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := c.GetSubscription(ctx, sub.ID); got.Quantity != 6 {
		t.Fatalf("after join, leave, join: quantity %d, want 6", got.Quantity)
	}

	if _, err := c.CancelSubscriptionAtPeriodEnd(ctx, sub.ID); err != nil {
		t.Fatal(err)
	}
	fake.advance(30 * 24 * time.Hour)
	h.receive(t, fake.event(sub.ID, "canceled", false))
	if err := h.createProject(sub.ID); err == nil {
		t.Fatal("a canceled subscription still creates projects")
	}
}

func TestEventsDeliveredLateDoNotUndoLaterOnes(t *testing.T) {
	ctx := t.Context()
	fake, c := newFakeStripe(t, time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	h := newHost(fake, c)
	sub, err := c.CreateSubscription(ctx, stripe.SubscriptionParams{CustomerID: "cus_1", PriceID: "price_1", Quantity: 1})
	if err != nil {
		t.Fatal(err)
	}

	fake.advance(time.Hour)
	fake.event(sub.ID, "past_due", true)
	unpaid := fake.event(sub.ID, "unpaid", false)
	fake.advance(time.Hour)
	paid := fake.event(sub.ID, "active", false)

	h.receive(t, paid)
	h.hook.Tolerance = 3 * time.Hour
	h.receive(t, unpaid)
	if err := h.createProject(sub.ID); err != nil {
		t.Fatalf("the late unpaid event won: %v", err)
	}
}

func TestEventsInOneSecondEndAtTheCurrentState(t *testing.T) {
	ctx := t.Context()
	fake, c := newFakeStripe(t, time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	h := newHost(fake, c)
	sub, err := c.CreateSubscription(ctx, stripe.SubscriptionParams{CustomerID: "cus_1", PriceID: "price_1", Quantity: 1})
	if err != nil {
		t.Fatal(err)
	}
	fake.advance(time.Hour)
	pastDue := fake.event(sub.ID, "past_due", false)
	unpaid := fake.event(sub.ID, "unpaid", false)
	paid := fake.event(sub.ID, "active", false)

	for _, d := range []delivery{paid, unpaid, pastDue} {
		h.receive(t, d)
	}
	if got := h.latest[sub.ID].Status; got != stripe.SubscriptionActive {
		t.Fatalf("after three events in one second, delivered out of order: %s, want active", got)
	}
}

// Why the package does not ask a host to keep the newest event's snapshot: Created is in
// whole seconds, so it cannot order two events in one.
func TestTheNewestSnapshotCannotOrderASecond(t *testing.T) {
	fake, c := newFakeStripe(t, time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	sub, err := c.CreateSubscription(t.Context(), stripe.SubscriptionParams{CustomerID: "cus_1", PriceID: "price_1", Quantity: 1})
	if err != nil {
		t.Fatal(err)
	}
	fake.advance(time.Hour)
	fake.event(sub.ID, "past_due", true)
	unpaid := fake.event(sub.ID, "unpaid", false)
	paid := fake.event(sub.ID, "active", false)

	hook := stripe.Webhook{Secrets: []string{secret}, Now: fake.clock}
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
	cases := map[string]stripe.Event{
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
	if !errors.Is(err, stripe.ErrNotFound) {
		t.Errorf("a subscription Stripe does not have: %v, want not found", err)
	}
}

func TestAReplayedEventIsRefused(t *testing.T) {
	fake, c := newFakeStripe(t, time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	h := newHost(fake, c)
	sub, err := c.CreateSubscription(t.Context(), stripe.SubscriptionParams{CustomerID: "cus_1", PriceID: "price_1", Quantity: 1})
	if err != nil {
		t.Fatal(err)
	}
	fake.advance(time.Minute)
	d := fake.event(sub.ID, "active", false)
	fake.advance(stripe.DefaultTolerance + time.Second)
	if _, err := h.hook.Parse(d.body, d.signature); !errors.Is(err, stripe.ErrStale) {
		t.Fatalf("a replay %v, want ErrStale", err)
	}
}

func TestAStudioInvoicedByHandLapses(t *testing.T) {
	const day = 24 * time.Hour
	policy := entitlement.Policy{
		{Name: entitlement.StageGrace},
		{Name: entitlement.StageReadOnly, After: 7 * day, Block: entitlement.BlockWrites | entitlement.BlockChange},
		{Name: entitlement.StageLocked, After: 37 * day, Block: entitlement.BlockWrites | entitlement.BlockChange |
			entitlement.BlockEntitlement | entitlement.BlockBilling},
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

func TestASubscriptionGivenASecondPriceStillLosesItsAccess(t *testing.T) {
	f, c := newFakeStripe(t, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	h := newHost(f, c)
	sub, err := c.CreateSubscription(t.Context(), stripe.SubscriptionParams{CustomerID: "cus_1", PriceID: "price_seat", Quantity: 1})
	if err != nil {
		t.Fatal(err)
	}
	h.receive(t, f.event(sub.ID, "active", false))

	f.mu.Lock()
	items := f.subs[sub.ID]["items"].(map[string]any)
	items["data"] = append(items["data"].([]map[string]any), map[string]any{"id": "si_addon", "quantity": 1, "price": map[string]any{"id": "price_addon"}})
	f.mu.Unlock()

	h.receive(t, f.event(sub.ID, "canceled", false))
	if err := h.createProject(sub.ID); err == nil {
		t.Errorf("stored %+v: a canceled subscription with two prices still grants", h.latest[sub.ID])
	}
}

// Being behind on paying is the host's to judge, by its terms for each customer: Stripe
// running out of retries does not cut off a customer on longer terms or one given a waiver,
// and a payment made outside Stripe ends it as one through Stripe does.
func TestBeingBehindOnPayingIsTheHostsTermsNotStripes(t *testing.T) {
	ctx := t.Context()
	day := 24 * time.Hour
	fake, c := newFakeStripe(t, time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	h := newHost(fake, c)
	subscribe := func(customer string) string {
		t.Helper()
		sub, err := c.CreateSubscription(ctx, stripe.SubscriptionParams{CustomerID: customer, PriceID: "price_seat", Quantity: 6})
		if err != nil {
			t.Fatal(err)
		}
		return sub.ID
	}
	studio, enterprise, waived := subscribe("cus_studio"), subscribe("cus_enterprise"), subscribe("cus_waived")
	h.terms["cus_enterprise"] = entitlement.Policy{
		{Name: "grace"},
		{Name: "read_only", After: 60 * day, Block: entitlement.BlockWrites},
	}

	for _, sub := range []string{studio, enterprise, waived} {
		h.receive(t, fake.event(sub, "past_due", true))
	}
	fake.advance(21 * day)
	h.waivers["cus_waived"] = []entitlement.Waiver{{Lifts: entitlement.BlockWrites, Until: fake.clock().Add(10 * day)}}
	for _, sub := range []string{studio, enterprise, waived} {
		h.receive(t, fake.event(sub, "unpaid", false))
	}

	if err := h.createProject(studio); err == nil {
		t.Error("three weeks behind on the usual terms, still creating projects")
	}
	if err := h.createProject(enterprise); err != nil {
		t.Errorf("three weeks into sixty-day terms: %v", err)
	}
	if err := h.createProject(waived); err != nil {
		t.Errorf("behind, with a waiver: %v", err)
	}

	owed, _, err := c.Invoices(ctx, stripe.InvoiceParams{CustomerID: "cus_studio", Status: stripe.InvoiceOpen})
	if err != nil || len(owed) != 1 {
		t.Fatalf("the studio's open invoices: %+v, %v", owed, err)
	}
	if !owed[0].Due.Equal(fake.clock().Add(-21 * day)) {
		t.Errorf("owed since %v, want when the renewal was declined", owed[0].Due)
	}
	if _, err := c.MarkPaidOutOfBand(ctx, stripe.PaidOutOfBandParams{InvoiceID: owed[0].ID, IdempotencyKey: "cash:1"}); err != nil {
		t.Fatal(err)
	}
	h.receive(t, fake.event(studio, "active", false))
	if err := h.createProject(studio); err != nil {
		t.Errorf("paid in cash: %v", err)
	}
	if !h.unpaid["cus_studio"].IsZero() {
		t.Errorf("paid in cash, still unpaid since %v", h.unpaid["cus_studio"])
	}
}

// Kill Bill's blockBilling: while locked, a renewal raises nothing the tenant owes, the
// invoice from before the lock is still the one to pay, and paying it lifts the lock and
// resumes collection.
func TestALockedTenantAccruesNothing(t *testing.T) {
	ctx := t.Context()
	day := 24 * time.Hour
	fake, c := newFakeStripe(t, time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	h := newHost(fake, c)
	sub, err := c.CreateSubscription(ctx, stripe.SubscriptionParams{CustomerID: "cus_1", PriceID: "price_seat", Quantity: 3})
	if err != nil {
		t.Fatal(err)
	}
	h.terms["cus_1"] = entitlement.Policy{
		{Name: entitlement.StageGrace},
		{Name: entitlement.StageReadOnly, After: 7 * day, Block: entitlement.BlockWrites | entitlement.BlockChange},
		{Name: entitlement.StageLocked, After: 37 * day, Block: entitlement.BlockWrites | entitlement.BlockChange |
			entitlement.BlockEntitlement | entitlement.BlockBilling},
	}

	h.receive(t, fake.event(sub.ID, "past_due", true))
	declined := fake.clock()
	h.reconcile(t, sub.ID)
	if got := h.latest[sub.ID].CollectionPause; got != "" {
		t.Fatalf("paused %q in grace", got)
	}

	fake.advance(37 * day)
	h.reconcile(t, sub.ID)
	if got, _ := c.GetSubscription(ctx, sub.ID); got.CollectionPause != stripe.PauseVoid || got.Status != stripe.SubscriptionPastDue {
		t.Fatalf("locked: %+v, want collection paused, still past_due", got)
	}
	h.reconcile(t, sub.ID)

	fake.advance(day)
	h.receive(t, fake.event(sub.ID, "past_due", true))
	if !h.unpaid["cus_1"].Equal(declined) {
		t.Errorf("renewed while locked: unpaid since %v, want %v", h.unpaid["cus_1"], declined)
	}
	voided, _, err := c.Invoices(ctx, stripe.InvoiceParams{CustomerID: "cus_1", Status: stripe.InvoiceVoid})
	if err != nil || len(voided) != 1 {
		t.Fatalf("invoices voided while locked: %+v, %v", voided, err)
	}
	if err := h.standing(h.latest[sub.ID]).Check(entitlement.Read); err == nil {
		t.Error("locked, still reading")
	}

	h.receive(t, fake.event(sub.ID, "active", false))
	h.reconcile(t, sub.ID)
	if got, _ := c.GetSubscription(ctx, sub.ID); got.CollectionPause != "" {
		t.Errorf("paid, collection still paused: %q", got.CollectionPause)
	}
	if err := h.createProject(sub.ID); err != nil {
		t.Errorf("paid, still locked: %v", err)
	}
}
