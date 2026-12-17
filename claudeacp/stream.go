package claudeacp

import (
	"encoding/json"
	"strings"

	acp "github.com/afrase/acp-go/unstable"

	"github.com/afrase/claude-acp-go/claudeagent"
)

// stream is what the reader keeps of claude's stream: the message each
// stream is writing and its text so far, so a completed message sends
// only what didn't stream; and the session's context use.
type stream struct {
	msgs      map[string]*streamed // by parent tool use id; "" at the top
	model     string               // the model of the last top-level message
	errorKind string               // the API error the last top-level message named
	usage     claudeagent.Usage    // the last top-level message's
	used      int                  // tokens in the context window
	counted   bool                 // a top-level message said its counts, this turn
	local     []string             // what slash commands claude ran itself printed, this turn (noticeText)
	refused   string               // why the model refused, this turn
	noticed   map[string]bool      // tool uses a notice was sent for, this turn
	login     bool                 // claude said it isn't signed in, this turn
	own       map[string]bool      // the uuids of claude's own top-level messages ("<synthetic>") handled
	lastSpend spend                // the last result's modelUsage; nil before the first
}

// streamed is a message being written: its API id, the text and thinking
// streamed by block index, and how many completed blocks have come.
type streamed struct {
	id     string
	blocks map[int]*strings.Builder
	done   int
}

func (st *stream) init() {
	st.msgs, st.noticed, st.own = map[string]*streamed{}, map[string]bool{}, map[string]bool{}
}

// handle maps one of claude's messages: to updates, and to turns'
// starts and ends.
func (s *session) handle(m claudeagent.Message) {
	switch m := m.(type) {
	case *claudeagent.StreamEvent:
		s.streamEvent(m)
	case *claudeagent.Assistant:
		s.assistant(m)
	case *claudeagent.User:
		s.user(m)
	case *claudeagent.ToolProgress:
		s.tools.progress(m)
	case *claudeagent.PermissionDenied:
		s.tools.denied(m)
	case *claudeagent.Result:
		s.result(m)
	case *claudeagent.SessionState:
		s.sessionState(m.State)
	case *claudeagent.SystemInit:
		s.followInit(m)
		s.cmds.terminalOnly(m.TerminalSlashCommands)
	case *claudeagent.CommandsChanged:
		s.cmds.changed(m.Commands)
	case *claudeagent.ConversationReset:
		s.plan.reset()
		s.title.reset()
	case *claudeagent.Status:
		s.cfg.modeChanged(m.PermissionMode)
		switch {
		case m.Status == "requesting": // new work: what stopped can't ask the API again
			s.mu.Lock()
			s.dropTop = false
			s.workSeenLocked()
			s.mu.Unlock()
		case m.Status == "compacting":
			s.tools.compacting(m.UUID)
		case m.CompactResult != "":
			s.tools.compactEnded(m.CompactResult, m.CompactError)
		}
	case *claudeagent.Informational:
		s.notice(m)
	case *claudeagent.ModelRefusalFallback:
		s.modelFallback(m)
	case *claudeagent.ModelRefusalNoFallback:
		s.refusedNoFallback(m)
	case *claudeagent.MemoryRecall:
		s.tools.memoryRecall(m)
	case *claudeagent.LocalCommandOutput:
		s.localOutput(m)
	case *claudeagent.ElicitationComplete:
		s.elicitationDone(m)
	case *claudeagent.CompactBoundary:
		s.tools.compacted(m)
		if c := m.CompactMetadata; c != nil && c.PostTokens != nil && *c.PostTokens > 0 {
			s.st.used = *c.PostTokens
			s.usage(nil, nil)
		}
	case *claudeagent.TaskStarted:
		s.tools.shellStarted(m)
		s.taskStarted(m)
	case *claudeagent.TaskUpdated:
		s.tools.shellUpdated(m)
		s.taskUpdated(m)
	case *claudeagent.TaskNotification:
		s.tools.shellEnded(m)
		s.tools.subagentEnded(m)
		s.taskNotification(m)
	case *claudeagent.RateLimit:
		// Not before a message has counted the context, as
		// claude-agent-acp: it would show the session at zero.
		if s.st.used > 0 {
			s.usage(nil, map[string]any{"_claude/rateLimit": m.Info})
		}
	}
}

// user is a user message: tools' results, or the echo of a prompt.
func (s *session) user(m *claudeagent.User) {
	why := nonExecutions(m.ToolResultMeta)
	for _, b := range m.Message.Content {
		if b.Type != "tool_result" {
			continue
		}
		var structured json.RawMessage
		if len(m.Message.Content) == 1 { // else whose it is can't be told
			structured = m.ToolUseResult
		}
		if !s.plan.result(b, structured) {
			s.tools.result(b, structured, why[b.ToolUseID])
		}
		s.resumed(b.ToolUseID, structured)
	}
	if m.UUID != "" {
		s.echo(m.UUID)
	}
}

