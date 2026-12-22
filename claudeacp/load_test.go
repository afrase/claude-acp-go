package claudeacp

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	acp "github.com/afrase/acp-go/unstable"

	"github.com/afrase/claude-acp-go/claudeagent/claudetest"
	"github.com/afrase/claude-acp-go/claudeagent/sessions"
)

// load asks to load session sid in cwd.
func (p *peer) load(sid, cwd string) (*acp.LoadSessionResponse, error) {
	return p.LoadSession(context.Background(), &acp.LoadSessionRequest{SessionID: acp.SessionID(sid), Cwd: cwd, MCPServers: []acp.MCPServer{}})
}

// mustLoad is load, failing the test on an error.
func (p *peer) mustLoad(t *testing.T, sid, cwd string) {
	t.Helper()
	if _, err := p.load(sid, cwd); err != nil {
		t.Fatal(err)
	}
}

// session/load resumes claude on the session and replays its history as
// claude-agent-acp does: the user's messages under claude's uuids, the
// model's under the API's ids, each call with its whole input then its
// result; markers claude adds taken out, a command as typed, hidden
// commands and claude's sign-in message left out, no usage. The commands
// come after.
func TestLoadReplaysHistory(t *testing.T) {
	f := fake()
	p := start(t, nil, f)
	cwd, sid := t.TempDir(), nthUUID(1)
	p.writeHistory(t, cwd, sid,
		userRec("u1", "Fix the bug"),
		asstRec("a1", "msg_1", map[string]any{"type": "thinking", "thinking": "Looking"}),
		asstRec("a2", "msg_1", textBlock("I'll read it.")),
		asstRec("a3", "msg_1", useBlock("toolu_1", "Bash", `{"command":"cat x.go"}`)),
		userRec("u2", resultBlocks("toolu_1", "package x", false), "toolUseResult", map[string]any{"stdout": "package x"}),
		asstRec("a4", "msg_2", textBlock("Fixed.")),
		userRec("caveat", "Caveat: the messages below…", "isMeta", true),
		userRec("u3", "<command-name>/context</command-name><command-message>context</command-message><command-args></command-args>"),
		userRec("u4", "<local-command-stdout>## Context Usage</local-command-stdout>"),
		userRec("u5", "<command-message>review</command-message>\n<command-name>/review</command-name>\n<command-args>main</command-args>"),
		userRec("u6", []any{textBlock("<system-reminder>Branch renamed.</system-reminder>\nGo on"), textBlock("[Request interrupted by user]")}),
		rec{"type": "assistant", "uuid": "a5", "message": map[string]any{"id": "msg_3", "role": "assistant", "model": "<synthetic>",
			"content": []any{textBlock("Not logged in · Please run /login")}}},
	)
	r, err := p.load(sid, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if r.Modes == nil || len(r.ConfigOptions) == 0 {
		t.Errorf("%+v", r)
	}
	want := []string{
		sid + " user u1 Fix the bug",
		sid + " thought msg_1 Looking",
		sid + " text msg_1 I'll read it.",
		sid + " call toolu_1 cat x.go pending",
		sid + " update toolu_1 completed",
		sid + " text msg_2 Fixed.",
		sid + " user u5 /review main",
		sid + " user u6 Go on",
		sid + " user u6 [Request interrupted by user]",
		sid + " commands",
	}
	if got := p.replayed(); !slices.Equal(got, want) {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	<-f.Played()
	if args := f.Spec().Args; !slices.Contains(args, "--resume="+sid) || slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "--session-id") }) {
		t.Errorf("args %q", args)
	}
}

