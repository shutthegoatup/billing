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
	// PeriodStart and PeriodEnd are when items could be added to the invoice, as Stripe
	// has them, not the service it bills for: for a subscription's invoice that is the
	// period before. The service period is on the invoice's lines.
	PeriodStart time.Time
	PeriodEnd   time.Time
}

const maxPage = 100

// InvoiceParams is the page of a subscription's invoices [Client.Invoices] asks for.
type InvoiceParams struct {
	SubscriptionID string
	// After is the id of the invoice the previous page ended on, or empty for the first.
	After string
	// Limit is how many to return: zero leaves it to Stripe's default, 10, and more than
	// 100 is 100.
	Limit int
}

// Invoices returns a page of a subscription's invoices, newest first, and whether more
// follow.
func (c *Client) Invoices(ctx context.Context, p InvoiceParams) (invoices []Invoice, more bool, err error) {
	// Without it Stripe lists every customer's invoices.
	if p.SubscriptionID == "" {
		return nil, false, errors.New("stripe: no subscription id")
	}
	form := url.Values{"subscription": {p.SubscriptionID}}
	if p.Limit > 0 {
		form.Set("limit", strconv.Itoa(min(p.Limit, maxPage)))
	}
	if p.After != "" {
		form.Set("starting_after", p.After)
	}
	var page struct {
		HasMore bool `json:"has_more"`
		Data    []struct {
			ID          string        `json:"id"`
			Status      InvoiceStatus `json:"status"`
			Total       int64         `json:"total"`
			Currency    string        `json:"currency"`
			HostedURL   string        `json:"hosted_invoice_url"`
			PDF         string        `json:"invoice_pdf"`
			Created     int64         `json:"created"`
			PeriodStart int64         `json:"period_start"`
			PeriodEnd   int64         `json:"period_end"`
		} `json:"data"`
	}
	if err := c.do(ctx, call{method: http.MethodGet, path: "/v1/invoices", form: form}, &page); err != nil {
		return nil, false, err
	}
	out := make([]Invoice, 0, len(page.Data))
	for _, inv := range page.Data {
		out = append(out, Invoice{
			ID:          inv.ID,
			Status:      inv.Status,
			Amount:      inv.Total,
			Currency:    strings.ToUpper(inv.Currency),
			HostedURL:   inv.HostedURL,
			PDFURL:      inv.PDF,
			Created:     unixTime(inv.Created),
			PeriodStart: unixTime(inv.PeriodStart),
			PeriodEnd:   unixTime(inv.PeriodEnd),
		})
	}
	return out, page.HasMore, nil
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
