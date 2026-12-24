package adyen

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func charge() ChargeParams {
	return ChargeParams{
		ShopperReference: "org:42", StoredPaymentMethodID: "8416038790273850", Reference: "inv_7",
		Amount: Amount{Currency: "GBP", Value: 2500}, ReturnURL: "https://app.example/return",
		IdempotencyKey: "charge:inv_7:1",
	}
}

func TestAChargeIsMadeWithoutTheShopperAsASubscription(t *testing.T) {
	c, got := adyenServer(t, 200, `{"pspReference":"psp_1","resultCode":"Authorised","amount":{"currency":"GBP","value":2500}}`)
	p, err := c.Charge(t.Context(), charge())
	if err != nil {
		t.Fatal(err)
	}
	if p != (Payment{PSPReference: "psp_1", Amount: Amount{"GBP", 2500}}) {
		t.Errorf("payment = %+v", p)
	}
	want := map[string]any{
		"merchantAccount":          "Acme_ECOM",
		"amount":                   map[string]any{"currency": "GBP", "value": 2500.0},
		"reference":                "inv_7",
		"returnUrl":                "https://app.example/return",
		"shopperReference":         "org:42",
		"shopperInteraction":       "ContAuth",
		"recurringProcessingModel": "Subscription",
		"paymentMethod":            map[string]any{"type": "scheme", "storedPaymentMethodId": "8416038790273850"},
	}
	if got.method != "POST" || got.path != "/payments" || !reflect.DeepEqual(got.body, want) {
		t.Errorf("%s %s %v", got.method, got.path, got.body)
	}
	if got.header.Get("Idempotency-Key") != "charge:inv_7:1" || got.header.Get("Content-Type") != "application/json" {
		t.Errorf("headers = %v", got.header)
	}
}

func TestOnlyAnAuthorisedChargeIsPaid(t *testing.T) {
	cases := map[string]struct {
		body    string
		pending bool
		refusal *Refusal
	}{
		"refused": {body: `{"pspReference":"psp_2","resultCode":"Refused","refusalReason":"Not enough balance","refusalReasonCode":"51"}`,
			refusal: &Refusal{ResultCode: ResultRefused, Reason: "Not enough balance", ReasonCode: "51", PSPReference: "psp_2"}},
		"an error":                 {body: `{"resultCode":"Error","refusalReason":"Acquirer Error"}`, refusal: &Refusal{ResultCode: ResultError, Reason: "Acquirer Error"}},
		"cancelled":                {body: `{"resultCode":"Cancelled"}`, refusal: &Refusal{ResultCode: ResultCancelled}},
		"wanting the shopper":      {body: `{"resultCode":"RedirectShopper"}`, refusal: &Refusal{ResultCode: "RedirectShopper"}},
		"partly authorised":        {body: `{"resultCode":"PartiallyAuthorised"}`, refusal: &Refusal{ResultCode: "PartiallyAuthorised"}},
		"no result code":           {body: `{"pspReference":"psp_3"}`, refusal: &Refusal{PSPReference: "psp_3"}},
		"received, not decided":    {body: `{"pspReference":"psp_4","resultCode":"Received"}`, pending: true},
		"pending, not yet decided": {body: `{"pspReference":"psp_5","resultCode":"Pending"}`, pending: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c, _ := adyenServer(t, 200, tc.body)
			p, err := c.Charge(t.Context(), charge())
			if tc.pending {
				if !errors.Is(err, ErrPending) || p.PSPReference == "" {
					t.Errorf("err = %v, payment %+v", err, p)
				}
				return
			}
			r, ok := errors.AsType[*Refusal](err)
			if !ok || *r != *tc.refusal || p != (Payment{}) {
				t.Errorf("err = %#v, payment %+v", err, p)
			}
		})
	}
}