// sessionState is claude's session going idle, running or waiting.
func (s *session) sessionState(state string) {
	s.mu.Lock()
	ends := state == "idle" && s.owedIdle == 0 && s.active != nil // a turn ends with no result
	why := endedTurn
	if ends && s.active.cancelled {
		why = endedCancel
	}
	s.mu.Unlock()
	if ends {
		s.tools.end(why)
	}
	s.mu.Lock()
	s.stateLocked(state)
	s.mu.Unlock()
}

func (s *session) streamEvent(m *claudeagent.StreamEvent) {
	key, ev := m.ParentToolUseID, m.Event
	switch ev.Type {
	case "message_start":
		if ev.Message == nil {
			return
		}
		s.st.msgs[key] = &streamed{id: ev.Message.ID, blocks: map[int]*strings.Builder{}}
		s.tools.newMessage(key)
		if key == "" {
			s.st.model = ev.Message.Model
			if ev.Message.Usage != nil {
				s.st.usage = *ev.Message.Usage
				s.contextUsed()
			}
		}
	case "content_block_start":
		if b := ev.ContentBlock; b != nil && isToolUse(b.Type) && !isPlanTool(key, b.Name) {
			s.tools.start(key, ev.Index, b)
		}
	case "content_block_delta":
		msg := s.st.msgs[key]
		if msg == nil || ev.Delta == nil {
			return
		}
		var kind, text string
		switch ev.Delta.Type {
		case "text_delta":
			kind, text = "agent_message_chunk", ev.Delta.Text
		case "thinking_delta":
			kind, text = "agent_thought_chunk", ev.Delta.Thinking
		case "input_json_delta":
			s.tools.delta(key, ev.Index, ev.Delta.PartialJSON)
			return
		default:
			return
		}
		if text == "" {
			return
		}
		b := msg.blocks[ev.Index]
		if b == nil {
			b = new(strings.Builder)
			msg.blocks[ev.Index] = b
		}
		b.WriteString(text)
		s.chunk(kind, key, msg.id, acp.ContentBlock{Text: &acp.TextContent{Text: text}})
	case "message_delta":
		if key == "" {
			s.messageDelta(ev)
		}
	}
}

// messageDelta is the end of a top-level message: why it stopped, and its
// counts.
func (s *session) messageDelta(ev claudeagent.Event) {
	if ev.Delta != nil && ev.Delta.StopReason == "refusal" {
		s.refusal(ev.Delta.StopDetails, "")
	}
	if ev.Usage == nil {
		return
	}
	// Its counts are the message's so far; one it leaves out (zero)
	// stays as it was.
	u, d := &s.st.usage, ev.Usage
	for _, f := range []struct{ to, from *int }{
		{&u.InputTokens, &d.InputTokens}, {&u.OutputTokens, &d.OutputTokens},
		{&u.CacheReadInputTokens, &d.CacheReadInputTokens}, {&u.CacheCreationInputTokens, &d.CacheCreationInputTokens},
	} {
		if *f.from != 0 {
			*f.to = *f.from
		}
	}
	s.contextUsed()
}

// assistant is a completed block of a message (claude writes one message
// per block, sharing the message's id): what of its text and thinking
// didn't stream goes now, which is all of it when nothing streamed.
func (s *session) assistant(m *claudeagent.Assistant) {
	key, id := m.ParentToolUseID, m.Message.ID
	if key == "" && !s.top(m) {
		return
	}
	msg := s.st.msgs[key]
	if msg == nil || msg.id != id {
		msg = &streamed{id: id, blocks: map[int]*strings.Builder{}}
		s.st.msgs[key] = msg
	}
	if id == "" {
		id = m.UUID
	}
	for _, b := range m.Message.Content {
		var sent string
		if sb := msg.blocks[msg.done]; sb != nil {
			sent = sb.String()
		}
		msg.done++
		switch b.Type {
		case "text":
			s.title.heard(key, modelText(m, b.Text))
			if rest, ok := strings.CutPrefix(b.Text, sent); ok && rest != "" {
				s.chunk("agent_message_chunk", key, id, acp.ContentBlock{Text: &acp.TextContent{Text: rest}})
				if key == "" && m.Message.Model == synthetic {
					s.ownText()
				}
			}
		case "thinking":
			if rest, ok := strings.CutPrefix(b.Thinking, sent); ok && rest != "" {
				s.chunk("agent_thought_chunk", key, id, acp.ContentBlock{Text: &acp.TextContent{Text: rest}})
			}
		case "image":
			if img, ok := imageOf(b); ok {
				s.chunk("agent_message_chunk", key, id, acp.ContentBlock{Image: img})
			}
		default:
			switch {
			case isToolUse(b.Type) && isPlanTool(key, b.Name): // the main agent's plan, not a call
				s.plan.input(b)
			case isToolUse(b.Type):
				s.plan.watch(key, b)
				s.tools.input(key, b)
			case strings.HasSuffix(b.Type, "_tool_result"): // a server tool's, which the API ran
				s.tools.result(b, nil, nonExecution{})
			}
		}
	}
}

