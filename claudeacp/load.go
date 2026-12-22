package claudeacp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"sync"

	acp "github.com/afrase/acp-go/unstable"

	"github.com/afrase/claude-acp-go/claudeagent"
	"github.com/afrase/claude-acp-go/claudeagent/sessions"
)

// Sessions claude kept: load (claude resumes the session and the history
// is replayed), resume (without the history), and fork (a copy, resumed).
// A session claude has no transcript of is resourceNotFound: clients
// start a new session then, and may forget the old one. An open session
// is answered as it is, unless the request sets it up otherwise (setup's
// fingerprint): then claude is closed and resumes it so.

// startError is what a failed start of claude says. A resume claude
// ended on before it answered is resourceNotFound only when the session's
// transcript is gone by then (claude says "No conversation found"); else
// claude failed for a reason of its own, which the error carries with the
// end of its stderr, and the session is still there.
func (a *agent) startError(resume, cwd string, err error) error {
	var exit *claudeagent.ExitError
	ended := errors.As(err, &exit) || errors.Is(err, claudeagent.ErrExitedBeforeInit)
	if resume != "" && ended && a.transcriptGone(resume, cwd) {
		return notFound(resume)
	}
	return &acp.Error{Code: acp.ErrorCodeInternalError, Message: fmt.Sprintf("Claude didn't start: %v", err)}
}

