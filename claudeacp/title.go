package claudeacp

import (
	"encoding/json"
	"strings"
	"sync"
	"time"

	acp "github.com/afrase/acp-go/unstable"

	"github.com/afrase/claude-acp-go/claudeagent/sessions"
)

// A session's title. Under an SDK claude doesn't name a session itself,
// so after each of the user's turns the agent reads the title claude
// keeps in the transcript (a /rename, or one named before); until there
// is one, it asks claude once to make one from the conversation so far
// (generate_session_title, which claude has but doesn't document) and to
// keep it. Each new title goes to the client. Nothing goes when that
// fails: a client names the session itself until it hears.

// titleText is how much of the conversation, at its end, a title is made
// from; titleMin is the least worth naming.
const (
	titleText = 1000
	titleMin  = 10
)

// titles is what a session keeps for its title.
type titles struct {
	mu    sync.Mutex
	text  string // the conversation's latest words: prompts and top-level answers
	cmd   string // a prompt that ran a slash command, heard once the model answers it
	sent  string // the title the client has
	asked bool   // claude was asked to make one
	busy  bool   // a look is under way
}

// heard adds the model's words to what a title is made from: the main
// agent's (stream ""), not a subagent's. A slash command they answer (a
// skill's) counts first.
func (t *titles) heard(stream, text string) {
	if text == "" || stream != "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cmd != "" {
		t.addLocked(t.cmd)
		t.cmd = ""
	}
	t.addLocked(text)
}

// prompted adds a prompt's words to what a title is made from. One that
// runs a slash command (command) waits for the model's answer: one claude
// answers itself (/autocompact 300k, /cost) says nothing a title is of,
// so the next prompt is the first that names the session.
func (t *titles) prompted(text string, command bool) {
	if text == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cmd = ""
	if command {
		t.cmd = text
		return
	}
	t.addLocked(text)
}

// addLocked adds words to what a title is made from, keeping the last
// titleText bytes.
func (t *titles) addLocked(text string) {
	t.text += text + "\n"
	if n := len(t.text); n > titleText {
		t.text = strings.ToValidUTF8(t.text[n-titleText:], "")
	}
}

// heardBefore adds the words of a reopened session's history ms, so a
// title claude makes for it is of the conversation, not of the turn
// after the load alone. Tags (a command's, a reminder's) aren't words.
func (t *titles) heardBefore(ms []sessions.Message) {
	for _, m := range ms {
		var msg struct {
			Content json.RawMessage `json:"content"`
		}
		if m.ParentToolUseID != "" || json.Unmarshal(m.Message, &msg) != nil {
			continue
		}
		var text string
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(msg.Content, &text) != nil && json.Unmarshal(msg.Content, &blocks) == nil {
			var parts []string
			for _, b := range blocks {
				if b.Type == "text" {
					parts = append(parts, b.Text)
				}
			}
			text = strings.Join(parts, "\n")
		}
		if text = strings.TrimSpace(text); text != "" && !strings.HasPrefix(text, "<") {
			t.mu.Lock()
			t.addLocked(text)
			t.mu.Unlock()
		}
	}
}

// reset is the conversation starting over (/clear): it is named anew.
func (t *titles) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.text, t.cmd, t.asked = "", "", false
}

// look starts a look for the title: false when one is under way.
func (t *titles) look() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.busy {
		return false
	}
	t.busy = true
	return true
}

// found ends a look that found title ("" for none): true when it is news
// to the client, which now has it.
func (t *titles) found(title string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.busy = false
	news := title != "" && title != t.sent
	if news {
		t.sent = title
	}
	return news
}

// toMake is the text claude makes a title from, the first time there is
// enough of it; false after, and until then.
func (t *titles) toMake() (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.asked || len(strings.TrimSpace(t.text)) < titleMin {
		return "", false
	}
	t.asked = true
	return t.text, true
}

// retitle looks for the session's title, after a turn of the user's, on
// a goroutine of its own: a look that is under way is enough.
func (s *session) retitle() {
	if !s.title.look() {
		return
	}
	s.bg.Go(func() {
		title := s.findTitle()
		if s.title.found(title) {
			now := time.Now().UTC().Format(time.RFC3339)
			s.update(acp.SessionUpdate{SessionUpdate: "session_info_update", SessionInfoUpdate: &acp.SessionInfoUpdate{
				Title: acp.Nullable[string]{Value: &title, Present: true}, UpdatedAt: acp.Nullable[string]{Value: &now, Present: true},
			}})
		}
	})
}

// findTitle is the title in the session's transcript, else the one claude
// makes, the first time it is asked; "" when there is none.
func (s *session) findTitle() string {
	store := sessions.Store{ConfigDir: s.a.cfg.ConfigDir}
	if info, err := store.Get(s.id, s.cwd); err == nil && info.CustomTitle != "" {
		return info.CustomTitle
	}
	text, ok := s.title.toMake()
	if !ok {
		return ""
	}
	req := struct {
		Description string `json:"description"`
		Persist     bool   `json:"persist"` // claude keeps it in the transcript
	}{text, true}
	var r struct {
		Title *string `json:"title"`
	}
	err := s.cs.Request(s.a.ctx, "generate_session_title", req, &r)
	if err != nil || r.Title == nil {
		s.log.Info("no title from claude", "err", err)
		return ""
	}
	return strings.TrimSpace(*r.Title)
}
