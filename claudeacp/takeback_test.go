package claudeacp

import (
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afrase/acp-go/steering"
	acp "github.com/afrase/acp-go/unstable"

	"github.com/afrase/claude-acp-go/claudeagent/claudetest"
)

// The claudes below speak as Claude Code 2.1.339 did when it was run on a
// fake Messages API: a prompt's echo comes once the model's reply starts
// to arrive, or with the interrupt that stops the turn before it does;
// the stopped turn ends with "[Request interrupted by user]" and a result
// that names the prompt; rewind_conversation cuts back to just before the
// prompt and says what it took out, and is refused while a turn runs.

// canRewind is the answer to initialize of a claude that can rewind its
// conversation.
const canRewind = `{"capabilities":["rewind_replaces_restart_v1"]}`

// rewinding is a claude that answers initialize with init, then plays
// steps; unlike fake's, its script takes the interrupts and drops, so it
// says when they come.
func rewinding(init string, steps ...claudetest.Step) *claudetest.Fake {
	initOK := `{"type":"control_response","response":{"subtype":"success","request_id":"$req","response":` + init + `}}`
	return withTitle(claudetest.New(append([]claudetest.Step{claudetest.Expect(initRequest), claudetest.Send(initOK)}, steps...)...), `null`)
}

// claudeSays is claude's answer to the last request the script expected.
func claudeSays(response string) claudetest.Step {
	return claudetest.Send(`{"type":"control_response","response":{"subtype":"success","request_id":"$req","response":` + response + `}}`)
}

// dropOf expects the drop of a queued user message, and answers it.
func dropOf(id string, cancelled bool) []claudetest.Step {
	answer := `{"cancelled":false}`
	if cancelled {
		answer = `{"cancelled":true}`
	}
	return []claudetest.Step{
		claudetest.Expect(`{"type":"control_request","request":{"subtype":"cancel_async_message","message_uuid":"` + id + `"}}`),
		claudeSays(answer),
	}
}

// interrupted is claude taking an interrupt: its receipt, then the
// stopped turn's mark and result, naming id.
func interrupted(id string) []claudetest.Step {
	return []claudetest.Step{
		claudetest.Expect(`{"type":"control_request","request":{"subtype":"interrupt"}}`),
		claudeSays(`{"still_queued":[]}`),
		sendf(`{"type":"user","uuid":"mark-` + id + `","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]}}`),
		sendf(`{"type":"result","subtype":"error_during_execution","is_error":true,"terminal_reason":"aborted_streaming",` + names(id) + `}`),
		claudetest.Send(idle),
	}
}

// rewound is claude's rewind of the conversation to just before id.
func rewound(id, text string) []claudetest.Step {
	return []claudetest.Step{
		claudetest.Expect(`{"type":"control_request","request":{"subtype":"rewind_conversation","target_message_uuid":"` + id + `"}}`),
		claudeSays(`{"rewound":true,"targetMessageUuid":"` + id + `","prefillText":"` + text + `","precedingAssistantUuid":"a1",` +
			`"removedUserMessageUuids":["` + id + `","mark-` + id + `"],"firstRemovedUuids":["` + id + `","mark-` + id + `"],"lastKeptUuids":["a1"]}`),
	}
}

// steps joins a script's parts.
func steps(parts ...any) []claudetest.Step {
	var out []claudetest.Step
	for _, p := range parts {
		switch p := p.(type) {
		case claudetest.Step:
			out = append(out, p)
		case []claudetest.Step:
			out = append(out, p...)
		}
	}
	return out
}

