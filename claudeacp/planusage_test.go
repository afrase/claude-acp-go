package claudeacp

import (
	"encoding/json"
	"strings"
	"testing"

	acp "github.com/afrase/acp-go/unstable"

	"github.com/afrase/claude-acp-go/claudeagent"
	"github.com/afrase/claude-acp-go/claudeagent/claudetest"
)

// planInit is initialize's answer from a claude that can be asked for its
// plan's usage, with account as its login.
func planInit(account string) string {
	return `{"capabilities":["get_usage_detached_v1"],"account":` + account + `}`
}

const (
	onAPlan  = `{"email":"baker@example.com","organization":"The Bakery","subscriptionType":"Claude Max","apiProvider":"firstParty"}`
	askPlan  = `{"type":"control_request","request":{"subtype":"get_usage"}}`
	planRead = `{"session":{"total_cost_usd":1.5},"subscription_type":"max","rate_limits_available":true,"rate_limits":{` +
		`"five_hour":{"utilization":47,"resets_at":"2026-12-31T10:50:34Z"},"seven_day":{"utilization":null,"resets_at":"2027-01-03T08:50:34Z"},` +
		`"seven_day_opus":null,"extra_usage":{"is_enabled":true,"monthly_limit":50,"used_credits":4,"utilization":8},` +
		`"model_scoped":[{"display_name":"Rye","utilization":100,"resets_at":null}]},"behaviors":null}`
)

// planned has f answer request with response, whenever it comes.
func planned(f *claudetest.Fake, request, response string) *claudetest.Fake {
	f.Respond(request, `{"type":"control_response","response":{"subtype":"success","request_id":"$req","response":`+response+`}}`)
	return f
}

func (p *peer) planUsage(t *testing.T, sid acp.SessionID) (string, error) {
	t.Helper()
	var got json.RawMessage
	err := p.Call(t.Context(), PlanUsageMethod, PlanUsageRequest{SessionID: string(sid)}, &got)
	return string(got), err
}

// The plan's usage reaches the client while a turn runs: the windows
// alone, with the account as a digest, and the turn goes on.
func TestPlanUsage(t *testing.T) {
	taken, release := make(chan struct{}), make(chan struct{})
	f := planned(started(planInit(onAPlan), `null`, user("id2"), echo("id2"), signal(taken), claudetest.Do(func() { <-release }),
		assistant(`{"type":"text","text":"Sure."}`), result(names("id2")), claudetest.Send(idle)), askPlan, planRead)
	p, sid := startOpen(t, nil, f)
	w := p.prompt(t, sid, "go")
	wait(t, taken, "the prompt taken")
	got, err := p.planUsage(t, sid)
	if err != nil {
		t.Fatal(err)
	}
	account := accountDigest(claudeagent.Account{Email: "baker@example.com", Organization: "The Bakery", SubscriptionType: "Claude Max", APIProvider: "firstParty"})
	want := `{"status":"ok","account":"` + account + `","windows":[{"kind":"five_hour","usedPercent":47,"resetsAt":1798714234},` +
		`{"kind":"seven_day","resetsAt":1798966234},{"kind":"model_scoped","name":"Rye","usedPercent":100}]}`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	close(release)
	stopsWith(t, w, string(acp.StopReasonEndTurn))
	if _, err := p.planUsage(t, "nope"); err == nil {
		t.Error("a session that isn't open answered")
	}
}

// Why there is nothing current to read is the answer's status, and a
// service that didn't answer an error. A claude that would keep a prompt
// waiting is never asked.
func TestPlanUsageStatus(t *testing.T) {
	const none = `{"session":{},"subscription_type":null,"rate_limits_available":false,"rate_limits":null,"behaviors":null}`
	for _, c := range []struct {
		name, init, answer string
		status             string // "" for an error
		windows            int
		asked              bool
	}{
		{"claude's own copy", planInit(onAPlan), `{"rate_limits_available":true,"rate_limits":{"five_hour":{"utilization":47,"resets_at":null}}}`, PlanUsageStale, 1, true},
		{"an API key", planInit(`{"tokenSource":"none","apiKeySource":"ANTHROPIC_API_KEY","apiProvider":"firstParty"}`), none, PlanUsageNone, 0, true},
		{"another provider", planInit(`{"apiProvider":"bedrock"}`), none, PlanUsageNone, 0, true},
		{"signed out", planInit(`{"tokenSource":"none","apiProvider":"firstParty"}`), none, PlanUsageSignedOut, 0, true},
		{"signed out in the meantime", planInit(onAPlan), none, PlanUsageNone, 0, true},
		{"an old claude", `{"account":` + onAPlan + `}`, planRead, PlanUsageUnsupported, 0, false},
		{"the service failed", planInit(onAPlan), `{"rate_limits_available":true,"rate_limits":null}`, "", 0, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := planned(started(c.init, `null`), askPlan, c.answer)
			p, sid := startOpen(t, nil, f)
			got, err := p.planUsage(t, sid)
			if (err != nil) != (c.status == "") {
				t.Fatalf("%s, %v", got, err)
			}
			if err == nil {
				var r PlanUsageResponse
				if err := json.Unmarshal([]byte(got), &r); err != nil || r.Status != c.status || len(r.Windows) != c.windows {
					t.Errorf("%s, %v; want %s", got, err, c.status)
				}
			}
			if asked := strings.Contains(strings.Join(f.Responded(), "\n"), `"get_usage"`); asked != c.asked {
				t.Errorf("claude asked: %v", asked)
			}
		})
	}
}

// The digest is the same for the same login, differs for another account
// or plan, and doesn't hold the email.
func TestAccountDigest(t *testing.T) {
	baker := claudeagent.Account{Email: "baker@example.com", SubscriptionType: "Claude Pro"}
	one := accountDigest(baker)
	if one != accountDigest(baker) || strings.Contains(one, "baker") || accountDigest(claudeagent.Account{}) != "" {
		t.Errorf("digest %q", one)
	}
	for _, other := range []claudeagent.Account{{Email: "miller@example.com", SubscriptionType: "Claude Pro"}, {Email: "baker@example.com", SubscriptionType: "Claude Max"}, {APIKeySource: "ANTHROPIC_API_KEY"}} {
		if accountDigest(other) == one {
			t.Errorf("%+v has the baker's digest", other)
		}
	}
}
