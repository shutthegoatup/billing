package adyen_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"

	"github.com/shutthegoatup/billing/adyen"
)

func ExampleClient_Charge() {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"pspReference":"QFQTPCQ8HXSKGK82","resultCode":"Refused","refusalReason":"Expired Card"}`)
	}))
	defer api.Close()
	c := &adyen.Client{APIKey: "AQE…", MerchantAccount: "Acme_ECOM", BaseURL: api.URL}

	_, err := c.Charge(context.Background(), adyen.ChargeParams{
		ShopperReference: "org:42", StoredPaymentMethodID: "8416038790273850",
		Reference: "inv_7", Amount: adyen.Amount{Currency: "GBP", Value: 2500},
		ReturnURL: "https://app.example/billing", IdempotencyKey: "charge:inv_7:1",
	})
	if r, ok := errors.AsType[*adyen.Refusal](err); ok {
		fmt.Println("not paid:", r.Reason)
	}
	// Output: not paid: Expired Card
}

func ExampleWebhook_Parse() {
	body := []byte(`{"live":"false","notificationItems":[{"NotificationRequestItem":{
		"additionalData":{"hmacSignature":"ipnxGCaUZ4l8TUW75a71/ghd2Fe5ffvX0pV4TLTntIc="},
		"amount":{"currency":"EUR","value":1000},"eventCode":"EVENT","eventDate":"1970-01-01T00:00:00Z",
		"merchantAccountCode":"merchantAccount","merchantReference":"reference",
		"originalReference":"originalReference","paymentMethod":"VISA",
		"pspReference":"pspReference","reason":"reason","success":"true"}}]}`)
	hook := adyen.Webhook{HMACKeys: []string{"DFB1EB5485895CFA84146406857104ABB4CBCABDC8AAF103A624C8F6A3EAAB00"}}

	notifications, err := hook.Parse(body)
	if err != nil {
		fmt.Println("401:", err)
		return
	}
	for _, n := range notifications {
		fmt.Println(n.EventCode, n.PSPReference, n.Success, n.Amount.Value, n.Amount.Currency)
	}
	// The host answers 200 with the body [accepted].
	// Output: EVENT pspReference true 1000 EUR
}