func TestARefusalSaysWhy(t *testing.T) {
	if got := (&Refusal{ResultCode: ResultRefused, Reason: "Expired Card"}).Error(); got != "adyen: payment Refused: Expired Card" {
		t.Error(got)
	}
	if got := (&Refusal{ResultCode: ResultCancelled}).Error(); got != "adyen: payment Cancelled" {
		t.Error(got)
	}
}

func TestAChargeIsRefusedBeforeAdyenIsAskedWhenIncomplete(t *testing.T) {
	cases := map[string]func(*ChargeParams){
		"no idempotency key":     func(p *ChargeParams) { p.IdempotencyKey = "" },
		"no stored method":       func(p *ChargeParams) { p.StoredPaymentMethodID = "" },
		"no reference":           func(p *ChargeParams) { p.Reference = "" },
		"no return URL":          func(p *ChargeParams) { p.ReturnURL = "" },
		"a short shopper":        func(p *ChargeParams) { p.ShopperReference = "ab" },
		"no currency":            func(p *ChargeParams) { p.Amount.Currency = "" },
		"a negative sum":         func(p *ChargeParams) { p.Amount.Value = -1 },
		"nothing to charge":      func(p *ChargeParams) { p.Amount.Value = 0 },
		"a currency of 4 letter": func(p *ChargeParams) { p.Amount.Currency = "GBPX" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			c, got := adyenServer(t, 200, `{"resultCode":"Authorised"}`)
			p := charge()
			change(&p)
			if _, err := c.Charge(t.Context(), p); err == nil || got.method != "" {
				t.Errorf("err = %v, sent %s", err, got.method)
			}
		})
	}
}

func TestTheSmallestChargeAndShopperAreAllowed(t *testing.T) {
	c, _ := adyenServer(t, 200, `{"resultCode":"Authorised"}`)
	p := charge()
	p.ShopperReference, p.Amount.Value = "abc", 1
	if _, err := c.Charge(t.Context(), p); err != nil {
		t.Error(err)
	}
}

func TestASessionStoresTheCardForASubscription(t *testing.T) {
	c, got := adyenServer(t, 201, `{"id":"CS1","sessionData":"Ab02b4c0!","expiresAt":"2026-12-24T18:00:00+00:00","amount":{"currency":"GBP","value":2500}}`)
	s, err := c.CreateSession(t.Context(), SessionParams{ShopperReference: "org:42", Reference: "inv_1", Amount: Amount{"GBP", 2500}, ReturnURL: "https://app/r", IdempotencyKey: "session:a1"})
	if err != nil {
		t.Fatal(err)
	}
	if s.ID != "CS1" || s.Data != "Ab02b4c0!" || !s.ExpiresAt.Equal(time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC)) {
		t.Errorf("session = %+v", s)
	}
	b := got.body
	if got.path != "/sessions" || b["shopperInteraction"] != "Ecommerce" || b["recurringProcessingModel"] != "Subscription" ||
		b["storePaymentMethodMode"] != "enabled" || b["shopperReference"] != "org:42" || b["merchantAccount"] != "Acme_ECOM" ||
		b["returnUrl"] != "https://app/r" || b["reference"] != "inv_1" {
		t.Errorf("%s %v", got.path, b)
	}
	if got.header.Get("Idempotency-Key") != "session:a1" {
		t.Errorf("headers = %v", got.header)
	}
}

func TestASessionIsRefusedBeforeAdyenIsAskedWhenIncomplete(t *testing.T) {
	for name, p := range map[string]SessionParams{
		"no reference":    {ShopperReference: "org:42", Amount: Amount{"GBP", 1}, ReturnURL: "https://app/r"},
		"no return URL":   {ShopperReference: "org:42", Reference: "r", Amount: Amount{"GBP", 1}},
		"a short shopper": {ShopperReference: "o", Reference: "r", Amount: Amount{"GBP", 1}, ReturnURL: "https://app/r"},
		"no currency":     {ShopperReference: "org:42", Reference: "r", Amount: Amount{Value: 1}, ReturnURL: "https://app/r"},
	} {
		t.Run(name, func(t *testing.T) {
			c, got := adyenServer(t, 201, `{}`)
			if _, err := c.CreateSession(t.Context(), p); err == nil || got.method != "" {
				t.Errorf("err = %v, sent %s", err, got.method)
			}
		})
	}
}

