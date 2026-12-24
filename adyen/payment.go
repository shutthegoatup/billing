package adyen

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// Amount is a sum in a currency's minor units: pence, cents.
type Amount struct {
	// Currency is an ISO 4217 code, such as GBP.
	Currency string `json:"currency"`
	Value    int64  `json:"value"`
}

func (a Amount) check() error {
	if len(a.Currency) != 3 || a.Value < 1 {
		return fmt.Errorf("adyen: amount %d %q is not a currency code and a sum of at least 1", a.Value, a.Currency)
	}
	return nil
}

// checkShopperReference applies Adyen's rule of at least three characters; it must not be
// a name or an email address either, which cannot be checked.
func checkShopperReference(ref string) error {
	if len(ref) < 3 {
		return fmt.Errorf("adyen: shopper reference %q is shorter than 3 characters", ref)
	}
	return nil
}

const (
	recurringSubscription = "Subscription"
	interactionEcommerce  = "Ecommerce"
	interactionContAuth   = "ContAuth"
)

// SessionParams is a checkout session where the shopper pays and their card is stored for
// the payments that follow.
type SessionParams struct {
	// ShopperReference is the tenant the card is stored against, such as its id. It is at
	// least three characters, and never a name or an email address.
	ShopperReference string
	// Reference is this payment's, such as the first invoice's id.
	Reference string
	Amount    Amount
	// ReturnURL is where the shopper comes back to after paying elsewhere, such as at
	// their bank.
	ReturnURL string
	// IdempotencyKey names the host's record of this attempt: the same attempt sent again
	// gets the same session.
	IdempotencyKey string
}

// Session is what Adyen's Drop-in or Components need to show the checkout: its ID and
// Data. It expires at ExpiresAt.
type Session struct {
	ID        string
	Data      string
	ExpiresAt time.Time
}

// CreateSession starts a checkout for a subscription's first payment. The card is stored
// without asking the shopper again, so the host's terms must say it is kept for the
// subscription. The payment's outcome and the stored card's id come in an AUTHORISATION
// notification: see [Notification.StoredPaymentMethodID].
func (c *Client) CreateSession(ctx context.Context, p SessionParams) (Session, error) {
	if err := checkShopperReference(p.ShopperReference); err != nil {
		return Session{}, err
	}
	if err := p.Amount.check(); err != nil {
		return Session{}, err
	}
	if p.Reference == "" || p.ReturnURL == "" {
		return Session{}, errors.New("adyen: a session needs a reference and a return URL")
	}
	body := map[string]any{
		"merchantAccount":          c.MerchantAccount,
		"amount":                   p.Amount,
		"reference":                p.Reference,
		"returnUrl":                p.ReturnURL,
		"shopperReference":         p.ShopperReference,
		"shopperInteraction":       interactionEcommerce,
		"recurringProcessingModel": recurringSubscription,
		"storePaymentMethodMode":   "enabled",
	}
	var out struct {
		ID          string `json:"id"`
		SessionData string `json:"sessionData"`
		ExpiresAt   string `json:"expiresAt"`
	}
	if err := c.do(ctx, call{method: http.MethodPost, path: "/sessions", body: body, idempotencyKey: p.IdempotencyKey}, &out); err != nil {
		return Session{}, err
	}
	expires, _ := time.Parse(time.RFC3339, out.ExpiresAt)
	return Session{ID: out.ID, Data: out.SessionData, ExpiresAt: expires}, nil
}

// ResultCode is what Adyen says became of a payment.
type ResultCode string

// The result codes a charge can end with. Adyen has more, for payments with the shopper
// present.
const (
	ResultAuthorised ResultCode = "Authorised"
	ResultRefused    ResultCode = "Refused"
	ResultError      ResultCode = "Error"
	ResultCancelled  ResultCode = "Cancelled"
	ResultReceived   ResultCode = "Received"
	ResultPending    ResultCode = "Pending"
)

// ChargeParams is a payment taken from a stored card, without the shopper: a renewal.
type ChargeParams struct {
	ShopperReference      string
	StoredPaymentMethodID string
	// Reference is this payment's, such as the invoice's id.
	Reference string
	Amount    Amount
	// ReturnURL is required by Adyen, though a payment without the shopper never sends
	// them anywhere.
	ReturnURL string
	// IdempotencyKey is required: it names this attempt at this charge, such as the
	// invoice and the attempt's number. An attempt that got no answer is sent again with
	// its key; charging again after a refusal is a new attempt with a new key.
	IdempotencyKey string
}

// Payment is a charge Adyen authorised.
type Payment struct {
	PSPReference string
	Amount       Amount
}

// Refusal is a charge that was not authorised: refused by the bank, stopped by an error,
// or wanting the shopper, who is not there. Whether and when to charge again is the
// host's dunning.
type Refusal struct {
	ResultCode   ResultCode
	Reason       string
	ReasonCode   string
	PSPReference string
}

func (r *Refusal) Error() string {
	if r.Reason == "" {
		return fmt.Sprintf("adyen: payment %s", r.ResultCode)
	}
	return fmt.Sprintf("adyen: payment %s: %s", r.ResultCode, r.Reason)
}

// ErrPending is a charge Adyen received and has not decided: its outcome comes in an
// AUTHORISATION notification, under the same PSP reference.
var ErrPending = errors.New("adyen: payment outcome is not known yet")

