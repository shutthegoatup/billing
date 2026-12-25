package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// CustomerParams is what [Client.CreateCustomer] asks Stripe for.
type CustomerParams struct {
	Name     string
	Email    string
	Metadata map[string]string
	// IdempotencyKey should be the host's tenant id, so a retry within a day returns the
	// first attempt's answer, not a second customer. See [Client] for what it cannot do.
	IdempotencyKey string
}

// CreateCustomer creates a customer and returns its id.
func (c *Client) CreateCustomer(ctx context.Context, p CustomerParams) (string, error) {
	form := url.Values{"name": {p.Name}}
	if p.Email != "" {
		form.Set("email", p.Email)
	}
	if err := setMetadata(form, p.Metadata); err != nil {
		return "", err
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := c.do(ctx, call{method: http.MethodPost, path: "/v1/customers", form: form, idempotencyKey: p.IdempotencyKey}, &out); err != nil {
		return "", err
	}
	return out.ID, nil
}

// Customer is a Stripe customer, as much of it as billing needs.
type Customer struct {
	ID    string
	Email string
	// DefaultPaymentMethod is what Stripe charges the customer's invoices to, such as the
	// card the portal's card flow takes. Empty when there is none.
	DefaultPaymentMethod string
	Deleted              bool
}

// HasPaymentMethod reports whether the customer's invoices have something to be charged to.
// It does not say a charge will succeed: a card can still decline, and the subscription's
// status then says so.
func (c Customer) HasPaymentMethod() bool { return !c.Deleted && c.DefaultPaymentMethod != "" }

// GetCustomer returns the customer as Stripe has it now. A customer deleted in Stripe is
// returned with Deleted set, not as an error.
func (c *Client) GetCustomer(ctx context.Context, id string) (Customer, error) {
	if id == "" {
		return Customer{}, errors.New("stripe: no customer id")
	}
	var out struct {
		ID              string `json:"id"`
		Email           string `json:"email"`
		Deleted         bool   `json:"deleted"`
		InvoiceSettings struct {
			DefaultPaymentMethod json.RawMessage `json:"default_payment_method"`
		} `json:"invoice_settings"`
		// A card attached through the older Sources API is charged when no default payment
		// method is set.
		DefaultSource json.RawMessage `json:"default_source"`
	}
	if err := c.do(ctx, call{method: http.MethodGet, path: "/v1/customers/" + url.PathEscape(id)}, &out); err != nil {
		return Customer{}, err
	}
	method := objectID(out.InvoiceSettings.DefaultPaymentMethod)
	if method == "" {
		method = objectID(out.DefaultSource)
	}
	return Customer{ID: out.ID, Email: out.Email, DefaultPaymentMethod: method, Deleted: out.Deleted}, nil
}

// PortalParams is the customer portal session [Client.CreatePortalSession] asks for.
type PortalParams struct {
	CustomerID string
	// ReturnURL is where the customer is sent back to.
	ReturnURL string
	// CardOnly limits the session to taking a new card, which later invoices are charged
	// to, and sends the customer back once it is taken.
	CardOnly bool
}

// CreatePortalSession starts a customer portal session and returns the URL to send the
// customer to.
func (c *Client) CreatePortalSession(ctx context.Context, p PortalParams) (sessionURL string, err error) {
	form := url.Values{"customer": {p.CustomerID}, "return_url": {p.ReturnURL}}
	if p.CardOnly {
		form.Set("flow_data[type]", "payment_method_update")
		form.Set("flow_data[after_completion][type]", "redirect")
		form.Set("flow_data[after_completion][redirect][return_url]", p.ReturnURL)
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := c.do(ctx, call{method: http.MethodPost, path: "/v1/billing_portal/sessions", form: form, sets: true}, &out); err != nil {
		return "", err
	}
	return out.URL, nil
}

// InvoiceStatus is a Stripe invoice's status.
type InvoiceStatus string

// The statuses an invoice can have.
const (
	InvoiceDraft         InvoiceStatus = "draft"
	InvoiceOpen          InvoiceStatus = "open"
	InvoicePaid          InvoiceStatus = "paid"
	InvoiceUncollectible InvoiceStatus = "uncollectible"
	InvoiceVoid          InvoiceStatus = "void"
)

// Invoice is an invoice as Stripe has it. Amount is its total in the currency's minor
// unit, whether or not it is paid yet, and Currency is its ISO 4217 code in upper case,
// such as GBP.
type Invoice struct {
	ID        string
	Status    InvoiceStatus
	Amount    int64
	Currency  string
	HostedURL string
	PDFURL    string
	Created   time.Time
	// Due is when it was owed: its due date for a customer who pays invoices themselves, and
	// otherwise when Stripe finalised it and first tried to charge it. Zero for a draft.
	Due time.Time
	// PeriodStart and PeriodEnd are when items could be added to the invoice, as Stripe
	// has them, not the service it bills for: for a subscription's invoice that is the
	// period before. The service period is on the invoice's lines.
	PeriodStart time.Time
	PeriodEnd   time.Time
}

type stripeInvoice struct {
	ID                string        `json:"id"`
	Status            InvoiceStatus `json:"status"`
	Total             int64         `json:"total"`
	Currency          string        `json:"currency"`
	HostedURL         string        `json:"hosted_invoice_url"`
	PDF               string        `json:"invoice_pdf"`
	Created           int64         `json:"created"`
	DueDate           int64         `json:"due_date"`
	StatusTransitions struct {
		FinalizedAt int64 `json:"finalized_at"`
	} `json:"status_transitions"`
	PeriodStart int64 `json:"period_start"`
	PeriodEnd   int64 `json:"period_end"`
}

func (inv stripeInvoice) decode() Invoice {
	due := inv.DueDate
	if due == 0 {
		due = inv.StatusTransitions.FinalizedAt
	}
	return Invoice{
		ID:          inv.ID,
		Status:      inv.Status,
		Amount:      inv.Total,
		Currency:    strings.ToUpper(inv.Currency),
		HostedURL:   inv.HostedURL,
		PDFURL:      inv.PDF,
		Created:     unixTime(inv.Created),
		Due:         unixTime(due),
		PeriodStart: unixTime(inv.PeriodStart),
		PeriodEnd:   unixTime(inv.PeriodEnd),
	}
}

const maxPage = 100

// InvoiceParams is the page of invoices [Client.Invoices] asks for: a subscription's, a
// customer's, or a customer's for one subscription.
type InvoiceParams struct {
	SubscriptionID string
	CustomerID     string
	// Status, if set, lists only invoices with it.
	Status InvoiceStatus
	// After is the id of the invoice the previous page ended on, or empty for the first.
	After string
	// Limit is how many to return: zero leaves it to Stripe's default, 10, and more than
	// 100 is 100.
	Limit int
}

// Invoices returns a page of invoices, newest first, and whether more follow.
func (c *Client) Invoices(ctx context.Context, p InvoiceParams) (invoices []Invoice, more bool, err error) {
	// Without either Stripe lists every customer's invoices.
	if p.SubscriptionID == "" && p.CustomerID == "" {
		return nil, false, errors.New("stripe: no subscription or customer id")
	}
	form := url.Values{}
	if p.SubscriptionID != "" {
		form.Set("subscription", p.SubscriptionID)
	}
	if p.CustomerID != "" {
		form.Set("customer", p.CustomerID)
	}
	if p.Status != "" {
		form.Set("status", string(p.Status))
	}
	if p.Limit > 0 {
		form.Set("limit", strconv.Itoa(min(p.Limit, maxPage)))
	}
	if p.After != "" {
		form.Set("starting_after", p.After)
	}
	var page struct {
		HasMore bool            `json:"has_more"`
		Data    []stripeInvoice `json:"data"`
	}
	if err := c.do(ctx, call{method: http.MethodGet, path: "/v1/invoices", form: form}, &page); err != nil {
		return nil, false, err
	}
	out := make([]Invoice, 0, len(page.Data))
	for _, inv := range page.Data {
		out = append(out, inv.decode())
	}
	return out, page.HasMore, nil
}

// UnpaidSince returns when the oldest invoice a customer still owes was due, or zero when
// it owes nothing. That is what an [entitlement.Policy] measures from, so access is decided
// by the host's policy for that customer, not by Stripe's subscription status, and a
// customer who pays by invoice, by card or outside Stripe ([Client.MarkPaidOutOfBand]) is
// held to the same rule. Store it for the customer on every invoice event
// ([Event.CustomerID]), and read the stored value at request time.
//
// Only an open invoice is owed. Marking one uncollectible is how a host forgives a debt,
// as Kill Bill leaves a written-off invoice out of what is unpaid, so it no longer counts;
// nor does a void one. Stripe must therefore never mark an invoice uncollectible on its
// own: under "Manage failed payments for subscriptions", set the invoice status for when
// every retry fails to leave the invoice past due, never to mark it uncollectible.
func (c *Client) UnpaidSince(ctx context.Context, customerID string) (time.Time, error) {
	if customerID == "" {
		return time.Time{}, errors.New("stripe: no customer id")
	}
	var oldest time.Time
	after := ""
	for {
		page, more, err := c.Invoices(ctx, InvoiceParams{CustomerID: customerID, Status: InvoiceOpen, After: after, Limit: maxPage})
		if err != nil {
			return time.Time{}, err
		}
		for _, inv := range page {
			if !inv.Due.IsZero() && (oldest.IsZero() || inv.Due.Before(oldest)) {
				oldest = inv.Due
			}
		}
		if !more || len(page) == 0 {
			return oldest, nil
		}
		after = page[len(page)-1].ID
	}
}

// PaidOutOfBandParams is the invoice [Client.MarkPaidOutOfBand] records as paid.
type PaidOutOfBandParams struct {
	InvoiceID string
	// IdempotencyKey should name the host's record of the payment, such as the CRM's entry
	// for the cash or the transfer, so a retry is the same request.
	IdempotencyKey string
}

// MarkPaidOutOfBand records an invoice as paid outside Stripe, such as in cash, by cheque or
// by bank transfer. Stripe charges nothing, stops asking for it, and moves the subscription
// on as if it had been paid.
func (c *Client) MarkPaidOutOfBand(ctx context.Context, p PaidOutOfBandParams) (Invoice, error) {
	if p.InvoiceID == "" {
		return Invoice{}, errors.New("stripe: no invoice id")
	}
	form := url.Values{"paid_out_of_band": {"true"}}
	var out stripeInvoice
	r := call{method: http.MethodPost, path: "/v1/invoices/" + url.PathEscape(p.InvoiceID) + "/pay", form: form, idempotencyKey: p.IdempotencyKey}
	if err := c.do(ctx, r, &out); err != nil {
		return Invoice{}, err
	}
	return out.decode(), nil
}

// AllInvoices returns every invoice of a subscription, newest first, fetched a page at a
// time as the loop asks for them. An error ends it.
func (c *Client) AllInvoices(ctx context.Context, subscription string) iter.Seq2[Invoice, error] {
	return func(yield func(Invoice, error) bool) {
		after := ""
		for {
			page, more, err := c.Invoices(ctx, InvoiceParams{SubscriptionID: subscription, After: after, Limit: maxPage})
			if err != nil {
				yield(Invoice{}, err)
				return
			}
			for _, inv := range page {
				if !yield(inv, nil) {
					return
				}
			}
			if !more || len(page) == 0 {
				return
			}
			after = page[len(page)-1].ID
		}
	}
}