func TestARefundNamesThePayment(t *testing.T) {
	c, got := adyenServer(t, 201, `{"pspReference":"psp_r","paymentPspReference":"psp/1","status":"received"}`)
	ref, err := c.Refund(t.Context(), RefundParams{PSPReference: "psp/1", Amount: Amount{"GBP", 500}, Reference: "credit_1", IdempotencyKey: "refund:credit_1"})
	if err != nil || ref != "psp_r" {
		t.Fatalf("%q, %v", ref, err)
	}
	if got.path != "/payments/psp%2F1/refunds" || got.body["reference"] != "credit_1" || got.body["merchantAccount"] != "Acme_ECOM" {
		t.Errorf("%s %v", got.path, got.body)
	}
	if _, err := c.Refund(t.Context(), RefundParams{PSPReference: "psp_1", Amount: Amount{"GBP", 500}, IdempotencyKey: "refund:2"}); err != nil {
		t.Fatal(err)
	}
	if _, has := got.body["reference"]; has {
		t.Errorf("an empty reference was sent: %v", got.body)
	}
	for name, p := range map[string]RefundParams{
		"no key":     {PSPReference: "psp_1", Amount: Amount{"GBP", 500}},
		"no payment": {Amount: Amount{"GBP", 500}, IdempotencyKey: "k"},
		"no amount":  {PSPReference: "psp_1", IdempotencyKey: "k"},
	} {
		if _, err := c.Refund(t.Context(), p); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestStoredPaymentMethodsAreAShoppers(t *testing.T) {
	c, got := adyenServer(t, 200, `{"merchantAccount":"Acme_ECOM","shopperReference":"org:42","storedPaymentMethods":[{"id":"pm_1","type":"scheme","brand":"visa","lastFour":"1111","expiryMonth":"03","expiryYear":"2030","holderName":"A Person"}]}`)
	methods, err := c.StoredPaymentMethods(t.Context(), "org:42")
	if err != nil {
		t.Fatal(err)
	}
	if want := []StoredPaymentMethod{{ID: "pm_1", Type: "scheme", Brand: "visa", LastFour: "1111", ExpiryMonth: "03", ExpiryYear: "2030"}}; !reflect.DeepEqual(methods, want) {
		t.Errorf("methods = %+v", methods)
	}
	if got.method != "GET" || got.path != "/storedPaymentMethods" || got.query != "merchantAccount=Acme_ECOM&shopperReference=org%3A42" {
		t.Errorf("%s %s?%s", got.method, got.path, got.query)
	}
	if _, err := c.StoredPaymentMethods(t.Context(), ""); err == nil {
		t.Error("a list for no shopper was asked for")
	}
}

func TestDeletingAStoredPaymentMethod(t *testing.T) {
	c, got := adyenServer(t, 204, ``)
	if err := c.DeleteStoredPaymentMethod(t.Context(), "org:42", "pm/1"); err != nil {
		t.Fatal(err)
	}
	if got.method != "DELETE" || got.path != "/storedPaymentMethods/pm%2F1" || got.query != "merchantAccount=Acme_ECOM&shopperReference=org%3A42" {
		t.Errorf("%s %s?%s", got.method, got.path, got.query)
	}
	if err := c.DeleteStoredPaymentMethod(t.Context(), "org:42", ""); err == nil {
		t.Error("no id was sent")
	}
	if err := c.DeleteStoredPaymentMethod(t.Context(), "", "pm_1"); err == nil {
		t.Error("no shopper was sent")
	}
}
