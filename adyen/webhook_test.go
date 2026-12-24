package adyen

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// The key, item and signature are from the tests of Adyen's own Go library
// (github.com/adyen/adyen-go-api-library, src/hmacvalidator), so they check this package
// against Adyen's reading of the scheme, not against itself.
const (
	adyenKey       = "DFB1EB5485895CFA84146406857104ABB4CBCABDC8AAF103A624C8F6A3EAAB00"
	adyenSignature = "ipnxGCaUZ4l8TUW75a71/ghd2Fe5ffvX0pV4TLTntIc="
)

func adyenItem() map[string]any {
	return map[string]any{
		"additionalData":      map[string]any{"hmacSignature": adyenSignature},
		"amount":              map[string]any{"currency": "EUR", "value": 1000},
		"eventCode":           "EVENT",
		"eventDate":           "1970-01-01T00:00:00Z",
		"merchantAccountCode": "merchantAccount",
		"merchantReference":   "reference",
		"originalReference":   "originalReference",
		"paymentMethod":       "VISA",
		"pspReference":        "pspReference",
		"reason":              "reason",
		"success":             "true",
	}
}

func batch(t *testing.T, live string, items ...map[string]any) []byte {
	t.Helper()
	wrapped := make([]map[string]any, len(items))
	for i, it := range items {
		wrapped[i] = map[string]any{"NotificationRequestItem": it}
	}
	b, err := json.Marshal(map[string]any{"live": live, "notificationItems": wrapped})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// sign signs an item with key as Adyen does.
func sign(t *testing.T, key string, it map[string]any) {
	t.Helper()
	b, _ := json.Marshal(it)
	var parsed item
	if err := json.Unmarshal(b, &parsed); err != nil {
		t.Fatal(err)
	}
	k, _ := hex.DecodeString(key)
	mac := hmac.New(sha256.New, k)
	mac.Write([]byte(parsed.signed()))
	ad, _ := it["additionalData"].(map[string]any)
	if ad == nil {
		ad = map[string]any{}
		it["additionalData"] = ad
	}
	ad["hmacSignature"] = base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func TestAdyensOwnNotificationVerifies(t *testing.T) {
	got, err := Webhook{HMACKeys: []string{adyenKey}}.Parse(batch(t, "false", adyenItem()))
	if err != nil {
		t.Fatal(err)
	}
	want := Notification{
		EventCode: "EVENT", Success: true, PSPReference: "pspReference", OriginalReference: "originalReference",
		MerchantAccount: "merchantAccount", MerchantReference: "reference", Amount: Amount{"EUR", 1000},
		Reason: "reason", PaymentMethod: "VISA", EventDate: time.Unix(0, 0).UTC(), AdditionalData: map[string]string{},
	}
	if len(got) != 1 || !got[0].EventDate.Equal(want.EventDate) {
		t.Fatalf("got %+v", got)
	}
	got[0].EventDate = want.EventDate
	if g := got[0]; g.EventCode != want.EventCode || g.Success != want.Success || g.PSPReference != want.PSPReference ||
		g.OriginalReference != want.OriginalReference || g.MerchantAccount != want.MerchantAccount ||
		g.MerchantReference != want.MerchantReference || g.Amount != want.Amount || g.Reason != want.Reason ||
		g.PaymentMethod != want.PaymentMethod || g.Live || len(g.AdditionalData) != 0 {
		t.Errorf("got %+v", g)
	}
}

func TestEverySignedFieldIsSigned(t *testing.T) {
	changes := map[string]func(map[string]any){
		"pspReference":        func(it map[string]any) { it["pspReference"] = "other" },
		"originalReference":   func(it map[string]any) { it["originalReference"] = "other" },
		"merchantAccountCode": func(it map[string]any) { it["merchantAccountCode"] = "other" },
		"merchantReference":   func(it map[string]any) { it["merchantReference"] = "other" },
		"amount value":        func(it map[string]any) { it["amount"] = map[string]any{"currency": "EUR", "value": 1001} },
		"amount currency":     func(it map[string]any) { it["amount"] = map[string]any{"currency": "GBP", "value": 1000} },
		"eventCode":           func(it map[string]any) { it["eventCode"] = "REFUND" },
		"success":             func(it map[string]any) { it["success"] = "false" },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			it := adyenItem()
			change(it)
			if _, err := (Webhook{HMACKeys: []string{adyenKey}}).Parse(batch(t, "false", it)); !errors.Is(err, ErrBadSignature) {
				t.Errorf("err = %v", err)
			}
		})
	}
}