// transcriptGone says claude has no transcript of session id, for cwd's
// folder or any other.
func (a *agent) transcriptGone(id, cwd string) bool {
	store := sessions.Store{ConfigDir: a.cfg.ConfigDir}
	for _, dir := range []string{cwd, ""} {
		if _, err := store.Messages(id, dir); !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	return true
}

// notFound is the error for a session claude doesn't have.
func notFound(id string) *acp.Error {
	data, _ := json.Marshal(map[string]string{"uri": id})
	return &acp.Error{Code: acp.ErrorCodeResourceNotFound, Message: "Resource not found: " + id, Data: data}
}

func (a *agent) LoadSession(ctx context.Context, req *acp.LoadSessionRequest) (*acp.LoadSessionResponse, error) {
	s, err := a.reopen(ctx, string(req.SessionID), setup{cwd: req.Cwd, dirs: req.AdditionalDirectories,
		mcpServers: req.MCPServers, systemPrompt: req.SystemPrompt, meta: req.Meta}, true)
	if err != nil {
		return nil, err
	}
	modes, opts := s.cfg.state()
	return &acp.LoadSessionResponse{Modes: modes, ConfigOptions: opts}, nil
}

func (a *agent) ResumeSession(ctx context.Context, req *acp.ResumeSessionRequest) (*acp.ResumeSessionResponse, error) {
	s, err := a.reopen(ctx, string(req.SessionID), setup{cwd: req.Cwd, dirs: req.AdditionalDirectories,
		mcpServers: req.MCPServers, systemPrompt: req.SystemPrompt, meta: req.Meta}, false)
	if err != nil {
		return nil, err
	}
	modes, opts := s.cfg.state()
	return &acp.ResumeSessionResponse{Modes: modes, ConfigOptions: opts}, nil
}

// reopen has session id open, set up as su: claude resumes it unless it
// is open already, and with replay its history goes to the client first.
// The commands follow, after the history.
func (a *agent) reopen(ctx context.Context, id string, su setup, replay bool) (*session, error) {
	o, err := a.options(su)
	if err != nil {
		return nil, err
	}
	unlock := a.opening(id)
	defer unlock()
	a.waitClosed(id) // a claude still ending would write over the one resuming it
	s, err := a.session(acp.SessionID(id))
	open := err == nil
	if open && s.setup != su.fingerprint() {
		// The client moved the session (another folder, MCP servers or
		// prompt): claude runs it again so, in the mode it was in, as
		// claude-agent-acp does. Else claude would go on in the old setup.
		o.PermissionMode = s.cfg.currentMode()
		s.close() //nolint:contextcheck // closing runs to its end: the request's ctx doesn't bound it
		open = false
	}
	var t *sessions.Transcript
	var ms []sessions.Message
	if !open || replay {
		if t, ms, _, err = a.findHistory(ctx, id, su.cwd); err != nil && !open {
			return nil, err
		}
	}
	if !open {
		o.Resume = id
		if s, err = a.start(ctx, id, o, su, lastModel(ms)); err != nil {
			return nil, err
		}
		s.title.heardBefore(ms)
	}
	if replay {
		s.replay(ms, t)
	}
	s.cmds.sendAll()
	return s, nil
}

// reopener is the lock on reopening one session, and how many hold it or
// wait for it: the last to let go forgets it.
type reopener struct {
	sync.Mutex
	users int // under the agent's mu
}

// opening has the caller reopen session id alone, so two loads of a
// session at once run one claude, not two; it returns the unlock.
func (a *agent) opening(id string) (unlock func()) {
	a.mu.Lock()
	if a.reopening == nil {
		a.reopening = map[string]*reopener{}
	}
	r := a.reopening[id]
	if r == nil {
		r = new(reopener)
		a.reopening[id] = r
	}
	r.users++
	a.mu.Unlock()
	r.Lock()
	return func() {
		r.Unlock()
		a.mu.Lock()
		defer a.mu.Unlock()
		if r.users--; r.users == 0 {
			delete(a.reopening, id)
		}
	}
}

// NothingToFork is the errorKind, in its data, of session/fork's error for
// a session whose conversation has no messages, as when its only prompt
// was taken back (TakeBackMethod): a client starts a new session instead.
const NothingToFork = "nothing_to_fork"

func (a *agent) ForkSession(ctx context.Context, req *acp.ForkSessionRequest) (*acp.ForkSessionResponse, error) {
	su := setup{cwd: req.Cwd, dirs: req.AdditionalDirectories, mcpServers: req.MCPServers,
		systemPrompt: req.SystemPrompt, meta: req.Meta}
	o, err := a.options(su)
	if err != nil {
		return nil, err
	}
	id := string(req.SessionID)
	a.waitClosed(id) // its transcript is whole once claude has exited
	var from string  // the folder whose history has the session: the open one's, else any
	if s, err := a.session(req.SessionID); err == nil {
		from = s.cwd
	}
	var t *sessions.Transcript
	var ms []sessions.Message
	if t, ms, from, err = a.findHistory(ctx, id, from); err != nil {
		return nil, err
	}
	store := sessions.Store{ConfigDir: a.cfg.ConfigDir}
	var upTo string
	if at := forkAt(req.Meta); at != "" {
		if upTo, err = t.LastRecord(at); err != nil {
			return nil, invalidParams("no message %q in session %s to fork at", at, id)
		}
	}
	fork, err := store.Fork(id, from, sessions.ForkOptions{UpTo: upTo, Cwd: req.Cwd})
	if errors.Is(err, sessions.ErrNothingToFork) {
		e := invalidParams("session %s has no messages to fork", id)
		e.Data = []byte(`{"errorKind":"` + NothingToFork + `"}`)
		return nil, e
	}
	if err != nil {
		return nil, &acp.Error{Code: acp.ErrorCodeInternalError, Message: fmt.Sprintf("Forking the session: %v", err)}
	}
	o.Resume = fork
	s, err := a.start(ctx, fork, o, su, lastModel(ms))
	if err == nil {
		s.title.heardBefore(ms)
	}
	if err != nil {
		// The fork's transcript, made for a session that never ran, goes
		// with it rather than show in session/list.
		if derr := store.Delete(fork, req.Cwd); derr != nil {
			a.log.Warn("removing a fork that didn't start", "err", derr)
		}
		return nil, err
	}
	acp.AfterResponse(ctx, s.cmds.sendAll)
	modes, opts := s.cfg.state()
	return &acp.ForkSessionResponse{SessionID: acp.SessionID(s.id), Modes: modes, ConfigOptions: opts}, nil
}

// lastModel is the model of the last assistant message of ms that the
// model wrote, not claude ("<synthetic>"): the one claude resumes the
// session on.
func lastModel(ms []sessions.Message) string {
	for _, m := range slices.Backward(ms) {
		if m.Type != "assistant" {
			continue
		}
		var msg struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(m.Message, &msg) == nil && msg.Model != "" && msg.Model != synthetic {
			return msg.Model
		}
	}
	return ""
}

// forkAt is the message a fork is cut after, from
// _meta.jetbrains.air.fork {version: 1, messageId} (claude-agent-acp's,
// which any client may send): an API message id or a user message's
// uuid, with any ":segment:N" claude-agent-acp's clients add taken off.
// "" keeps the whole conversation.
func forkAt(meta map[string]any) string {
	m := readMeta[struct {
		JetBrains struct {
			Air struct {
				Fork struct {
					MessageID string `json:"messageId"`
				} `json:"fork"`
			} `json:"air"`
		} `json:"jetbrains"`
	}](meta)
	id, _, _ := strings.Cut(m.JetBrains.Air.Fork.MessageID, ":segment:")
	return id
}

// findHistory is session id's transcript, found once (its subagents and
// queued prompts are read from it too), its messages, and the folder it
// was found for: cwd's, else "" (any project's); resourceNotFound when
// claude has no transcript of it, and an internal error when its
// transcript can't be read, so a client keeps a session it may yet get
// back. ctx ends the search.
func (a *agent) findHistory(ctx context.Context, id, cwd string) (*sessions.Transcript, []sessions.Message, string, error) {
	for _, dir := range []string{cwd, ""} {
		t, err := sessions.Store{ConfigDir: a.cfg.ConfigDir}.Open(ctx, id, dir)
		var ms []sessions.Message
		if err == nil {
			ms, err = t.Messages()
		}
		switch {
		case err == nil:
			return t, ms, dir, nil
		case errors.Is(err, sessions.ErrInvalidID):
			return nil, nil, "", notFound(id)
		case ctx.Err() != nil:
			return nil, nil, "", err
		case !errors.Is(err, fs.ErrNotExist):
			return nil, nil, "", &acp.Error{Code: acp.ErrorCodeInternalError, Message: fmt.Sprintf("Reading the session's history: %v", err)}
		}
		if dir == "" {
			break
		}
	}
	return nil, nil, "", notFound(id)
}
