package claudeacp

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	acp "github.com/afrase/acp-go/unstable"

	"github.com/afrase/claude-acp-go/claudeagent/sessions"
)

// conversation is a session of two turns, the first making a call.
func conversation() []rec {
	return []rec{
		userRec(nthUUID(101), "first"),
		asstRec(nthUUID(102), "msg_1", textBlock("one")),
		asstRec(nthUUID(103), "msg_1", useBlock("toolu_1", "Bash", `{"command":"ls"}`)),
		userRec(nthUUID(104), resultBlocks("toolu_1", "x.go", false)),
		asstRec(nthUUID(105), "msg_2", textBlock("two")),
		userRec(nthUUID(106), "second"),
		asstRec(nthUUID(107), "msg_3", textBlock("three")),
	}
}

// forkAtMeta is the _meta that cuts a fork after messageID.
func forkAtMeta(messageID string) map[string]any {
	return map[string]any{"jetbrains": map[string]any{"air": map[string]any{"fork": map[string]any{"version": 1, "messageId": messageID}}}}
}

// texts is a session's conversation in short, as claude has it now.
func historyTexts(t *testing.T, config, sid, cwd string) []string {
	t.Helper()
	ms, err := sessions.Store{ConfigDir: config}.Messages(sid, cwd)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range ms {
		var msg struct {
			Content json.RawMessage `json:"content"`
		}
		_ = json.Unmarshal(m.Message, &msg)
		var s string
		if json.Unmarshal(msg.Content, &s) != nil {
			var blocks []struct{ Type, Text string }
			_ = json.Unmarshal(msg.Content, &blocks)
			s = blocks[0].Type
			if blocks[0].Text != "" {
				s = blocks[0].Text
			}
		}
		out = append(out, m.Type+":"+s)
	}
	return out
}

// session/fork copies the conversation into a new session in the
// request's folder (from any folder's history: a client moving a session
// needs no copy first) and resumes claude on it; with
// _meta.jetbrains.air.fork it is cut after the message named, by its API
// id or a user message's uuid, the whole message kept. The commands come
// after the answer.
func TestFork(t *testing.T) {
	all := []string{"user:first", "assistant:one", "assistant:tool_use", "user:tool_result", "assistant:two", "user:second", "assistant:three"}
	for _, tc := range []struct {
		name, at string
		want     []string
	}{
		{"whole", "", all},
		{"at an agent message", "msg_1", all[:3]},
		{"at a message's segment", "msg_2:segment:1", all[:5]},
		{"at a user message", nthUUID(106), all[:6]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fake()
			p := start(t, nil, f)
			from, to, sid := t.TempDir(), t.TempDir(), nthUUID(1)
			p.writeHistory(t, from, sid, conversation()...)
			req := &acp.ForkSessionRequest{SessionID: acp.SessionID(sid), Cwd: to}
			if tc.at != "" {
				req.Meta = forkAtMeta(tc.at)
			}
			r, err := p.ForkSession(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			fork := string(r.SessionID)
			if fork == sid || r.Modes == nil {
				t.Errorf("%+v", r)
			}
			if got := historyTexts(t, p.agent.cfg.ConfigDir, fork, to); !slices.Equal(got, tc.want) {
				t.Errorf("fork has %q, want %q", got, tc.want)
			}
			if got := historyTexts(t, p.agent.cfg.ConfigDir, sid, from); !slices.Equal(got, all) {
				t.Errorf("the session has %q", got)
			}
			<-f.Played()
			if sp := f.Spec(); sp.Dir != to || !slices.Contains(sp.Args, "--resume="+fork) {
				t.Errorf("%+v", sp)
			}
			eventually(t, "the commands", func() bool { return slices.Equal(p.replayed(), []string{fork + " commands"}) })
		})
	}
}

// A fork of a session claude has no transcript of is resourceNotFound,
// and one at a message it doesn't have is invalidParams; neither starts
// claude.
func TestForkFails(t *testing.T) {
	p := start(t, nil)
	cwd, sid := t.TempDir(), nthUUID(1)
	p.writeHistory(t, cwd, sid, conversation()...)
	for _, tc := range []struct {
		sid, at string
		code    acp.ErrorCode
	}{
		{nthUUID(2), "", acp.ErrorCodeResourceNotFound},
		{sid, "msg_nothing", acp.ErrorCodeInvalidParams},
	} {
		req := &acp.ForkSessionRequest{SessionID: acp.SessionID(tc.sid), Cwd: cwd}
		if tc.at != "" {
			req.Meta = forkAtMeta(tc.at)
		}
		_, err := p.ForkSession(context.Background(), req)
		var e *acp.Error
		if !errors.As(err, &e) || e.Code != tc.code {
			t.Errorf("%s at %q: %v", tc.sid, tc.at, err)
		}
	}
	ms, _ := sessions.Store{ConfigDir: p.agent.cfg.ConfigDir}.List(cwd, 0, 0)
	if len(ms) != 1 {
		t.Errorf("sessions %+v", ms)
	}
}

// A fork of a session whose only prompt was taken back has nothing to
// copy: the error says so in its data, for a client to start a new session
// instead, and claude isn't started.
func TestForkOfNothing(t *testing.T) {
	p := start(t, nil)
	cwd, sid := t.TempDir(), nthUUID(1)
	p.writeHistory(t, cwd, sid, userRec(nthUUID(101), "plant the beans"),
		rec{"type": "last-prompt", "leafUuid": nil, "explicit": true, "rewound": true, "cutUuid": nthUUID(101)})
	_, err := p.ForkSession(context.Background(), &acp.ForkSessionRequest{SessionID: acp.SessionID(sid), Cwd: cwd})
	var e *acp.Error
	if !errors.As(err, &e) || e.Code != acp.ErrorCodeInvalidParams || string(e.Data) != `{"errorKind":"nothing_to_fork"}` {
		t.Errorf("%v", err)
	}
	if ms, _ := (sessions.Store{ConfigDir: p.agent.cfg.ConfigDir}).List(cwd, 0, 0); len(ms) != 1 {
		t.Errorf("sessions %+v", ms)
	}
}

// A fork whose claude doesn't start leaves no transcript behind to show in
// session/list.
func TestAForkThatDoesntStartIsRemoved(t *testing.T) {
	p := start(t, nil) // no fake claude: the fork's start fails
	cwd, sid := t.TempDir(), nthUUID(1)
	p.writeHistory(t, cwd, sid, conversation()...)
	if _, err := p.ForkSession(context.Background(), &acp.ForkSessionRequest{SessionID: acp.SessionID(sid), Cwd: cwd}); err == nil {
		t.Fatal("the fork started with no claude")
	}
	ms, _ := sessions.Store{ConfigDir: p.agent.cfg.ConfigDir}.List(cwd, 0, 0)
	if len(ms) != 1 || ms[0].ID != sid {
		t.Errorf("sessions %+v", ms)
	}
}

// A fork's commands go once the fork's answer has, as a new session's do.
func TestForkCommands(t *testing.T) {
	p := start(t, nil, started(`{"commands":[{"name":"review","description":"Review a change"}]}`, `null`))
	from, sid := t.TempDir(), nthUUID(1)
	p.writeHistory(t, from, sid, conversation()...)
	r, err := p.ForkSession(context.Background(), &acp.ForkSessionRequest{SessionID: acp.SessionID(sid), Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the fork's commands", func() bool {
		for _, n := range p.notes() {
			if n.SessionID == r.SessionID && n.Update.AvailableCommandsUpdate != nil {
				return true
			}
		}
		return false
	})
}
