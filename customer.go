package billing

import (
	"context"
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
	if err := c.do(ctx, http.MethodPost, "/v1/customers", form, p.IdempotencyKey, &out); err != nil {
		return "", err
	}
	return out.ID, nil
}

// PortalURL returns a customer portal session for the customer, who comes back to
// returnURL.
func (c *Client) PortalURL(ctx context.Context, customer, returnURL string) (string, error) {
	return c.portal(ctx, url.Values{"customer": {customer}, "return_url": {returnURL}})
}

// CardUpdateURL returns a customer portal session that only takes a new card, which later
// invoices are charged to, and then sends the customer back to returnURL.
func (c *Client) CardUpdateURL(ctx context.Context, customer, returnURL string) (string, error) {
	return c.portal(ctx, url.Values{
		"customer":                          {customer},
		"return_url":                        {returnURL},
		"flow_data[type]":                   {"payment_method_update"},
		"flow_data[after_completion][type]": {"redirect"},
		"flow_data[after_completion][redirect][return_url]": {returnURL},
	})
}

func (c *Client) portal(ctx context.Context, form url.Values) (string, error) {
	var out struct {
		URL string `json:"url"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/billing_portal/sessions", form, "", &out); err != nil {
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
// unit, whether or not it is paid yet.
type Invoice struct {
	ID          string
	Status      InvoiceStatus
	Amount      int64
	Currency    string
	HostedURL   string
	PDFURL      string
	Created     time.Time
	PeriodStart time.Time
	PeriodEnd   time.Time
}

const maxPage = 100

// InvoiceParams is the page of a subscription's invoices [Client.Invoices] asks for.
type InvoiceParams struct {
	Subscription string
	// After is the id of the invoice the previous page ended on, or empty for the first.
	After string
	// Limit is at most 100. Zero leaves it to Stripe's default, 10.
	Limit int
}

// Invoices returns a page of a subscription's invoices, newest first, and whether more
// follow.
func (c *Client) Invoices(ctx context.Context, p InvoiceParams) ([]Invoice, bool, error) {
	form := url.Values{"subscription": {p.Subscription}}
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
	if err := c.do(ctx, http.MethodGet, "/v1/invoices", form, "", &page); err != nil {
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
			page, more, err := c.Invoices(ctx, InvoiceParams{Subscription: subscription, After: after, Limit: maxPage})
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
