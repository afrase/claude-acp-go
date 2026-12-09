package claudeacp

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	acp "github.com/afrase/acp-go/unstable"

	"github.com/afrase/claude-acp-go/claudeagent"
)

// TakeBackMethod is an extension of this agent's: it takes back a
// session's last prompt once a cancel has stopped its turn, so the model
// never sees it again. It isn't part of ACP.
//
// claude's rewind_conversation control request cuts the conversation back
// to just before the prompt, in place: the same session and the same
// claude, so background subagents, commands and workflows go on, and
// what they report later lands on the conversation as cut. What the
// stopped turn did goes with the prompt (its text, tool calls and
// results), but not what its commands changed on disk. A prompt claude
// dropped before it reached the conversation (a stop before claude
// echoed it), or never got (a cancel that came before the agent wrote
// it), needs no rewind: it is taken back as it is.
//
// It works only between the stopped turn's end and the next thing claude
// does: claude refuses a rewind while a turn runs, and a turn it ran
// after the stop (a background task's report that was waiting) has the
// prompt in it, so it is never retried. Ask it right after the prompt's
// answer, stopReason "cancelled". The answer says whether it was taken
// back (TakenBack, with the prompt's text) or is still in the
// conversation (Kept, and why): a client then shows it as it did. Kept
// is no error: an error is only for a session that isn't open.
//
// claude's request isn't in its published protocol: it was seen on
// Claude Code 2.1.339, and is asked only of a claude that names the
// capability that goes with it ("rewind_replaces_restart_v1", in its
// answer to initialize). Any other answer than a rewind of the prompt is
// Kept. The transcript keeps the cut messages as a branch nothing
// follows; a session/load shows the conversation as cut, as claude's own
// --resume does.
const TakeBackMethod = "_session/takeBack"

// TakeBackRequest is TakeBackMethod's params: the open session.
type TakeBackRequest struct {
	SessionID string `json:"sessionId"`
}

