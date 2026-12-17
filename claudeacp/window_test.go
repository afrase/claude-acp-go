package claudeacp

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	acp "github.com/afrase/acp-go/unstable"

	"github.com/afrase/claude-acp-go/claudeagent/claudetest"
)

// windowInit is initialize's answer with a model whose names don't say
// its window and one whose do.
const windowInit = `{"models":[{"value":"default","resolvedModel":"claude-x","displayName":"Default"},` +
	`{"value":"big","resolvedModel":"claude-y","displayName":"Big","description":"Y (1M context)"}]}`

// windowAnswer has a fake answer get_context_usage with size.
func windowAnswer(f *claudetest.Fake, size string) *claudetest.Fake {
	f.Respond(`{"type":"control_request","request":{"subtype":"get_context_usage"}}`,
		`{"type":"control_response","response":{"subtype":"success","request_id":"$req","response":{"rawMaxTokens":`+size+`}}}`)
	return f
}

// windowAsks counts f's asks for the context window.
func windowAsks(f *claudetest.Fake) int {
	n := 0
	for _, l := range f.Responded() {
		if strings.Contains(l, `"get_context_usage"`) {
			n++
		}
	}
	return n
}

// sessionWindow is s's window as known, and whether claude said it.
func sessionWindow(p *peer, sid acp.SessionID) (int, bool) {
	p.agent.mu.Lock()
	s := p.agent.sessions[string(sid)]
	p.agent.mu.Unlock()
	s.win.mu.Lock()
	defer s.win.mu.Unlock()
	return s.win.size, s.win.told
}

// A session asks claude for its window as it starts, and before each
// prompt; its usage says claude's answer, which a result's modelUsage
// (the model's window) doesn't replace. The result's window is the
// agent's next session's first guess, which asks nothing as it starts.
// Each model change asks again.
func TestWindow(t *testing.T) {
	f1 := windowAnswer(started(windowInit, `null`, user("id2"), echo("id2"),
		event(`{"type":"message_start","message":{"id":"msg_1","model":"claude-x","usage":{"input_tokens":10}}}`),
		result(names("id2")+`,"modelUsage":{"claude-x":{"contextWindow":950000}}`),
		claudetest.Send(idle)), "1000000")
	f1.Respond(`{"type":"control_request","request":{"subtype":"set_model"}}`, controlOK)
	f2 := windowAnswer(started(windowInit, `null`), "1000000")
	p, sid := startOpen(t, nil, f1, f2)
	eventually(t, "the asked window", func() bool { n, _ := sessionWindow(p, sid); return n == 1_000_000 })
	stopsWith(t, p.prompt(t, sid, "hi"), "end_turn")
	var sizes []uint64
	for _, u := range p.of("usage_update") {
		sizes = append(sizes, u.UsageUpdate.Size)
	}
	if !slices.Equal(sizes, []uint64{1_000_000, 1_000_000}) {
		t.Errorf("sizes %v", sizes)
	}
	if windowAsks(f1) != 2 { // as it started, and the prompt's
		t.Errorf("asked %d times", windowAsks(f1))
	}

	sid2 := p.open(t)
	if n, told := sessionWindow(p, sid2); n != 950_000 || told || windowAsks(f2) != 0 {
		t.Errorf("the next session's window %d %v, asked %d times", n, told, windowAsks(f2))
	}

	set := func(v string) {
		t.Helper()
		if _, err := p.SetSessionConfigOption(t.Context(), &acp.SetSessionConfigOptionRequest{SessionID: sid, ConfigID: "model",
			ValueID: &acp.SetSessionConfigOptionRequestValueID{Value: acp.SessionConfigValueID(v)}}); err != nil {
			t.Fatal(err)
		}
	}
	set("big")
	eventually(t, "the ask at the change", func() bool { return windowAsks(f1) == 3 })
	eventually(t, "claude's window", func() bool { n, told := sessionWindow(p, sid); return n == 1_000_000 && told })
	set("default")
	eventually(t, "the ask at the change back", func() bool { return windowAsks(f1) == 4 })
	eventually(t, "claude's window", func() bool { n, told := sessionWindow(p, sid); return n == 1_000_000 && told })
}