// modelText is text of m as the model's words: none when claude wrote m
// itself ("<synthetic>": a slash command's output, an API error), which
// says nothing a title is of.
func modelText(m *claudeagent.Assistant, text string) string {
	if m.Message.Model == synthetic {
		return ""
	}
	return text
}

// top is what a top-level message says of the session; false when its
// content isn't shown: one claude sent before, again after a /compact
// that followed it (a slash command's output, 2.1.346, under a new
// message id but its uuid), or the stand-in text of a turn that fails
// asking for a sign-in.
func (s *session) top(m *claudeagent.Assistant) bool {
	if m.Message.Model == synthetic && m.UUID != "" {
		if s.st.own[m.UUID] {
			return false
		}
		s.st.own[m.UUID] = true
	}
	if signIn(m) {
		s.st.login = true
		return false
	}
	// claude's own messages (an API error, a limit, a command's output)
	// are "<synthetic>": the session's model is the last real one's, as
	// claude-agent-acp keeps it. Their error still counts.
	if m.Message.Model != synthetic {
		s.st.model = m.Message.Model
	}
	s.st.errorKind = m.Error
	if m.Message.StopReason == "refusal" {
		s.refusal(m.Message.StopDetails, "")
	}
	return true
}

// ownText marks the turn claude's own text ("<synthetic>") is of as
// having shown text, as a notice does: the running one, else the next,
// since claude sends a slash command's output before its echo of the
// command (2.1.346). The model's text marks only a running turn: a turn
// claude ran by itself isn't the queued prompt's.
func (s *session) ownText() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.noticedLocked(); t != nil && !s.dropTop {
		t.textSent = true
	}
}

// imageOf is an image block as ACP's image, from its data or its URL;
// false for one with neither.
func imageOf(b claudeagent.Block) (*acp.ImageContent, bool) {
	var src struct {
		Data      string `json:"data"`
		URL       string `json:"url"`
		MediaType string `json:"media_type"`
	}
	_ = json.Unmarshal(b.Source, &src)
	img := &acp.ImageContent{Data: src.Data, MimeType: src.MediaType, URI: src.URL}
	return img, img.Data != "" || img.URI != ""
}

// chunk sends a message or thought chunk. One of a subagent's says whose
// (its Agent call's id); a top-level one of stopped work is dropped. Top-
// level text marks the running turn as having shown text.
func (s *session) chunk(kind, parent, msgID string, c acp.ContentBlock) {
	if parent == "" {
		s.mu.Lock()
		drop := s.dropTop
		if !drop && s.active != nil && kind == "agent_message_chunk" {
			s.active.textSent = true
		}
		s.mu.Unlock()
		if drop {
			return
		}
	}
	s.kids.emit(parent, chunkUpdate(kind, parent, msgID, c))
}

// chunkUpdate is a chunk of a message (kind: user_message_chunk,
// agent_thought_chunk or agent_message_chunk), live or replayed; one of a
// subagent's says whose, parent being its Agent call's id.
func chunkUpdate(kind, parent, msgID string, c acp.ContentBlock) acp.SessionUpdate {
	ch := &acp.ContentChunk{Content: c, MessageID: acp.MessageID(msgID)}
	if parent != "" {
		ch.Meta = claudeCodeMeta{ParentToolUseID: parent}.meta()
	}
	u := acp.SessionUpdate{SessionUpdate: kind}
	switch kind {
	case "user_message_chunk":
		u.UserMessageChunk = ch
	case "agent_thought_chunk":
		u.AgentThoughtChunk = ch
	default:
		u.AgentMessageChunk = ch
	}
	return u
}

// chunkOf is the chunk a chunkUpdate carries.
func chunkOf(u acp.SessionUpdate) *acp.ContentChunk {
	switch {
	case u.UserMessageChunk != nil:
		return u.UserMessageChunk
	case u.AgentThoughtChunk != nil:
		return u.AgentThoughtChunk
	}
	return u.AgentMessageChunk
}
