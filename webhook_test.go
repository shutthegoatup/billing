package billing

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"
	"time"
)

var signedAt = time.Unix(1767225600, 0)

func sign(secret string, at time.Time, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "%d.%s", at.Unix(), body)
	return hex.EncodeToString(mac.Sum(nil))
}

const updated = `{"id":"evt_1","type":"customer.subscription.updated","created":1767225600,
	"api_version":"2025-08-27.basil","data":{"object":` + oneItem + `}}`

func TestParseAcceptsAndReadsASignedEvent(t *testing.T) {
	w := Webhook{Secrets: []string{"whsec_a"}, Now: func() time.Time { return signedAt.Add(time.Minute) }}
	e, err := w.Parse([]byte(updated), fmt.Sprintf("t=%d,v1=%s", signedAt.Unix(), sign("whsec_a", signedAt, updated)))
	if err != nil {
		t.Fatal(err)
	}
	if e.ID != "evt_1" || !e.IsSubscription() || !e.Created.Equal(signedAt) {
		t.Errorf("Parse = %+v, want evt_1, a subscription event, created at %v", e, signedAt)
	}
	s, err := e.Subscription()
	if err != nil {
		t.Fatal(err)
	}
	if s.ID != "sub_1" || s.Quantity != 6 || s.CurrentPeriodEnd.IsZero() {
		t.Errorf("subscription %+v", s)
	}
}

func TestParseWhileASecretIsRolled(t *testing.T) {
	now := func() time.Time { return signedAt }
	header := fmt.Sprintf("t=%d,v1=%s,v1=%s", signedAt.Unix(),
		sign("whsec_new", signedAt, updated), sign("whsec_old", signedAt, updated))
	for _, secrets := range [][]string{{"whsec_old"}, {"whsec_new"}, {"whsec_other", "whsec_old"}} {
		if _, err := (Webhook{Secrets: secrets, Now: now}).Parse([]byte(updated), header); err != nil {
			t.Errorf("secrets %v: %v", secrets, err)
		}
	}
}

func TestParseRefuses(t *testing.T) {
	good := sign("whsec_a", signedAt, updated)
	cases := []struct {
		name   string
		body   string
		header string
		now    time.Time
		want   error
	}{
		{"no header", updated, "", signedAt, ErrNoSignature},
		{"no v1", updated, fmt.Sprintf("t=%d,v0=%s", signedAt.Unix(), good), signedAt, ErrNoSignature},
		{"no t", updated, "v1=" + good, signedAt, ErrNoSignature},
		{"a t that is not a number", updated, "t=soon,v1=" + good, signedAt, ErrNoSignature},
		{"a v1 that is not hex", updated, fmt.Sprintf("t=%d,v1=%s", signedAt.Unix(), "zz"+good[2:]), signedAt, ErrNoSignature},
		{"spaces and a bad v1 beside the good one", updated, fmt.Sprintf(" t=%d , v1=nothex , v1=%s ", signedAt.Unix(), good), signedAt, nil},
		{"another secret", updated, fmt.Sprintf("t=%d,v1=%s", signedAt.Unix(), sign("whsec_b", signedAt, updated)), signedAt, ErrBadSignature},
		{"a changed body", updated + " ", fmt.Sprintf("t=%d,v1=%s", signedAt.Unix(), good), signedAt, ErrBadSignature},
		{"a changed timestamp", updated, fmt.Sprintf("t=%d,v1=%s", signedAt.Unix()+1, good), signedAt, ErrBadSignature},
		{"a forgery claiming to be old", updated, fmt.Sprintf("t=%d,v1=%s", signedAt.Unix(), sign("whsec_b", signedAt, updated)), signedAt.Add(time.Hour), ErrBadSignature},
		{"exactly at the tolerance", updated, fmt.Sprintf("t=%d,v1=%s", signedAt.Unix(), good), signedAt.Add(DefaultTolerance), nil},
		{"a replay", updated, fmt.Sprintf("t=%d,v1=%s", signedAt.Unix(), good), signedAt.Add(DefaultTolerance + time.Second), ErrStale},
		{"from the future", updated, fmt.Sprintf("t=%d,v1=%s", signedAt.Unix(), good), signedAt.Add(-DefaultTolerance - time.Second), ErrStale},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := Webhook{Secrets: []string{"whsec_a"}, Now: func() time.Time { return tc.now }}
			if _, err := w.Parse([]byte(tc.body), tc.header); !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestParseWithNoSecretFails(t *testing.T) {
	now := func() time.Time { return signedAt }
	cases := map[string]struct {
		secrets []string
		key     string
	}{
		"none":                      {nil, "whsec_a"},
		"an unset environment var":  {[]string{""}, ""},
		"one empty beside a secret": {[]string{"whsec_a", ""}, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			header := fmt.Sprintf("t=%d,v1=%s", signedAt.Unix(), sign(tc.key, signedAt, updated))
			if _, err := (Webhook{Secrets: tc.secrets, Now: now}).Parse([]byte(updated), header); !errors.Is(err, ErrNoSecret) {
				t.Errorf("err = %v, want ErrNoSecret", err)
			}
		})
	}
}

func TestSubscriptionOfAnotherEventFails(t *testing.T) {
	if _, err := (Event{Type: "invoice.paid"}).Subscription(); !errors.Is(err, ErrNotSubscription) {
		t.Error("read a subscription from invoice.paid")
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(updated), "t=1767225600,v1=00")
	w := Webhook{Secrets: []string{"whsec_a"}, Now: func() time.Time { return signedAt }}
	f.Fuzz(func(t *testing.T, body []byte, header string) {
		e, err := w.Parse(body, header)
		if err == nil {
			_, _ = e.Subscription()
		}
	})
}

func TestParseASignedBodyThatIsNotAnEvent(t *testing.T) {
	w := Webhook{Secrets: []string{"whsec_a"}, Now: func() time.Time { return signedAt }}
	for _, body := range []string{`not json`, `{"type":"customer.subscription.updated","data":{"object":"not an object"}}`,
		`{"type":"customer.subscription.updated","data":{"object":{"status":"active","items":{"data":[]}}}}`} {
		e, err := w.Parse([]byte(body), fmt.Sprintf("t=%d,v1=%s", signedAt.Unix(), sign("whsec_a", signedAt, body)))
		if body == "not json" {
			if err == nil {
				t.Error("parsed a body that is not JSON")
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		if _, err := e.Subscription(); err == nil {
			t.Errorf("%s: read a subscription", body)
		}
	}
}

func TestSubscriptionID(t *testing.T) {
	cases := map[string]struct {
		e    Event
		want string
		err  error
	}{
		"a subscription event": {Event{Type: "customer.subscription.deleted", Object: []byte(`{"id":"sub_1","status":"canceled"}`)}, "sub_1", nil},
		"another type":         {Event{Type: "invoice.paid", Object: []byte(`{"id":"in_1"}`)}, "", ErrNotSubscription},
		"no id":                {Event{Type: "customer.subscription.updated", Object: []byte(`{}`)}, "", nil},
		"not an object":        {Event{Type: "customer.subscription.updated", Object: []byte(`"sub_1"`)}, "", nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			id, err := tc.e.SubscriptionID()
			if id != tc.want || (tc.want == "") != (err != nil) || (tc.err != nil && !errors.Is(err, tc.err)) {
				t.Errorf("SubscriptionID = %q, %v", id, err)
			}
		})
	}
}
