package entitlement

import (
	"encoding/json"
	"fmt"
	"net/http"
)

// ProblemType is the RFC 9457 type of every [Denial].
const ProblemType = "https://shutthegoatup.com/problems/not-entitled"

// Reason is why a request was refused.
type Reason string

const (
	// ReasonFeature is a feature the tenant's plan does not include.
	ReasonFeature Reason = "feature"
	// ReasonLimit is a limit of the tenant's plan the request would pass.
	ReasonLimit Reason = "limit"
	// ReasonStanding is a request the tenant's billing standing blocks.
	ReasonStanding Reason = "standing"
)

// Denial is a request refused because of what the tenant pays for, not who is asking: an
// upgrade or a payment would allow it, where a 403 would need someone else to act. It is
// used as a *Denial, which is the error; find one in a chain with errors.AsType.
type Denial struct {
	Reason Reason `json:"reason"`
	// Feature names the feature, or the limit, that refused it.
	Feature string `json:"feature,omitempty"`
	// Required is the plan that would allow it, if there is one.
	Required string `json:"required,omitempty"`
	// Limit and Used are the limit and what is used of it, for ReasonLimit.
	Limit *int64 `json:"limit,omitempty"`
	Used  *int64 `json:"used,omitempty"`
	// Stage is the standing's stage, for ReasonStanding.
	Stage string `json:"stage,omitempty"`
	// UpgradeURL is where the tenant can upgrade or pay.
	UpgradeURL string `json:"upgrade_url,omitempty"`
	// Detail is a sentence for a person. Empty gives one from the other fields.
	Detail string `json:"-"`
}

// Feature refuses a feature the plan does not include; required may be empty.
func Feature(feature, required string) *Denial {
	return &Denial{Reason: ReasonFeature, Feature: feature, Required: required}
}

// Limit refuses a request that would take used past limit.
func Limit(name string, limit, used int64) *Denial {
	return &Denial{Reason: ReasonLimit, Feature: name, Limit: &limit, Used: &used}
}

// Error is the denial's Detail, or a sentence made from its other fields.
func (d *Denial) Error() string {
	if d.Detail != "" {
		return d.Detail
	}
	switch d.Reason {
	case ReasonFeature:
		if d.Required != "" {
			return fmt.Sprintf("%s needs the %s plan", d.Feature, d.Required)
		}
		return d.Feature + " is not included in your plan"
	case ReasonLimit:
		if d.Limit != nil {
			return fmt.Sprintf("your plan's %s limit of %d is reached", d.Feature, *d.Limit)
		}
		return fmt.Sprintf("your plan's %s limit is reached", d.Feature)
	case ReasonStanding:
		if d.Stage == "" {
			return "your account's billing does not allow this until it is paid"
		}
		return fmt.Sprintf("your account is %s until it is paid", d.Stage)
	default:
		return "not included in your plan"
	}
}

// MarshalJSON returns the RFC 9457 problem, with the denial's fields as extension members.
func (d Denial) MarshalJSON() ([]byte, error) {
	type fields Denial
	return json.Marshal(struct {
		Type   string `json:"type"`
		Title  string `json:"title"`
		Status int    `json:"status"`
		Detail string `json:"detail"`
		*fields
	}{ProblemType, "Not entitled", http.StatusPaymentRequired, d.Error(), (*fields)(&d)})
}

// ServeHTTP writes the denial as an application/problem+json response.
func (d *Denial) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	body, err := json.Marshal(d)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(http.StatusPaymentRequired)
	_, _ = w.Write(body)
}