func TestABatchWithOneBadItemIsRefusedWhole(t *testing.T) {
	unsigned := adyenItem()
	unsigned["additionalData"] = map[string]any{}
	forged := adyenItem()
	forged["pspReference"] = "forged"
	notBase64 := adyenItem()
	notBase64["additionalData"] = map[string]any{"hmacSignature": "%%%"}
	cases := map[string]struct {
		item map[string]any
		want error
	}{
		"unsigned":                  {unsigned, ErrNoSignature},
		"forged":                    {forged, ErrBadSignature},
		"a signature not in base64": {notBase64, ErrBadSignature},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := Webhook{HMACKeys: []string{adyenKey}}.Parse(batch(t, "false", adyenItem(), tc.item))
			if !errors.Is(err, tc.want) || got != nil {
				t.Errorf("got %v, %v", got, err)
			}
		})
	}
}

func TestAnyOfTheKeysVerifies(t *testing.T) {
	next := "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
	it := adyenItem()
	sign(t, next, it)
	if _, err := (Webhook{HMACKeys: []string{adyenKey}}).Parse(batch(t, "false", it)); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("the old key alone: %v", err)
	}
	got, err := Webhook{HMACKeys: []string{adyenKey, next}}.Parse(batch(t, "false", adyenItem(), it))
	if err != nil || len(got) != 2 {
		t.Errorf("got %d, %v", len(got), err)
	}
}

func TestAWebhookNeedsAKeyInHex(t *testing.T) {
	body := batch(t, "false", adyenItem())
	for name, keys := range map[string][]string{
		"none":         nil,
		"empty":        {""},
		"not hex":      {"not hex"},
		"one bad of 2": {adyenKey, "zz"},
	} {
		if _, err := (Webhook{HMACKeys: keys}).Parse(body); !errors.Is(err, ErrNoKey) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// TestAnEmptyKeyIsNotAKey guards against a signature anyone can make without a key.
func TestAnEmptyKeyIsNotAKey(t *testing.T) {
	it := adyenItem()
	mac := hmac.New(sha256.New, nil)
	mac.Write([]byte("pspReference:originalReference:merchantAccount:reference:1000:EUR:EVENT:true"))
	it["additionalData"] = map[string]any{"hmacSignature": base64.StdEncoding.EncodeToString(mac.Sum(nil))}
	if _, err := (Webhook{HMACKeys: []string{""}}).Parse(batch(t, "false", it)); !errors.Is(err, ErrNoKey) {
		t.Errorf("err = %v", err)
	}
}

func TestANotificationCarriesWhatAdyenAdded(t *testing.T) {
	it := adyenItem()
	it["eventCode"] = "AUTHORISATION"
	it["success"] = "false"
	it["additionalData"] = map[string]any{
		"tokenization.storedPaymentMethodId": "pm_new",
		"recurring.recurringDetailReference": "pm_old",
		"aNumber":                            7,
	}
	sign(t, adyenKey, it)
	got, err := Webhook{HMACKeys: []string{adyenKey}}.Parse(batch(t, "true", it))
	if err != nil {
		t.Fatal(err)
	}
	n := got[0]
	if n.EventCode != EventAuthorisation || n.Success || !n.Live || n.StoredPaymentMethodID() != "pm_new" {
		t.Errorf("got %+v", n)
	}
	if _, has := n.AdditionalData["hmacSignature"]; has || len(n.AdditionalData) != 2 {
		t.Errorf("additional data = %v", n.AdditionalData)
	}
	delete(n.AdditionalData, "tokenization.storedPaymentMethodId")
	if n.StoredPaymentMethodID() != "pm_old" {
		t.Error("the older field is not read")
	}
	if (Notification{}).StoredPaymentMethodID() != "" {
		t.Error("a notification without one names one")
	}
}

func TestAnUnreadableEventDateIsTheZeroTime(t *testing.T) {
	it := adyenItem()
	it["eventDate"] = "yesterday"
	got, err := Webhook{HMACKeys: []string{adyenKey}}.Parse(batch(t, "false", it))
	if err != nil || !got[0].EventDate.IsZero() {
		t.Errorf("got %v, %v", got, err)
	}
}

func TestABodyThatIsNotABatch(t *testing.T) {
	w := Webhook{HMACKeys: []string{adyenKey}}
	if _, err := w.Parse([]byte(`{"notificationItems":`)); err == nil {
		t.Error("broken JSON was read")
	}
	got, err := w.Parse([]byte(`{"live":"false","notificationItems":[]}`))
	if err != nil || len(got) != 0 {
		t.Errorf("an empty batch: %v, %v", got, err)
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(`{"live":"false","notificationItems":[]}`))
	b, _ := json.Marshal(map[string]any{"live": "false", "notificationItems": []any{map[string]any{"NotificationRequestItem": adyenItem()}}})
	f.Add(b)
	w := Webhook{HMACKeys: []string{adyenKey}}
	f.Fuzz(func(t *testing.T, body []byte) {
		got, err := w.Parse(body)
		if err != nil && got != nil {
			t.Fatalf("an error with notifications: %v", got)
		}
	})
}
