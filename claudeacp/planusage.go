package claudeacp

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	acp "github.com/afrase/acp-go/unstable"

	"github.com/afrase/claude-acp-go/claudeagent"
)

// PlanUsageMethod is an extension of this agent's: how much of its plan's
// limits the account an open session's claude runs on has used, as its
// get_usage control request tells it, the numbers behind /usage. No turn
// runs, no model is called and nothing is written to the transcript;
// claude asks its service with its own login. It can be asked while a turn
// runs, and a prompt sent while claude waits for the service isn't held
// up. The request is experimental: a later claude may drop it. It isn't
// part of ACP.
const PlanUsageMethod = "_session/planUsage"

// PlanUsageRequest is PlanUsageMethod's params: the open session.
type PlanUsageRequest struct {
	SessionID string `json:"sessionId"`
}

// The values of PlanUsageResponse.Status.
const (
	PlanUsageOK          = "ok"
	PlanUsageStale       = "stale"       // the service didn't answer: claude's own copy, up to an hour old, its age unknown
	PlanUsageSignedOut   = "signedOut"   // claude has no login
	PlanUsageNone        = "none"        // no plan's limits apply: an API key, another provider
	PlanUsageUnsupported = "unsupported" // this claude can't be asked without holding up a prompt
)

// PlanUsageResponse is PlanUsageMethod's answer. A service that didn't
// answer, with no copy of claude's to give, is an error.
type PlanUsageResponse struct {
	Status string `json:"status"`
	// Account tells one login or plan from another: a digest of the login
	// claude named as it started, the same from every session on it, ""
	// when it named none. A digest of an email can be guessed, so treat
	// it as one.
	Account string       `json:"account,omitempty"`
	Windows []PlanWindow `json:"windows"`
}

// PlanWindow is how much of a limit is used in a window of time.
type PlanWindow struct {
	// Kind is claude's key for the window, as rate_limit_event names it
	// too: "five_hour", "seven_day", "seven_day_opus"…, or "model_scoped"
	// for a week of one model, which Name names.
	Kind        string   `json:"kind"`
	Name        string   `json:"name,omitempty"`
	UsedPercent *float64 `json:"usedPercent,omitempty"` // 0 to 100, absent when claude doesn't say
	ResetsAt    int64    `json:"resetsAt,omitempty"`    // Unix seconds, absent when claude doesn't say
}

// planUsage answers PlanUsageMethod.
func (a *agent) planUsage(ctx context.Context, params json.RawMessage) (*PlanUsageResponse, error) {
	var req PlanUsageRequest
	if err := json.Unmarshal(params, &req); err != nil {
		return nil, invalidParams("%s: %v", PlanUsageMethod, err)
	}
	s, err := a.session(acp.SessionID(req.SessionID))
	if err != nil {
		return nil, err
	}
	login := s.cs.Init().Account
	out := &PlanUsageResponse{Status: PlanUsageUnsupported, Account: accountDigest(login), Windows: []PlanWindow{}}
	if !s.cs.Has("get_usage_detached_v1") {
		return out, nil
	}
	u, err := s.cs.PlanUsage(ctx)
	switch {
	case err != nil:
		return nil, err
	case !u.Applies && login.Email == "" && login.APIKeySource == "" && cmp.Or(login.TokenSource, "none") == "none" && cmp.Or(login.APIProvider, "firstParty") == "firstParty":
		out.Status = PlanUsageSignedOut
		return out, nil
	case !u.Applies:
		out.Status = PlanUsageNone
		return out, nil
	case u.Windows == nil:
		return nil, errors.New("claude couldn't get the plan's usage")
	case u.Fresh:
		out.Status = PlanUsageOK
	default:
		out.Status = PlanUsageStale
	}
	for _, w := range u.Windows {
		p := PlanWindow{Kind: w.Kind, Name: w.Name, UsedPercent: w.UsedPercent}
		if !w.ResetsAt.IsZero() {
			p.ResetsAt = w.ResetsAt.Unix()
		}
		out.Windows = append(out.Windows, p)
	}
	return out, nil
}

// accountDigest tells a login or its plan from another without saying
// whose it is; "" when claude names none.
func accountDigest(a claudeagent.Account) string {
	if a == (claudeagent.Account{}) {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{"claudeacp account", a.Email, a.Organization, a.SubscriptionType, a.TokenSource, a.APIKeySource, a.APIProvider}, "\x00")))
	return hex.EncodeToString(sum[:8])
}