// A replayed edit has the diff claude made, as it had live: a Write over a
// file that was there shows the lines it changed, not a new file, and an
// Edit says where. A new file stays one, and an edit that failed shows
// claude's error.
func TestLoadEdits(t *testing.T) {
	p := start(t, nil, fake())
	cwd, sid := t.TempDir(), nthUUID(1)
	call := func(n, name, input, response string) []rec {
		return []rec{
			asstRec("a"+n, "msg_"+n, useBlock("toolu_"+n, name, input)),
			userRec("r"+n, resultBlocks("toolu_"+n, "done", response == ""), "toolUseResult", json.RawMessage(cmp.Or(response, `"Error: no"`))),
		}
	}
	p.writeHistory(t, cwd, sid, slices.Concat([]rec{userRec("u1", "Write the recipe")},
		call("1", "Write", `{"file_path":"/w/rye.txt","content":"flour\nsalt"}`,
			`{"type":"create","filePath":"/w/rye.txt","content":"flour\nsalt","structuredPatch":[],"originalFile":null}`),
		call("2", "Write", `{"file_path":"/w/rye.txt","content":"flour\nsugar"}`,
			`{"type":"update","filePath":"/w/rye.txt","content":"flour\nsugar","structuredPatch":[{"oldStart":1,"newStart":1,"lines":[" flour","-salt","+sugar"]}],"originalFile":"flour\nsalt"}`),
		call("3", "Edit", `{"file_path":"/w/rye.txt","old_string":"sugar","new_string":"yeast"}`,
			`{"filePath":"/w/rye.txt","structuredPatch":[{"oldStart":4,"newStart":4,"lines":[" water","-sugar","+yeast"]}]}`),
		call("4", "Edit", `{"file_path":"/w/rye.txt","old_string":"milk","new_string":"water"}`, ""),
	)...)
	p.mustLoad(t, sid, cwd)
	got := map[string]string{} // each call's diff and place as the client has them last
	for _, n := range p.notes() {
		var id acp.ToolCallID
		var content []acp.ToolCallContent
		var locations []acp.ToolCallLocation
		switch u := n.Update; {
		case u.ToolCall != nil:
			id, content, locations = u.ToolCall.ToolCallID, u.ToolCall.Content, u.ToolCall.Locations
		case u.ToolCallUpdate != nil:
			id, content, locations = u.ToolCallUpdate.ToolCallID, u.ToolCallUpdate.Content, u.ToolCallUpdate.Locations
		}
		if content != nil {
			b, _ := json.Marshal([]any{content, locations})
			got[string(id)] = string(b)
		}
	}
	want := map[string]string{
		"toolu_1": `[[{"type":"diff","path":"/w/rye.txt","newText":"flour\nsalt"}],[{"path":"/w/rye.txt"}]]`,
		"toolu_2": `[[{"type":"diff","path":"/w/rye.txt","oldText":"flour\nsalt","newText":"flour\nsugar"}],[{"path":"/w/rye.txt","line":1}]]`,
		"toolu_3": `[[{"type":"diff","path":"/w/rye.txt","oldText":"water\nsugar","newText":"water\nyeast"}],[{"path":"/w/rye.txt","line":4}]]`,
	}
	failed := got["toolu_4"]
	delete(got, "toolu_4")
	if !maps.Equal(got, want) {
		t.Errorf("got %q\nwant %q", got, want)
	}
	if !strings.Contains(failed, "done") {
		t.Errorf("the failed edit shows %s, not its error", failed)
	}
}

