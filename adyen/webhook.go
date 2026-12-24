package adyen

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrNoKey is a [Webhook] without an HMAC key, or with one that is not hex.
	ErrNoKey = errors.New("adyen: webhook: an HMAC key is missing or not hex")
	// ErrNoSignature is a notification without an hmacSignature.
	ErrNoSignature = errors.New("adyen: webhook: a notification has no signature")
	// ErrBadSignature is a notification whose signature matches none of the keys.
	ErrBadSignature = errors.New("adyen: webhook: a signature does not match")
)

// Webhook verifies Adyen's standard notifications: payments, refunds, chargebacks.
//
// Each notification is signed on its own, and none carries the time it was signed, so a
// notification that was once delivered can be delivered again by whoever holds it: Adyen
// does the same when an answer is lost. The host makes a notification count once, keyed
// by its PSP reference, event code and success, and keeps the endpoint behind HTTPS and
// the basic authentication the Customer Area sets.
type Webhook struct {
	// HMACKeys are the webhook's keys from the Customer Area, in hex. During a change of
	// key, list both.
	HMACKeys []string
}

// EventCode is what a notification is about.
type EventCode string

// The event codes a subscription's payments send. Adyen has more.
const (
	EventAuthorisation EventCode = "AUTHORISATION"
	EventCapture       EventCode = "CAPTURE"
	EventRefund        EventCode = "REFUND"
	EventRefundFailed  EventCode = "REFUND_FAILED"
	EventChargeback    EventCode = "CHARGEBACK"
	EventCancellation  EventCode = "CANCELLATION"
)

// Notification is one verified event.
type Notification struct {
	EventCode EventCode
	// Success is whether what EventCode names happened: an AUTHORISATION that is not a
	// success is a refused payment.
	Success           bool
	PSPReference      string
	OriginalReference string
	MerchantAccount   string
	MerchantReference string
	Amount            Amount
	Reason            string
	PaymentMethod     string
	// EventDate is the zero time when Adyen's is missing or unreadable: it is not signed,
	// so it is not worth refusing a notification over.
	EventDate time.Time
	Live      bool
	// AdditionalData holds the string values Adyen added, such as
	// tokenization.storedPaymentMethodId.
	AdditionalData map[string]string
}

// StoredPaymentMethodID is the card a payment stored, from an AUTHORISATION of a session's
// first payment, or "" when Adyen did not say. [Client.StoredPaymentMethods] lists them
// whether or not it did.
func (n Notification) StoredPaymentMethodID() string {
	if id := n.AdditionalData["tokenization.storedPaymentMethodId"]; id != "" {
		return id
	}
	return n.AdditionalData["recurring.recurringDetailReference"]
}

// item is a NotificationRequestItem as Adyen sends it, with success and the amount's value
// kept as signed.
type item struct {
	AdditionalData      map[string]any `json:"additionalData"`
	Amount              Amount         `json:"amount"`
	EventCode           string         `json:"eventCode"`
	EventDate           string         `json:"eventDate"`
	MerchantAccountCode string         `json:"merchantAccountCode"`
	MerchantReference   string         `json:"merchantReference"`
	OriginalReference   string         `json:"originalReference"`
	PaymentMethod       string         `json:"paymentMethod"`
	PSPReference        string         `json:"pspReference"`
	Reason              string         `json:"reason"`
	Success             string         `json:"success"`
}

// signed is the string Adyen signs: eight fields, joined with colons.
func (it item) signed() string {
	return strings.Join([]string{
		it.PSPReference, it.OriginalReference, it.MerchantAccountCode, it.MerchantReference,
		strconv.FormatInt(it.Amount.Value, 10), it.Amount.Currency, it.EventCode, it.Success,
	}, ":")
}

// Parse reads a body Adyen posted and verifies every notification in it. It returns them
// all, or an error and none: a batch with one bad signature is refused whole, and Adyen
// sends it again. The host answers a nil error with 200 and the body "[accepted]".
func (w Webhook) Parse(body []byte) ([]Notification, error) {
	keys := make([][]byte, 0, len(w.HMACKeys))
	for _, k := range w.HMACKeys {
		key, err := hex.DecodeString(k)
		if err != nil || len(key) == 0 {
			return nil, ErrNoKey
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return nil, ErrNoKey
	}
	var batch struct {
		Live  string `json:"live"`
		Items []struct {
			Item item `json:"NotificationRequestItem"`
		} `json:"notificationItems"`
	}
	if err := json.Unmarshal(body, &batch); err != nil {
		return nil, fmt.Errorf("adyen: webhook: %w", err)
	}
	out := make([]Notification, 0, len(batch.Items))
	for _, wrapped := range batch.Items {
		it := wrapped.Item
		if err := verify(it, keys); err != nil {
			return nil, err
		}
		n := Notification{
			EventCode:         EventCode(it.EventCode),
			Success:           it.Success == "true",
			PSPReference:      it.PSPReference,
			OriginalReference: it.OriginalReference,
			MerchantAccount:   it.MerchantAccountCode,
			MerchantReference: it.MerchantReference,
			Amount:            it.Amount,
			Reason:            it.Reason,
			PaymentMethod:     it.PaymentMethod,
			Live:              batch.Live == "true",
			AdditionalData:    map[string]string{},
		}
		n.EventDate, _ = time.Parse(time.RFC3339, it.EventDate)
		for k, v := range it.AdditionalData {
			if s, ok := v.(string); ok && k != "hmacSignature" {
				n.AdditionalData[k] = s
			}
		}
		out = append(out, n)
	}
	return out, nil
}

func verify(it item, keys [][]byte) error {
	sig, _ := it.AdditionalData["hmacSignature"].(string)
	if sig == "" {
		return ErrNoSignature
	}
	got, err := base64.StdEncoding.DecodeString(sig)
	if err != nil {
		return ErrBadSignature
	}
	signed := []byte(it.signed())
	for _, key := range keys {
		mac := hmac.New(sha256.New, key)
		mac.Write(signed)
		if hmac.Equal(got, mac.Sum(nil)) {
			return nil
		}
	}
	return ErrBadSignature
}