// takeBack asks the agent to take back the last prompt of sid.
func (p *peer) takeBack(t *testing.T, sid acp.SessionID) TakeBackResponse {
	t.Helper()
	var r TakeBackResponse
	if err := p.Call(t.Context(), TakeBackMethod, TakeBackRequest{SessionID: string(sid)}, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// askTakeBack asks the agent to take back the last prompt of sid, and
// returns at once: the answer comes on the channel.
func (p *peer) askTakeBack(t *testing.T, sid acp.SessionID) <-chan TakeBackResponse {
	t.Helper()
	ch := make(chan TakeBackResponse, 1)
	go func() {
		var r TakeBackResponse
		if err := p.Call(t.Context(), TakeBackMethod, TakeBackRequest{SessionID: string(sid)}, &r); err != nil {
			r.Outcome = "error: " + err.Error()
		}
		ch <- r
	}()
	return ch
}

// takeBackAnswer waits for a take-back's answer, for guard at most;
// then the backstop's time is up, and the answer comes, too late.
func (p *peer) takeBackAnswer(t *testing.T, ch <-chan TakeBackResponse) TakeBackResponse {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(guard):
		p.clock.fire(t, backstop)
		r := <-ch
		t.Errorf("answered only at the backstop: %+v", r)
		return r
	}
}

// cancelNow sends session/cancel for sid.
func (p *peer) cancelNow(t *testing.T, sid acp.SessionID) {
	t.Helper()
	if err := p.Cancel(t.Context(), &acp.CancelNotification{SessionID: sid}); err != nil {
		t.Fatal(err)
	}
}

// closed closes sid and fails t if claude's script failed: it got a line
// it didn't expect, such as a rewind it wasn't to be asked for.
func (p *peer) closed(t *testing.T, sid acp.SessionID, f *claudetest.Fake) {
	t.Helper()
	if _, err := p.CloseSession(t.Context(), &acp.CloseSessionRequest{SessionID: sid}); err != nil {
		t.Fatal(err)
	}
	<-f.Exited()
	if err := f.Err(); err != nil {
		t.Error(err)
	}
}

// A prompt stopped and then taken back leaves claude's conversation: the
// rewind is asked once claude has ended the stopped turn, wherever the
// stop came, and the answer has the prompt's text.
func TestTakeBack(t *testing.T) {
	for _, tc := range []struct {
		name string
		// steps are claude's from the prompt's user message until the
		// stop; the stop's own follow.
		steps []claudetest.Step
		stop  []claudetest.Step
		taken bool // claude has echoed the prompt when the stop comes
	}{
		{"before the answer", // the model's reply hasn't begun: claude hasn't echoed the prompt
			steps(claudetest.Send(running)),
			steps(dropOf("id2", false), echo("id2"), interrupted("id2")), false},
		{"after the first chunk",
			steps(claudetest.Send(running), echo("id2"), event(`{"type":"message_start","message":{"id":"msg_2","model":"m"}}`),
				event(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
				delta("0", "text_delta", "text", "Partial ")),
			interrupted("id2"), true},
		{"in a tool",
			steps(claudetest.Send(running), echo("id2"),
				assistant(`{"type":"tool_use","id":"toolu_T","name":"Bash","input":{"command":"sleep 9"}}`)),
			interrupted("id2"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stopped := make(chan struct{})
			f := rewinding(canRewind, steps(user("id2"), tc.steps, signal(stopped), tc.stop, rewound("id2", "go on"))...)
			p, sid := startOpen(t, nil, f)
			w := p.prompt(t, sid, "go on")
			wait(t, stopped, "the turn under way")
			if tc.taken {
				eventually(t, "the turn running", func() bool { _, a := p.queue(t, sid); return a == "id2" })
			}
			p.cancelNow(t, sid)
			stopsWith(t, w, "cancelled")
			if got := p.takeBack(t, sid); got != (TakeBackResponse{Outcome: TakenBack, Text: "go on"}) {
				t.Errorf("%+v", got)
			}
			// Asked again: claude isn't.
			if got := p.takeBack(t, sid); got.Outcome != Kept || got.Reason != "asked" {
				t.Errorf("again: %+v", got)
			}
			p.closed(t, sid, f)
		})
	}
}

// A prompt claude never had needs no rewind: one dropped from its queue,
// and one the interrupt dropped before claude wrote it (no echo came).
func TestTakeBackNeverTaken(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop []claudetest.Step
	}{
		{"dropped from the queue", steps(dropOf("id2", true), claudetest.Expect(`{"type":"control_request","request":{"subtype":"interrupt"}}`),
			claudeSays(`{"still_queued":[]}`))},
		{"dropped by the interrupt", steps(dropOf("id2", false), interrupted("id2"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stopped := make(chan struct{})
			f := rewinding(canRewind, steps(user("id2"), signal(stopped), tc.stop)...)
			p, sid := startOpen(t, nil, f)
			w := p.prompt(t, sid, "go on")
			wait(t, stopped, "the prompt written")
			p.cancelNow(t, sid)
			stopsWith(t, w, "cancelled")
			if got := p.takeBack(t, sid); got != (TakeBackResponse{Outcome: TakenBack, Text: "go on"}) {
				t.Errorf("%+v", got)
			}
			p.closed(t, sid, f)
		})
	}
}

// What can't be taken back is kept, and claude is asked once at most: a
// prompt it answered; one after which it went on to other work (a
// background task's report it ran at once), or that it refused to rewind;
// one steered; and on a claude that can't rewind.
func TestTakeBackKept(t *testing.T) {
	running := steps(claudetest.Send(running), echo("id2"))
	answeredTurn := steps(echo("id2"), result(names("id2")), claudetest.Send(idle))
	rewindAsked := claudetest.Expect(`{"type":"control_request","request":{"subtype":"rewind_conversation","target_message_uuid":"id2"}}`)
	for _, tc := range []struct {
		name          string
		init          string
		before, after []claudetest.Step // claude's, from the prompt's user message to the stop and after it
		stop, steer   bool
		answered      bool // the turn ends before the stop
		later         bool // wait for claude's work after the stop before asking
		want          TakeBackResponse
	}{
		{name: "answered", init: canRewind, before: answeredTurn,
			want: TakeBackResponse{Outcome: Kept, Reason: "notStopped"}},
		{name: "answered, then stopped", init: canRewind, before: answeredTurn, stop: true, answered: true,
			after: steps(claudetest.Expect(`{"type":"control_request","request":{"subtype":"interrupt"}}`), claudeSays(`{"still_queued":[]}`)),
			want:  TakeBackResponse{Outcome: Kept, Reason: "notStopped"}},
		{name: "work after the stop", init: canRewind, before: running, stop: true, later: true,
			// A background task's report claude had queued: it runs at once.
			after: steps(interrupted("id2"), claudetest.Send(`{"type":"system","subtype":"session_state_changed","state":"running"}`),
				sendf(`{"type":"system","subtype":"status","status":"requesting"}`)),
			want: TakeBackResponse{Outcome: Kept, Reason: "laterWork"}},
		{name: "refused", init: canRewind, before: running, stop: true,
			after: steps(interrupted("id2"), rewindAsked,
				claudeSays(`{"rewound":false,"prefillText":null,"precedingAssistantUuid":null,"error":"turn running","reason":"turn_running"}`)),
			want: TakeBackResponse{Outcome: Kept, Reason: "refused", Detail: "turn_running"}},
		{name: "refused with no reason", init: canRewind, before: running, stop: true,
			after: steps(interrupted("id2"), rewindAsked, claudeSays(`{"rewound":false}`)),
			want:  TakeBackResponse{Outcome: Kept, Reason: "refused"}},
		// Answers of no shape claude was seen to give: whether it cut can't
		// be told, and the client is told so, apart from a refusal.
		{name: "another message rewound", init: canRewind, before: running, stop: true,
			after: steps(interrupted("id2"), rewindAsked, claudeSays(`{"rewound":true,"targetMessageUuid":"other"}`)),
			want:  TakeBackResponse{Outcome: Kept, Reason: "unknownReply", Detail: "keys rewound,targetMessageUuid"}},
		{name: "an answer with no rewound", init: canRewind, before: running, stop: true,
			after: steps(interrupted("id2"), rewindAsked, claudeSays(`{}`)),
			want:  TakeBackResponse{Outcome: Kept, Reason: "unknownReply", Detail: "no keys"}},
		{name: "an answer in another shape", init: canRewind, before: running, stop: true,
			after: steps(interrupted("id2"), rewindAsked, claudeSays(`{"cut":true,"removed":["id2"],"prefill":"go on"}`)),
			want:  TakeBackResponse{Outcome: Kept, Reason: "unknownReply", Detail: "keys cut,prefill,removed"}},
		{name: "rewound not a flag", init: canRewind, before: running, stop: true,
			after: steps(interrupted("id2"), rewindAsked, claudeSays(`{"rewound":"yes","targetMessageUuid":"id2"}`)),
			want:  TakeBackResponse{Outcome: Kept, Reason: "unknownReply", Detail: "keys rewound,targetMessageUuid"}},
		{name: "an answer not an object", init: canRewind, before: running, stop: true,
			after: steps(interrupted("id2"), rewindAsked, claudeSays(`true`)),
			want:  TakeBackResponse{Outcome: Kept, Reason: "unknownReply", Detail: "not an object"}},
		{name: "an older claude", init: `{}`, before: running, stop: true, after: interrupted("id2"),
			want: TakeBackResponse{Outcome: Kept, Reason: "unsupported"}},
		{name: "a claude without the request", init: canRewind, before: running, stop: true,
			after: steps(interrupted("id2"), rewindAsked,
				claudetest.Send(`{"type":"control_response","response":{"subtype":"error","request_id":"$req",`+
					`"error":"Unsupported control request subtype: rewind_conversation","error_code":"unsupported_request"}}`)),
			want: TakeBackResponse{Outcome: Kept, Reason: "unsupported", Detail: "Unsupported control request subtype: rewind_conversation"}},
		{name: "steered", init: canRewind, before: steps(running, claudetest.Expect(`{"type":"user","uuid":"id3"}`)), stop: true, steer: true,
			after: steps(claudetest.Expect(`{"type":"control_request","request":{"subtype":"cancel_async_message","message_uuid":"id3"}}`),
				claudeSays(`{"cancelled":false}`), interrupted("id2")),
			want: TakeBackResponse{Outcome: Kept, Reason: "steered"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := make(chan struct{})
			f := rewinding(tc.init, steps(user("id2"), tc.before, signal(at), tc.after)...)
			p, sid := startOpen(t, nil, f)
			w := p.prompt(t, sid, "go on")
			if tc.steer {
				eventually(t, "the turn running", func() bool { _, a := p.queue(t, sid); return a == "id2" })
				if _, err := steering.Steer(t.Context(), p.AgentConn, string(sid), steerText("also")); err != nil {
					t.Fatal(err)
				}
			}
			wait(t, at, "the stop's place")
			switch {
			case !tc.stop:
			case tc.answered:
				stopsWith(t, w, "end_turn")
				p.cancelNow(t, sid)
			default:
				eventually(t, "the turn running", func() bool { _, a := p.queue(t, sid); return a == "id2" })
				p.cancelNow(t, sid)
			}
			if !tc.answered {
				stopReason(w)
			}
			if tc.later {
				s, _ := p.agent.session(sid)
				eventually(t, "claude's work after the stop", func() bool {
					s.mu.Lock()
					defer s.mu.Unlock()
					return s.last.later
				})
			}
			got := p.takeBack(t, sid)
			if tc.want.Reason == "refused" && tc.want.Detail == "" {
				got.Detail = ""
			}
			if got != tc.want {
				t.Errorf("%+v", got)
			}
			<-f.Played()
			p.closed(t, sid, f) // claude was asked only what its script expects
		})
	}
}

// A background subagent started before the prompt goes on through the
// stop and the take-back, and its report comes after: nothing stops it
// (claude's script has no stop_task), and the client gets its end and
// the report's turn.
func TestTakeBackLeavesBackgroundWork(t *testing.T) {
	stopped, taken := make(chan struct{}), make(chan struct{})
	f := rewinding(canRewind, steps(
		user("id2"), echo("id2"),
		assistant(`{"type":"tool_use","id":"toolu_B","name":"Agent","input":{"description":"Helper","prompt":"count","run_in_background":true}}`),
		sendf(`{"type":"system","subtype":"task_started","task_id":"agentB","tool_use_id":"toolu_B","task_type":"local_agent","is_backgrounded":true}`),
		sendf(`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_B","content":"Async agent launched"}]}}`),
		result(names("id2")), claudetest.Send(idle),
		user("id3"), claudetest.Send(running), signal(stopped),
		dropOf("id3", false), echo("id3"), interrupted("id3"), rewound("id3", "and this"),
		claudetest.Until(taken),
		sendf(`{"type":"system","subtype":"task_updated","task_id":"agentB","patch":{"status":"completed","end_time":9}}`),
		sendf(`{"type":"system","subtype":"task_notification","task_id":"agentB","tool_use_id":"toolu_B","status":"completed","summary":"Helper"}`),
		claudetest.Send(running), sendf(`{"type":"system","subtype":"status","status":"requesting"}`),
		sendf(`{"type":"assistant","message":{"id":"msg_R","model":"m","content":[{"type":"text","text":"Helper reported."}]}}`),
		result(`"origin":{"kind":"task-notification"}`), claudetest.Send(idle),
	)...)
	p, sid := startOpen(t, nil, f)
	stopsWith(t, p.prompt(t, sid, "start a helper"), "end_turn")
	w := p.prompt(t, sid, "and this")
	wait(t, stopped, "the second prompt written")
	p.cancelNow(t, sid)
	stopsWith(t, w, "cancelled")
	if got := p.takeBack(t, sid); got != (TakeBackResponse{Outcome: TakenBack, Text: "and this"}) {
		t.Errorf("%+v", got)
	}
	close(taken)
	eventually(t, "the report", func() bool { return slices.Contains(p.texts(), "text:msg_R:Helper reported.") })
	<-f.Played()
	p.closed(t, sid, f)
}

// A take-back that waits for the stopped turn's end ends at once when
// another prompt comes first: session/prompt answered cancelled before
// claude's result, so the client may send again while claude still ends
// the stopped turn. The stopped prompt stays in the conversation (kept,
// laterWork), claude isn't asked to rewind, and the next prompt is
// untouched: it ends at its own result, and is its own last prompt.
func TestTakeBackOvertakenByAPrompt(t *testing.T) {
	stopped, next, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	released := sync.OnceFunc(func() { close(release) })
	t.Cleanup(released)
	f := rewinding(canRewind, steps(
		user("id2"), claudetest.Send(running), signal(stopped),
		dropOf("id2", false),
		claudetest.Expect(`{"type":"control_request","request":{"subtype":"interrupt"}}`), claudeSays(`{"still_queued":[]}`),
		user("id3"), signal(next), claudetest.Until(release),
		// claude ends the stopped turn only now.
		echo("id2"),
		sendf(`{"type":"user","uuid":"mark-id2","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]}}`),
		sendf(`{"type":"result","subtype":"error_during_execution","is_error":true,"terminal_reason":"aborted_streaming",`+names("id2")+`}`),
		claudetest.Send(idle),
		echo("id3"), result(names("id3")), claudetest.Send(idle),
	)...)
	p, sid := startOpen(t, nil, f)
	w := p.prompt(t, sid, "go on")
	wait(t, stopped, "the prompt written")
	p.cancelNow(t, sid)
	stopsWith(t, w, "cancelled")
	asked := p.askTakeBack(t, sid)
	s, _ := p.agent.session(sid)
	eventually(t, "the take-back waiting", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.last.asked
	})
	w3 := p.prompt(t, sid, "something else")
	wait(t, next, "the next prompt written")
	if got := p.takeBackAnswer(t, asked); got != (TakeBackResponse{Outcome: Kept, Reason: "laterWork"}) {
		t.Errorf("%+v", got)
	}
	released()
	stopsWith(t, w3, "end_turn")
	if got := p.takeBack(t, sid); got != (TakeBackResponse{Outcome: Kept, Reason: "notStopped"}) {
		t.Errorf("the next prompt: %+v", got)
	}
	<-f.Played()
	p.closed(t, sid, f) // no rewind written
}

// A prompt a cancel overtook before the agent wrote it to claude is
// answered cancelled, and claude never has it: it is taken back with no
// rewind, whether the prompt before it had ended or was stopped by the
// same cancel; that one stays in the conversation, never rewound in its
// place.
func TestTakeBackNeverSent(t *testing.T) {
	interrupt := claudetest.Expect(`{"type":"control_request","request":{"subtype":"interrupt"}}`)
	for _, tc := range []struct {
		name          string
		before, after []claudetest.Step // claude's, for the first prompt, before the cancel and after it
		first         string            // the first prompt's stop reason
	}{
		{"after an answered prompt",
			steps(user("id2"), echo("id2"), result(names("id2")), claudetest.Send(idle)),
			steps(interrupt, claudeSays(`{"still_queued":[]}`)), "end_turn"},
		{"beside a prompt the same cancel stopped",
			steps(user("id2"), claudetest.Send(running), echo("id2")),
			interrupted("id2"), "cancelled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := make(chan struct{})
			f := rewinding(canRewind, steps(tc.before, signal(at), tc.after)...)
			// Asked to rewind the first prompt, claude would.
			f.Respond(`{"type":"control_request","request":{"subtype":"rewind_conversation"}}`,
				`{"type":"control_response","response":{"subtype":"success","request_id":"$req","response":{"rewound":true,"targetMessageUuid":"id2","prefillText":"go on"}}}`)
			p, sid := startOpen(t, nil, f)
			registering, release := make(chan struct{}), make(chan struct{})
			var n atomic.Int32
			p.agent.pause = func(at string) {
				if at == "register" && n.Add(1) == 2 {
					close(registering)
					<-release
				}
			}
			w := p.prompt(t, sid, "go on")
			wait(t, at, "the first prompt under way")
			if tc.first == "end_turn" {
				stopsWith(t, w, "end_turn")
			} else {
				eventually(t, "the turn running", func() bool { _, a := p.queue(t, sid); return a == "id2" })
			}
			w2 := p.prompt(t, sid, "and this")
			wait(t, registering, "the second prompt setting up")
			p.cancelNow(t, sid)
			s, _ := p.agent.session(sid)
			eventually(t, "the cancel taken", func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				return s.cancelSeq > 0
			})
			close(release)
			stopsWith(t, w2, "cancelled")
			if tc.first == "cancelled" {
				stopsWith(t, w, "cancelled")
			}
			<-f.Played()
			if got := p.takeBack(t, sid); got != (TakeBackResponse{Outcome: TakenBack, Text: "and this"}) {
				t.Errorf("%+v", got)
			}
			if got := p.takeBack(t, sid); got != (TakeBackResponse{Outcome: Kept, Reason: "asked"}) {
				t.Errorf("again: %+v", got)
			}
			if r := responded(f); slices.ContainsFunc(r, func(l string) bool { return strings.Contains(l, "rewind_conversation") }) {
				t.Errorf("claude was asked to rewind: %q", r)
			}
			p.closed(t, sid, f) // nor did it get the second prompt
		})
	}
}

// A rewind claude answers with no prefillText still gives the prompt's
// text back: the agent's own copy of what it sent.
func TestTakeBackWithNoPrefill(t *testing.T) {
	stopped := make(chan struct{})
	f := rewinding(canRewind, steps(user("id2"), claudetest.Send(running), echo("id2"), signal(stopped), interrupted("id2"),
		claudetest.Expect(`{"type":"control_request","request":{"subtype":"rewind_conversation","target_message_uuid":"id2"}}`),
		claudeSays(`{"rewound":true,"targetMessageUuid":"id2"}`))...)
	p, sid := startOpen(t, nil, f)
	w := p.prompt(t, sid, "go on")
	wait(t, stopped, "the turn under way")
	eventually(t, "the turn running", func() bool { _, a := p.queue(t, sid); return a == "id2" })
	p.cancelNow(t, sid)
	stopsWith(t, w, "cancelled")
	if got := p.takeBack(t, sid); got != (TakeBackResponse{Outcome: TakenBack, Text: "go on"}) {
		t.Errorf("%+v", got)
	}
	p.closed(t, sid, f)
}