// windowScripted are the fakes whose scripts answer the ask for the
// context window, which start leaves to them.
var windowScripted sync.Map

// An answer that comes after a usage_update went with the guess sends
// it again with the answer's size. The result's modelUsage counts for
// nothing once claude has said its window.
func TestWindowLateAnswer(t *testing.T) {
	var p *peer
	updates := func(n int) claudetest.Step {
		return claudetest.Do(func() { eventually(t, "the usage updates", func() bool { return len(p.of("usage_update")) == n }) })
	}
	initOK := `{"type":"control_response","response":{"subtype":"success","request_id":"$req","response":` + windowInit + `}}`
	f := withTitle(claudetest.New(claudetest.Expect(initRequest), claudetest.Send(initOK),
		claudetest.Expect(`{"type":"control_request","request":{"subtype":"get_context_usage","detail":"summary"}}`),
		claudetest.Expect(`{"type":"control_request","request":{"subtype":"get_context_usage","detail":"summary"}}`), // the prompt's
		user("id2"), echo("id2"),
		event(`{"type":"message_start","message":{"id":"msg_1","model":"claude-x","usage":{"input_tokens":10}}}`),
		updates(1),
		claudetest.Send(`{"type":"control_response","response":{"subtype":"success","request_id":"$req","response":{"rawMaxTokens":1000000}}}`),
		updates(2),
		result(names("id2")+`,"modelUsage":{"claude-x":{"contextWindow":950000}}`),
		claudetest.Send(idle)), `null`)
	windowScripted.Store(f, true)
	p = start(t, nil, f)
	sid := p.open(t)
	stopsWith(t, p.prompt(t, sid, "hi"), "end_turn")
	var got []string
	for _, u := range p.of("usage_update") {
		got = append(got, fmt.Sprintf("%d/%d", u.UsageUpdate.Used, u.UsageUpdate.Size))
	}
	if want := []string{"10/200000", "10/1000000", "10/1000000"}; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}

// providerKey tells backends apart by the variables that route claude.
func TestProviderKey(t *testing.T) {
	a := providerKey([]string{"ANTHROPIC_BASE_URL=https://a", "HOME=/x"})
	b := providerKey([]string{"ANTHROPIC_BASE_URL=https://b", "HOME=/x"})
	c := providerKey([]string{"ANTHROPIC_BASE_URL=https://a", "HOME=/y"})
	if a == b || a != c {
		t.Errorf("%q %q %q", a, b, c)
	}
}

// An answer counts only if no later ask's has: claude's answer to the
// ask made as the session started, coming after the client's own ask has
// been answered, says a window claude has since changed (/autocompact
// between them), and must not replace the newer one.
func TestWindowOlderAnswer(t *testing.T) {
	release := make(chan struct{})
	f := started(windowInit, `null`,
		claudetest.Expect(`{"type":"control_request","request":{"subtype":"get_context_usage","detail":"summary"}}`),
		claudetest.Until(release),
		claudetest.Send(`{"type":"control_response","response":{"subtype":"success","request_id":"$req","response":{"rawMaxTokens":300000}}}`))
	f.Respond(`{"type":"control_request","request":{"subtype":"get_context_usage","detail":"full"}}`,
		`{"type":"control_response","response":{"subtype":"success","request_id":"$req","response":{"rawMaxTokens":400000}}}`)
	windowScripted.Store(f, true)
	p, sid := startOpen(t, nil, f)
	var got json.RawMessage
	if err := p.Call(t.Context(), ContextUsageMethod, ContextUsageRequest{SessionID: string(sid), Detail: "full"}, &got); err != nil {
		t.Fatal(err)
	}
	p.agent.mu.Lock()
	s := p.agent.sessions[string(sid)]
	p.agent.mu.Unlock()
	close(release)
	// The close waits for claude's last answer and what it was handed to.
	if _, err := p.CloseSession(t.Context(), &acp.CloseSessionRequest{SessionID: sid}); err != nil {
		t.Fatal(err)
	}
	s.win.mu.Lock()
	defer s.win.mu.Unlock()
	if s.win.size != 400_000 {
		t.Errorf("the window %d, want the later ask's 400000", s.win.size)
	}
}