// TakeBackResponse is TakeBackMethod's answer: Outcome TakenBack and the
// prompt's Text, or Kept and the Reason, one of:
//
//   - "noPrompt": the session has had no prompt;
//   - "notStopped": the last prompt's turn wasn't stopped by a cancel;
//   - "steered": a steer joined the turn;
//   - "asked": a take-back of that prompt was asked before;
//   - "noEnd": claude didn't end the stopped turn in time;
//   - "laterWork": claude went on to other work after it, or a prompt came
//     after it, or is queued;
//   - "unsupported": this claude can't rewind its conversation;
//   - "refused": claude didn't rewind; Detail says what claude said
//     ("turn_running", "target_not_found"…);
//   - "unknownReply": claude answered the rewind in a shape this agent
//     doesn't know, so whether it cut the conversation can't be told;
//     Detail names the answer's keys, for a log. A newer claude may
//     answer so: the prompt may be gone though the answer is Kept.
type TakeBackResponse struct {
	Outcome string `json:"outcome"`
	Text    string `json:"text,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// The outcomes of a take-back.
const (
	TakenBack = "takenBack"
	Kept      = "kept"
)

// rewindCapability is what a claude that can rewind its conversation
// says in its answer to initialize.
const rewindCapability = "rewind_replaces_restart_v1"

// sent is what a take-back needs of a session's last prompt, under the
// session's mu.
type sent struct {
	id      string
	text    string        // its text, for one claude never had
	stopped bool          // a cancel stopped its turn
	steered bool          // a steer joined its turn
	echoed  bool          // claude took it into the conversation
	unsent  bool          // a cancel came before it was written: claude never had it
	ended   chan struct{} // closed once claude is done with it: its turn's result, or a drop
	isOver  bool          // ended is closed
	later   bool          // claude did more after that end
	asked   bool          // a take-back was asked
}

func newSent(id string, content []claudeagent.Block) *sent {
	var words []string
	for _, b := range content {
		if b.Type == "text" {
			words = append(words, b.Text)
		}
	}
	return &sent{id: id, text: strings.Join(words, "\n"), ended: make(chan struct{})}
}

// unsentLocked notes a prompt a cancel overtook before it was written to
// claude, so claude never had it: the last prompt, stopped and over.
func (s *session) unsentLocked(id string, content []claudeagent.Block) {
	p := newSent(id, content)
	p.stopped, p.unsent = true, true
	p.overLocked()
	s.sentLocked(p)
}

// overLocked notes that claude is done with the prompt.
func (p *sent) overLocked() {
	if !p.isOver {
		p.isOver = true
		close(p.ended)
	}
}

// sentLocked makes p the last prompt. The one before stays in claude's
// conversation: a take-back of it that waits for its stopped turn's end
// ends at once, kept as laterWork, rather than wait for a result it
// would no longer know as that prompt's.
func (s *session) sentLocked(p *sent) {
	if q := s.last; q != nil {
		q.later = true
		q.overLocked()
	}
	s.last = p
}

// stoppedLocked notes that a cancel stopped t; held: its result came
// already.
func (s *session) stoppedLocked(t *turn) {
	if p := s.last; p != nil && p.id == t.id {
		p.stopped = true
		if t.held != nil || t.sawResult {
			p.overLocked()
		}
	}
}

// dropped notes claude's answer to a drop of the queued message id:
// cancelled, it never had it.
func (s *session) dropped(id string, cancelled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.last; p != nil && p.id == id && cancelled {
		p.overLocked()
	}
}

// echoedLocked notes claude's echo of a user message.
func (s *session) echoedLocked(id string) {
	if p := s.last; p != nil && p.id == id {
		p.echoed = true
	}
}

// resultSeenLocked notes a result: the end of the last prompt's turn when
// it names the prompt or ends its turn t, else work after that end.
func (s *session) resultSeenLocked(ids []string, t *turn) {
	p := s.last
	switch {
	case p == nil:
	case !p.isOver && (slices.Contains(ids, p.id) || t != nil && t.id == p.id):
		p.overLocked()
	case p.isOver:
		p.later = true
	}
}

// workSeenLocked notes that claude started work: once the last prompt is
// over, it is work after it.
func (s *session) workSeenLocked() {
	if p := s.last; p != nil && p.isOver {
		p.later = true
	}
}

// takeBack answers TakeBackMethod.
func (a *agent) takeBack(ctx context.Context, params json.RawMessage) (*TakeBackResponse, error) {
	var req TakeBackRequest
	if err := json.Unmarshal(params, &req); err != nil {
		return nil, invalidParams("%s: %v", TakeBackMethod, err)
	}
	s, err := a.session(acp.SessionID(req.SessionID))
	if err != nil {
		return nil, err
	}
	return s.takeBack(ctx), nil
}

func kept(reason, detail string) *TakeBackResponse {
	return &TakeBackResponse{Outcome: Kept, Reason: reason, Detail: detail}
}

// takeBack takes back the last prompt, as TakeBackMethod says: once
// claude is done with its stopped turn, and only if claude has done
// nothing since. The rewind is asked once, in its place among the
// session's writes to claude, so a prompt sent after it reaches claude
// after it.
func (s *session) takeBack(ctx context.Context) *TakeBackResponse {
	s.mu.Lock()
	p := s.last
	var why string
	switch {
	case p == nil:
		why = "noPrompt"
	case p.asked:
		why = "asked"
	case !p.stopped:
		why = "notStopped"
	case p.steered:
		why = "steered"
	case p.unsent: // claude never had it: nothing to cut, and nothing before it is
		p.asked = true
		s.mu.Unlock()
		return &TakeBackResponse{Outcome: TakenBack, Text: p.text}
	}
	if why != "" {
		s.mu.Unlock()
		return kept(why, "")
	}
	p.asked = true
	s.mu.Unlock()
	select {
	case <-p.ended:
	case <-ctx.Done():
		return kept("noEnd", ctx.Err().Error())
	case <-s.read:
		return kept("noEnd", "claude is gone")
	case <-s.a.after(backstop):
		return kept("noEnd", "")
	}
	s.mu.Lock()
	switch {
	case p.later || s.last != p || len(s.turns) > 0 || s.closed:
		why = "laterWork"
	case !p.echoed: // dropped before it was written: nothing to cut
		s.mu.Unlock()
		return &TakeBackResponse{Outcome: TakenBack, Text: p.text}
	case !s.cs.Has(rewindCapability):
		why = "unsupported"
	}
	if why != "" {
		s.mu.Unlock()
		return kept(why, "")
	}
	prev, mine := s.nextWriteLocked()
	s.mu.Unlock()
	<-prev
	c, err := s.cs.Begin(ctx, "rewind_conversation", struct {
		TargetMessageUUID string `json:"target_message_uuid"`
	}{p.id})
	close(mine)
	var raw json.RawMessage
	if err == nil {
		err = c.Wait(&raw)
	}
	if ce, ok := errors.AsType[*claudeagent.ControlError](err); ok &&
		(ce.Code == "unsupported_request" || strings.HasPrefix(ce.Message, "Unsupported control request")) {
		return kept("unsupported", ce.Message)
	}
	if err != nil {
		s.log.Info("taking back a prompt", "err", err)
		return kept("refused", err.Error())
	}
	r, shape := rewindOf(raw, p.id)
	switch {
	case shape != "":
		s.log.Warn("claude answered a rewind in a shape this agent doesn't know", "shape", shape)
		return kept("unknownReply", shape)
	case !r.Rewound:
		return kept("refused", r.Reason)
	}
	s.log.Info("took back a prompt", "removed", len(r.RemovedUserMessageUUIDs))
	text := r.PrefillText
	if text == "" {
		text = p.text
	}
	return &TakeBackResponse{Outcome: TakenBack, Text: text}
}

// rewindOf reads claude's answer to a rewind of the user message id, in
// one of the two shapes Claude Code 2.1.339 gives: "rewound" true with
// "targetMessageUuid" id, the conversation cut back to just before it, or
// "rewound" false, nothing cut. Any other answer says nothing sure of
// the conversation, cut or not: shape then names its keys, sorted, for a
// log (never their values, which hold the user's words).
func rewindOf(raw json.RawMessage, id string) (r claudeagent.ConversationRewind, shape string) {
	var fields map[string]json.RawMessage
	var flag struct {
		Rewound *bool `json:"rewound"`
	}
	switch {
	case json.Unmarshal(raw, &fields) != nil || fields == nil:
		return r, "not an object"
	case json.Unmarshal(raw, &flag) != nil || json.Unmarshal(raw, &r) != nil || flag.Rewound == nil ||
		r.Rewound && r.TargetMessageUUID != id:
		keys := slices.Sorted(maps.Keys(fields))
		if len(keys) == 0 {
			return r, "no keys"
		}
		return r, "keys " + strings.Join(keys, ",")
	}
	return r, ""
}
