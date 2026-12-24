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

// NewCustomer is what [Client.CreateCustomer] asks Stripe for.
type NewCustomer struct {
	Name     string
	Email    string
	Metadata map[string]string
	// IdempotencyKey should be the host's tenant id, so a retry cannot create a second
	// customer.
	IdempotencyKey string
}

// CreateCustomer returns the new customer's id.
func (c *Client) CreateCustomer(ctx context.Context, p NewCustomer) (string, error) {
	form := url.Values{"name": {p.Name}}
	if p.Email != "" {
		form.Set("email", p.Email)
	}
	setMetadata(form, p.Metadata)
	var out struct {
		ID string `json:"id"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/customers", form, p.IdempotencyKey, &out); err != nil {
		return "", err
	}
	return out.ID, nil
}

// PortalURL is a customer portal session for the customer, who comes back to returnURL.
// With cardOnly the portal only takes a new card, which later invoices are charged to.
func (c *Client) PortalURL(ctx context.Context, customer, returnURL string, cardOnly bool) (string, error) {
	form := url.Values{"customer": {customer}, "return_url": {returnURL}}
	if cardOnly {
		form.Set("flow_data[type]", "payment_method_update")
		form.Set("flow_data[after_completion][type]", "redirect")
		form.Set("flow_data[after_completion][redirect][return_url]", returnURL)
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/billing_portal/sessions", form, "", &out); err != nil {
		return "", err
	}
	return out.URL, nil
}

// Invoice is an invoice as Stripe has it. Amount is its total in the currency's minor
// unit, whether or not it is paid yet.
type Invoice struct {
	ID         string
	Status     string
	Amount     int64
	Currency   string
	HostedURL  string
	PDF        string
	Created    time.Time
	PeriodFrom time.Time
	PeriodTo   time.Time
}

const maxPage = 100

// Invoices is a page of a subscription's invoices, newest first, after the invoice id the
// previous page ended on, and whether more follow.
func (c *Client) Invoices(ctx context.Context, subscription, after string, limit int) ([]Invoice, bool, error) {
	form := url.Values{
		"subscription": {subscription},
		"limit":        {strconv.Itoa(max(1, min(limit, maxPage)))},
	}
	if after != "" {
		form.Set("starting_after", after)
	}
	var page struct {
		HasMore bool `json:"has_more"`
		Data    []struct {
			ID          string `json:"id"`
			Status      string `json:"status"`
			Total       int64  `json:"total"`
			Currency    string `json:"currency"`
			HostedURL   string `json:"hosted_invoice_url"`
			PDF         string `json:"invoice_pdf"`
			Created     int64  `json:"created"`
			PeriodStart int64  `json:"period_start"`
			PeriodEnd   int64  `json:"period_end"`
		} `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/invoices", form, "", &page); err != nil {
		return nil, false, err
	}
	out := make([]Invoice, 0, len(page.Data))
	for _, inv := range page.Data {
		out = append(out, Invoice{
			ID:         inv.ID,
			Status:     inv.Status,
			Amount:     inv.Total,
			Currency:   strings.ToUpper(inv.Currency),
			HostedURL:  inv.HostedURL,
			PDF:        inv.PDF,
			Created:    time.Unix(inv.Created, 0).UTC(),
			PeriodFrom: time.Unix(inv.PeriodStart, 0).UTC(),
			PeriodTo:   time.Unix(inv.PeriodEnd, 0).UTC(),
		})
	}
	return out, page.HasMore, nil
}

// AllInvoices is every invoice of a subscription, newest first, fetched a page at a time
// as the loop asks for them. An error ends it.
func (c *Client) AllInvoices(ctx context.Context, subscription string) iter.Seq2[Invoice, error] {
	return func(yield func(Invoice, error) bool) {
		after := ""
		for {
			page, more, err := c.Invoices(ctx, subscription, after, maxPage)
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