// Charge takes a payment from a stored card. Only an authorised payment returns a nil
// error. Otherwise the error is a [*Refusal], [ErrPending] with the payment's PSP
// reference, or a failure to get an answer, which [Retryable] judges.
func (c *Client) Charge(ctx context.Context, p ChargeParams) (Payment, error) {
	if err := checkShopperReference(p.ShopperReference); err != nil {
		return Payment{}, err
	}
	if err := p.Amount.check(); err != nil {
		return Payment{}, err
	}
	if p.StoredPaymentMethodID == "" || p.Reference == "" || p.ReturnURL == "" || p.IdempotencyKey == "" {
		return Payment{}, errors.New("adyen: a charge needs a stored payment method, a reference, a return URL and an idempotency key")
	}
	body := map[string]any{
		"merchantAccount":          c.MerchantAccount,
		"amount":                   p.Amount,
		"reference":                p.Reference,
		"returnUrl":                p.ReturnURL,
		"shopperReference":         p.ShopperReference,
		"shopperInteraction":       interactionContAuth,
		"recurringProcessingModel": recurringSubscription,
		"paymentMethod":            map[string]string{"type": "scheme", "storedPaymentMethodId": p.StoredPaymentMethodID},
	}
	var out struct {
		PSPReference      string     `json:"pspReference"`
		ResultCode        ResultCode `json:"resultCode"`
		RefusalReason     string     `json:"refusalReason"`
		RefusalReasonCode string     `json:"refusalReasonCode"`
		Amount            *Amount    `json:"amount"`
	}
	if err := c.do(ctx, call{method: http.MethodPost, path: "/payments", body: body, idempotencyKey: p.IdempotencyKey}, &out); err != nil {
		return Payment{}, err
	}
	payment := Payment{PSPReference: out.PSPReference, Amount: p.Amount}
	if out.Amount != nil {
		payment.Amount = *out.Amount
	}
	switch out.ResultCode {
	case ResultAuthorised:
		return payment, nil
	case ResultReceived, ResultPending:
		return payment, ErrPending
	}
	return Payment{}, &Refusal{ResultCode: out.ResultCode, Reason: out.RefusalReason, ReasonCode: out.RefusalReasonCode, PSPReference: out.PSPReference}
}

// RefundParams is money given back from a captured payment.
type RefundParams struct {
	// PSPReference is the payment's.
	PSPReference string
	Amount       Amount
	Reference    string
	// IdempotencyKey is required: it names the host's record of this refund.
	IdempotencyKey string
}

// Refund asks Adyen to give back some or all of a payment, and returns the refund's own
// PSP reference. Adyen only accepts it here: a REFUND notification under that reference
// says whether it was made.
func (c *Client) Refund(ctx context.Context, p RefundParams) (refundPSPReference string, err error) {
	if err := p.Amount.check(); err != nil {
		return "", err
	}
	if p.PSPReference == "" || p.IdempotencyKey == "" {
		return "", errors.New("adyen: a refund needs the payment's PSP reference and an idempotency key")
	}
	body := map[string]any{"merchantAccount": c.MerchantAccount, "amount": p.Amount}
	if p.Reference != "" {
		body["reference"] = p.Reference
	}
	var out struct {
		PSPReference string `json:"pspReference"`
	}
	path := "/payments/" + url.PathEscape(p.PSPReference) + "/refunds"
	if err := c.do(ctx, call{method: http.MethodPost, path: path, body: body, idempotencyKey: p.IdempotencyKey}, &out); err != nil {
		return "", err
	}
	return out.PSPReference, nil
}

// StoredPaymentMethod is a card, or another method, stored for a shopper.
type StoredPaymentMethod struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	Brand       string `json:"brand"`
	LastFour    string `json:"lastFour"`
	ExpiryMonth string `json:"expiryMonth"`
	ExpiryYear  string `json:"expiryYear"`
}

// StoredPaymentMethods lists what is stored for a shopper.
func (c *Client) StoredPaymentMethods(ctx context.Context, shopperReference string) ([]StoredPaymentMethod, error) {
	if err := checkShopperReference(shopperReference); err != nil {
		return nil, err
	}
	q := url.Values{"shopperReference": {shopperReference}, "merchantAccount": {c.MerchantAccount}}
	var out struct {
		StoredPaymentMethods []StoredPaymentMethod `json:"storedPaymentMethods"`
	}
	if err := c.do(ctx, call{method: http.MethodGet, path: "/storedPaymentMethods", query: q}, &out); err != nil {
		return nil, err
	}
	return out.StoredPaymentMethods, nil
}

// DeleteStoredPaymentMethod removes a stored method, which can then no longer be charged.
func (c *Client) DeleteStoredPaymentMethod(ctx context.Context, shopperReference, id string) error {
	if err := checkShopperReference(shopperReference); err != nil {
		return err
	}
	if id == "" {
		return errors.New("adyen: no stored payment method id")
	}
	q := url.Values{"shopperReference": {shopperReference}, "merchantAccount": {c.MerchantAccount}}
	return c.do(ctx, call{method: http.MethodDelete, path: "/storedPaymentMethods/" + url.PathEscape(id), query: q}, nil)
}