// A call the history has no result for (claude was stopped while it ran,
// or the session was forked before its result) ends failed, as nothing
// will end it now.
func TestLoadCallWithNoResult(t *testing.T) {
	p := start(t, nil, fake())
	cwd, sid := t.TempDir(), nthUUID(1)
	p.writeHistory(t, cwd, sid, userRec("u1", "Run it"), asstRec("a1", "msg_1", useBlock("toolu_x", "Bash", `{"command":"sleep 100"}`)))
	p.mustLoad(t, sid, cwd)
	want := []string{sid + " user u1 Run it", sid + " call toolu_x sleep 100 pending", sid + " update toolu_x failed", sid + " commands"}
	if got := p.replayed(); !slices.Equal(got, want) {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A prompt claude took into a running turn is kept only as an attachment:
// a load replays it as the user's message where claude took it, under the
// uuid of the message it came from, as the SDK reads it; not one claude
// wrote (a task's end, a meta prompt), nor one the transcript has as a
// user message too.
func TestLoadPromptTakenIntoTurn(t *testing.T) {
	p := start(t, nil, fake())
	cwd, sid := t.TempDir(), nthUUID(1)
	attachment := func(uuid string, fields map[string]any) rec {
		a := map[string]any{"type": "queued_command"}
		maps.Copy(a, fields)
		return rec{"type": "attachment", "uuid": uuid, "attachment": a}
	}
	p.writeHistory(t, cwd, sid,
		userRec("u1", "Fix it"),
		asstRec("a1", "msg_1", useBlock("toolu_1", "Bash", `{"command":"go test"}`)),
		userRec("r1", resultBlocks("toolu_1", "ok", false)),
		attachment("q1", map[string]any{"prompt": "Also add a test", "source_uuid": "src1"}),
		attachment("q2", map[string]any{"prompt": "<task-notification><task-id>b</task-id><status>completed</status></task-notification>",
			"origin": map[string]any{"kind": "task-notification"}}),
		attachment("q3", map[string]any{"prompt": "a reminder", "isMeta": true}),
		attachment("q4", map[string]any{"prompt": "Fix it", "source_uuid": "u1"}),
		asstRec("a2", "msg_2", textBlock("Done, with a test.")),
	)
	p.mustLoad(t, sid, cwd)
	want := []string{
		sid + " user u1 Fix it",
		sid + " call toolu_1 go test pending",
		sid + " update toolu_1 completed",
		sid + " user src1 Also add a test",
		sid + " text msg_2 Done, with a test.",
		sid + " commands",
	}
	if got := p.replayed(); !slices.Equal(got, want) {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Two loads of a session at once run one claude: the second finds the
// session the first opened.
func TestLoadTwiceAtOnce(t *testing.T) {
	p := start(t, nil, fake()) // one claude: a second start would fail
	cwd, sid := t.TempDir(), nthUUID(1)
	p.writeHistory(t, cwd, sid, userRec("u1", "hello"))
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := p.load(sid, cwd)
			errs <- err
		}()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	// Once both are done the session's lock is forgotten.
	p.agent.mu.Lock()
	defer p.agent.mu.Unlock()
	if n := len(p.agent.reopening); n != 0 {
		t.Errorf("%d reopening locks kept", n)
	}
}

// A session claude has no transcript of is resourceNotFound, naming it.
func TestLoadMissing(t *testing.T) {
	p := start(t, nil)
	cwd := t.TempDir()
	for _, sid := range []string{nthUUID(1), "../../etc"} {
		_, err := p.load(sid, cwd)
		var e *acp.Error
		if !errors.As(err, &e) || e.Code != acp.ErrorCodeResourceNotFound || string(e.Data) != `{"uri":"`+sid+`"}` {
			t.Errorf("%s: %v", sid, err)
		}
	}
	if _, err := p.ResumeSession(context.Background(), &acp.ResumeSessionRequest{SessionID: acp.SessionID(nthUUID(3)), Cwd: cwd}); err == nil {
		t.Error("resumed a session claude doesn't have")
	}
	if len(p.notes()) != 0 {
		t.Errorf("sent %q", p.replayed())
	}
}

// A transcript claude has but that can't be read is an internal error,
// not resourceNotFound: the session isn't gone, so a client keeps it.
func TestLoadUnreadable(t *testing.T) {
	p := start(t, nil)
	cwd, sid := t.TempDir(), nthUUID(1)
	p.writeHistory(t, cwd, sid, userRec("u1", "Fix the bug"))
	path := filepath.Join(sessions.Store{ConfigDir: p.agent.cfg.ConfigDir}.ProjectDir(cwd), sid+".jsonl")
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	if f, err := os.Open(path); err == nil { // root reads it anyway
		_ = f.Close()
		t.Skip("the transcript is readable")
	}
	_, err := p.load(sid, cwd)
	var e *acp.Error
	if !errors.As(err, &e) || e.Code != acp.ErrorCodeInternalError || !strings.Contains(e.Message, "history") {
		t.Errorf("%v", err)
	}
}

// A claude that quits on a resume before it answers leaves the session
// not found only when its transcript has gone meanwhile; else it is an
// internal error with what claude said, and the client keeps the session.
func TestResumeClaudeQuits(t *testing.T) {
	for _, tc := range []struct {
		name string
		gone bool // the transcript is removed while claude starts
		code int  // claude's exit code
		want acp.ErrorCode
	}{
		{"transcript there", false, 1, acp.ErrorCodeInternalError},
		{"transcript gone", true, 1, acp.ErrorCodeResourceNotFound},
		{"transcript gone, claude exits with 0", true, 0, acp.ErrorCodeResourceNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd, sid := t.TempDir(), nthUUID(1)
			var path string
			quits := claudetest.New(claudetest.Expect(initRequest),
				claudetest.Do(func() {
					if tc.gone {
						_ = os.Remove(path)
					}
				}),
				claudetest.Exit(tc.code, "Error: settings.json: unexpected token\n"))
			p := start(t, nil, quits)
			p.writeHistory(t, cwd, sid, userRec("u1", "hello"))
			path = filepath.Join(sessions.Store{ConfigDir: p.agent.cfg.ConfigDir}.ProjectDir(cwd), sid+".jsonl")
			_, err := p.ResumeSession(context.Background(), &acp.ResumeSessionRequest{SessionID: acp.SessionID(sid), Cwd: cwd})
			var e *acp.Error
			if !errors.As(err, &e) || e.Code != tc.want {
				t.Fatalf("%v", err)
			}
			if !tc.gone && !strings.Contains(e.Message, "settings.json: unexpected token") {
				t.Errorf("claude's stderr isn't in %q", e.Message)
			}
		})
	}
}

// session/resume resumes claude without the history; a session open
// already is answered as it is, by the same claude, and a load of it
// replays its history again.
func TestResume(t *testing.T) {
	f := fake()
	p := start(t, nil, f) // one claude: a second start would fail
	cwd, sid := t.TempDir(), nthUUID(1)
	p.writeHistory(t, cwd, sid, userRec("u1", "hello"), asstRec("a1", "msg_1", textBlock("hi")))
	for range 2 {
		r, err := p.ResumeSession(context.Background(), &acp.ResumeSessionRequest{SessionID: acp.SessionID(sid), Cwd: cwd})
		if err != nil || r.Modes == nil {
			t.Fatalf("%+v %v", r, err)
		}
	}
	p.mustLoad(t, sid, cwd)
	want := []string{sid + " commands", sid + " commands", sid + " user u1 hello", sid + " text msg_1 hi", sid + " commands"}
	if got := p.replayed(); !slices.Equal(got, want) {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A resumed session's model is the one its history last ran on, which
// claude resumes it on and its answer to initialize doesn't say; not one
// of claude's own messages' ("<synthetic>").
func TestResumedModel(t *testing.T) {
	init := strings.Replace(initAnswer, `"current_model":"claude-opus-5-5",`, "", 1)
	for _, load := range []bool{false, true} {
		p := start(t, nil, started(init, `null`))
		cwd, sid := t.TempDir(), nthUUID(1)
		synth := asstRec("a2", "msg_2", textBlock("API Error: 500"))
		synth["message"].(map[string]any)["model"] = "<synthetic>"
		p.writeHistory(t, cwd, sid, userRec("u1", "hello"), asstRec("a1", "msg_1", textBlock("hi")), synth)
		var opts []acp.SessionConfigOption
		if load {
			r, err := p.LoadSession(context.Background(), &acp.LoadSessionRequest{SessionID: acp.SessionID(sid), Cwd: cwd, MCPServers: []acp.MCPServer{}})
			if err != nil {
				t.Fatal(err)
			}
			opts = r.ConfigOptions
		} else {
			r, err := p.ResumeSession(context.Background(), &acp.ResumeSessionRequest{SessionID: acp.SessionID(sid), Cwd: cwd})
			if err != nil {
				t.Fatal(err)
			}
			opts = r.ConfigOptions
		}
		if got := summary(opts); !strings.Contains(got, "model/model=sonnet[") {
			t.Errorf("load %v: %s", load, got)
		}
	}
}

// A resume of an open session set up otherwise (another folder here)
// starts claude again so, in the mode the session was in; one set up the
// same is answered as it is.
func TestResumeMoved(t *testing.T) {
	f1, f2 := fake(), fake()
	f1.Respond(`{"type":"control_request","request":{"subtype":"set_permission_mode"}}`, controlOK)
	p := start(t, nil, f1, f2)
	cwd, moved, sid := t.TempDir(), t.TempDir(), nthUUID(1)
	p.writeHistory(t, cwd, sid, userRec("u1", "hello"), asstRec("a1", "msg_1", textBlock("hi")))
	resume := func(dir string) {
		t.Helper()
		if _, err := p.ResumeSession(context.Background(), &acp.ResumeSessionRequest{SessionID: acp.SessionID(sid), Cwd: dir}); err != nil {
			t.Fatal(err)
		}
	}
	resume(cwd)
	resume(cwd) // the same: nothing starts
	if _, err := p.SetSessionMode(context.Background(), &acp.SetSessionModeRequest{SessionID: acp.SessionID(sid), ModeID: "plan"}); err != nil {
		t.Fatal(err)
	}
	resume(moved)
	select {
	case <-f1.Exited():
	default:
		t.Error("the first claude runs on")
	}
	spec := f2.Spec()
	args := strings.Join(spec.Args, " ")
	if spec.Dir != moved || !strings.Contains(args, "--resume="+sid) || !strings.Contains(args, "--permission-mode=plan") {
		t.Errorf("claude started in %s with %s", spec.Dir, args)
	}
}
