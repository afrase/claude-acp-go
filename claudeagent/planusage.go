package claudeagent

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"
)

// PlanUsage is how much of its plan's limits an account has used.
type PlanUsage struct {
	SubscriptionType string // "pro", "max", "team"…; "" when it runs on no plan
	// Applies says plan limits apply to the session: not to one on an API
	// key or another provider, or that isn't signed in.
	Applies bool
	// Fresh says the service gave them within the last minute, to this
	// claude or another on the same login. Else Windows are claude's copy
	// of an older answer, which it gives for up to an hour when the
	// service fails, with nothing that says how old it is.
	Fresh   bool
	Windows []PlanWindow // nil when claude couldn't get them
}

// PlanWindow is how much of a limit is used in a window of time.
type PlanWindow struct {
	// Kind is claude's key for it: "five_hour", "seven_day",
	// "seven_day_opus"…, or ModelScoped. claude may add more.
	Kind        string
	Name        string    // a ModelScoped window's model, to show
	UsedPercent *float64  // 0 to 100: at 100 the limit is reached; nil when claude doesn't say
	ResetsAt    time.Time // zero when claude doesn't say
}

// ModelScoped is the Kind of a window for one model alone, a week long.
const ModelScoped = "model_scoped"

// PlanUsage asks how much of the account's plan limits is used, the
// numbers behind claude's /usage. No turn runs, no model is called and
// nothing is written to the transcript: claude asks its service with its
// own login, at most once a minute unless a turn has ended since.
//
// The request is "detached": claude goes on reading while it waits for the
// service, so a prompt sent meanwhile isn't held up. Ask only a claude
// with the "get_usage_detached_v1" capability (Has): another one keeps the
// prompt waiting. The SDK marks the request experimental, so a later claude
// may answer otherwise. Seen on Claude Code 2.1.353 and 2.1.358.
func (s *Session) PlanUsage(ctx context.Context) (*PlanUsage, error) {
	var r struct {
		SubscriptionType    string                     `json:"subscription_type"`
		RateLimitsAvailable bool                       `json:"rate_limits_available"`
		RateLimits          map[string]json.RawMessage `json:"rate_limits"`
	}
	err := s.do(ctx, struct {
		ask
		SkipBehaviors bool `json:"skip_behaviors"` // the scan of the user's transcripts for what used them
		Detached      bool `json:"detached"`
	}{ask{"get_usage"}, true, true}, &r)
	if err != nil {
		return nil, err
	}
	u := &PlanUsage{SubscriptionType: r.SubscriptionType, Applies: r.RateLimitsAvailable}
	if r.RateLimits == nil {
		return u, nil
	}
	// claude leaves both out of its own copy; the service's answer has the
	// first even when it is empty.
	_, scoped := r.RateLimits[ModelScoped]
	_, listed := r.RateLimits["limits"]
	u.Fresh = scoped || listed
	u.Windows = planWindows(r.RateLimits)
	return u, nil
}

// planWindow is a window as claude writes it.
type planWindow struct {
	DisplayName string   `json:"display_name"` // a model_scoped one's
	Utilization *float64 `json:"utilization"`
	ResetsAt    string   `json:"resets_at"`
}

// planWindows are the windows in claude's rate_limits, by their keys, then
// the models'. One claude doesn't fill is left out, and so is anything
// that isn't a window.
func planWindows(limits map[string]json.RawMessage) []PlanWindow {
	out := []PlanWindow{}
	add := func(kind string, w planWindow) {
		resets, _ := time.Parse(time.RFC3339, w.ResetsAt) // zero: not said, or not a time
		if w.Utilization != nil || !resets.IsZero() {
			out = append(out, PlanWindow{Kind: kind, Name: w.DisplayName, UsedPercent: w.Utilization, ResetsAt: resets})
		}
	}
	for _, key := range slices.Sorted(maps.Keys(limits)) {
		var w planWindow
		if key == "extra_usage" || json.Unmarshal(limits[key], &w) != nil { // what is spent beyond the plan; a list
			continue
		}
		w.DisplayName = ""
		add(key, w)
	}
	var models []json.RawMessage
	_ = json.Unmarshal(limits[ModelScoped], &models) // none
	for _, m := range models {
		var w planWindow
		if json.Unmarshal(m, &w) == nil && w.DisplayName != "" {
			add(ModelScoped, w)
		}
	}
	return out
}
