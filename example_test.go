package billing_test

import (
	"io"
	"net/http"

	"github.com/shutthegoatup/billing"
)

func Example_webhook() {
	hook := billing.Webhook{Secrets: []string{"whsec_…"}}
	http.HandleFunc("POST /stripe", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			http.Error(w, "too large", http.StatusRequestEntityTooLarge)
			return
		}
		e, err := hook.Parse(body, r.Header.Get("Stripe-Signature"))
		if err != nil {
			http.Error(w, "bad signature", http.StatusBadRequest)
			return
		}
		if !e.IsSubscription() {
			return
		}
		sub, err := e.Subscription()
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
		// Store sub against sub.Metadata["org"], unless a later event is already stored.
		_ = sub.Standing()
	})
}
