package claudeagent_test

import (
	"encoding/json"
	"testing"

	"github.com/afrase/claude-acp-go/claudeagent"
	"github.com/afrase/claude-acp-go/claudeagent/claudetest"
)

// The plan's usage is asked for detached and without the scan of the
// user's transcripts. Its windows are the ones claude fills, those it
// adds later too; an answer of the service's is told from claude's own
// copy of an earlier one. The answers are Claude Code 2.1.358's, on a
// made-up account.
func TestPlanUsage(t *testing.T) {
	const windows = `"five_hour":{"utilization":47,"resets_at":"2026-12-31T10:50:34Z"},` +
		`"seven_day":{"utilization":42.5,"utilization_precise":42.5,"resets_at":"2027-01-03T08:50:34.25+01:00"},"seven_day_opus":null,` +
		`"seven_day_oauth_apps":null,"extra_usage":{"is_enabled":true,"monthly_limit":50,"used_credits":4,"utilization":8}`
	const read = `[["five_hour","",47,"2026-12-31T10:50:34Z"],["seven_day","",42.5,"2027-01-03T07:50:34Z"]`
	answered := func(limits string) string {
		return `{"session":{"total_cost_usd":0},"subscription_type":"max","rate_limits_available":true,"rate_limits":` + limits + `,"behaviors":null}`
	}
	for _, c := range []struct {
		name, answer string
		want         string // subscription, applies, fresh, windows
	}{
		{"the service's", answered(`{` + windows + `,"limits":[{"kind":"session","percent":47}],"model_scoped":[{"display_name":"Rye","utilization":3,"resets_at":null},{"display_name":"Oat","utilization":null,"resets_at":null}]}`),
			`["max",true,true,` + read + `,["model_scoped","Rye",3,null]]]`},
		{"no model's window", answered(`{` + windows + `,"model_scoped":[]}`), `["max",true,true,` + read + `]]`},
		{"a model's window not shown", answered(`{` + windows + `,"limits":[{"kind":"weekly_scoped","percent":5}]}`), `["max",true,true,` + read + `]]`},
		{"claude's own copy", answered(`{` + windows + `}`), `["max",true,false,` + read + `]]`},
		{"windows of a later claude", answered(`{"one_day":{"utilization":null,"resets_at":"2026-12-31T10:50:34Z"},"five_hour":{"utilization":0,"resets_at":"soon"},"note":"busy","tiers":[1],"model_scoped":[]}`),
			`["max",true,true,[["five_hour","",0,null],["one_day","",null,"2026-12-31T10:50:34Z"]]]`},
		{"nothing to give", answered(`null`), `["max",true,false,null]`},
		{"no plan", `{"session":{},"subscription_type":null,"rate_limits_available":false,"rate_limits":null,"behaviors":null}`, `["",false,false,null]`},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, f := startWith(t, claudeagent.Options{}, `{"capabilities":["get_usage_detached_v1"]}`,
				claudetest.Expect(`{"type":"control_request","request":{"subtype":"get_usage","skip_behaviors":true,"detached":true}}`), answer(c.answer))
			u, err := s.PlanUsage(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			var rows [][]any
			for _, w := range u.Windows {
				var resets any
				if !w.ResetsAt.IsZero() {
					resets = w.ResetsAt.UTC().Truncate(1e9)
				}
				rows = append(rows, []any{w.Kind, w.Name, w.UsedPercent, resets})
			}
			b, err := json.Marshal([]any{u.SubscriptionType, u.Applies, u.Fresh, rows})
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != c.want {
				t.Errorf("got  %s\nwant %s", b, c.want)
			}
			finish(t, s, f)
		})
	}
}
