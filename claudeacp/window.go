package claudeacp

import (
	"context"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"

	acp "github.com/afrase/acp-go/unstable"

	"github.com/afrase/claude-acp-go/claudeagent"
)

// The context window's size is claude's auto-compact window: what
// get_context_usage says (rawMaxTokens, else maxTokens), the window
// claude's own /context divides by and compaction acts on. Claude Code
// 2.1.334 made it smaller than the model's (400k of Opus 5.5's 1M, once
// an experiment applies after the first model call), raises it for one
// conversation (791.9k) and drops the raise at /compact; /autocompact,
// autoCompactWindow and CLAUDE_CODE_AUTO_COMPACT_WINDOW set it, and with
// auto-compact off it is the model's window. A result's modelUsage says
// only the model's window: it counts only while claude has said nothing
// (a claude without get_context_usage), and is kept across the agent's
// sessions by backend and model as a first guess. claude is asked
// ("summary", answered without an API call, before the turn's model
// call) as a session starts (unless a result of the agent's said the
// model's window: the next prompt corrects it), at each model change and
// before each prompt's user message, without waiting, and its answer to
// a client's ask (ContextUsageMethod) counts too; an answer that changes
// the size is sent again with the last usage. So the size moves at a
// turn's start, a model change or a client's ask, never back and forth
// in a turn. 2.1.334 says its experiment's window only once a model call
// has been made: a session's first turn runs at the model's.

// window is a session's context window, as far as it is known. The
// reader, a model change and claude's answer each set it.
type window struct {
	send func(acp.SessionUpdate) // to the client, on the session

	mu       sync.Mutex
	size     int        // 0 until known or guessed from the model's names
	told     bool       // claude said it (get_context_usage): a result's doesn't replace it
	gen      int        // one more at each model change, so an answer for the last model goes
	asks     int        // claude's asks for the window so far, numbered in the order made
	heard    int        // the latest ask whose answer counted: an earlier one's is older news
	from     string     // the model claude switched from: a result's counts for it aren't this model's
	provider string     // the backend's key (providerKey), for the cache
	shown    shownUsage // the last usage_update sent
}

// shownUsage is what a usage_update said.
type shownUsage struct {
	used  int
	model string
	size  int
	ok    bool // one was sent
}

// windows are the windows results have said, by providerKey and the
// model's id, for the agent's sessions.
type windows struct {
	mu sync.Mutex
	m  map[string]int
}

func (w *windows) find(provider, model string) (int, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, ok := w.m[provider+"\x00"+model]
	return n, ok
}

func (w *windows) keep(provider, model string, size int) {
	if size <= 0 || model == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.m == nil {
		w.m = map[string]int{}
	}
	w.m[provider+"\x00"+model] = size
}

// routingEnv are the variables that choose the backend a claude talks
// to, and the context window its models get there: the endpoint, the
// headers (a context-1m beta), the account.
var routingEnv = []string{
	"ANTHROPIC_BASE_URL", "ANTHROPIC_BEDROCK_BASE_URL", "ANTHROPIC_VERTEX_BASE_URL",
	"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "ANTHROPIC_VERTEX_PROJECT_ID",
	"CLOUD_ML_REGION", "AWS_REGION", "ANTHROPIC_CUSTOM_HEADERS",
	"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN",
}

// providerKey is the backend claude runs against with env (nil: the
// agent's own): routingEnv's values, joined. It holds secrets, so it is
// only ever a key in memory, never logged.
func providerKey(env []string) string {
	if env == nil {
		env = os.Environ()
	}
	vals := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		vals[k] = v
	}
	parts := make([]string, len(routingEnv))
	for i, k := range routingEnv {
		parts[i] = vals[k]
	}
	return strings.Join(parts, "\x00")
}

// oneM is a model id or name that says it has a million-token context.
var oneM = regexp.MustCompile(`(?i)\b1m\b`)

// guessWindow is a million when one of a model's names says 1m, else 0.
func guessWindow(m *claudeagent.ModelInfo, value string) int {
	names := []string{value}
	if m != nil {
		names = append(names, m.ResolvedModel, m.DisplayName, m.Description)
	}
	if slices.ContainsFunc(names, oneM.MatchString) {
		return 1_000_000
	}
	return 0
}

// modelID is the model a value names, as results' modelUsage spells it.
func modelID(m *claudeagent.ModelInfo, value string) string {
	if m != nil && m.ResolvedModel != "" {
		return m.ResolvedModel
	}
	return value
}

// seedWindow sets the window for the session's model as it starts
// (window.seed), and asks claude unless the cache had it.
func (s *session) seedWindow(ctx context.Context, fallback int) {
	m, value := s.cfg.currentModel()
	if gen, cached := s.win.seed(&s.a.windows, m, value, fallback); !cached {
		s.askWindow(ctx, gen)
	}
}

// switchWindow sets the window for the model the client changed to, and
// asks claude: its window for a model needn't be the model's.
func (s *session) switchWindow(ctx context.Context, fallback int) {
	m, value := s.cfg.currentModel()
	gen, _ := s.win.seed(&s.a.windows, m, value, fallback)
	s.askWindow(ctx, gen)
}

// seed sets a first guess at the window for the model m (nil when claude
// listed none), the model option's value: the model's window as the
// cache has it, else a guess from the model's names, else fallback. It
// returns the window's generation, for claude's answer, and whether the
// cache had it.
func (w *window) seed(cache *windows, m *claudeagent.ModelInfo, value string, fallback int) (gen int, cached bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.gen++
	w.from = ""
	size, ok := cache.find(w.provider, modelID(m, value))
	if !ok {
		size = guessWindow(m, value)
		if size == 0 {
			size = fallback
		}
	}
	w.size, w.told = size, false
	return w.gen, ok
}

// generation is the window's, for an ask made now.
func (w *window) generation() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.gen
}

// ask numbers an ask for the window about to be made, for its answer.
func (w *window) ask() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.asks++
	return w.asks
}

// claudeWindow is the window an answer of get_context_usage says:
// rawMaxTokens, which /context divides by, else maxTokens; 0 for none.
func claudeWindow(u *claudeagent.ContextUsage) int {
	if u.RawMaxTokens > 0 {
		return u.RawMaxTokens
	}
	return u.MaxTokens
}

// left says the window, just seeded, follows a switch from model.
func (w *window) left(model string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.from = model
}

// askWindow asks claude for the window and waits for its answer on a
// goroutine of its own: the request is written now, so it reaches claude
// before what the session writes next, as claude-agent-acp's does.
func (s *session) askWindow(ctx context.Context, gen int) {
	n := s.win.ask()
	// The answer outlives the request that asked: the session's end ends
	// the wait.
	call, err := s.cs.Begin(context.WithoutCancel(ctx), "get_context_usage", struct {
		Detail string `json:"detail"`
	}{"summary"})
	if err != nil {
		s.log.Debug("asking claude for the context window", "err", err)
		return
	}
	s.bg.Go(func() {
		var u claudeagent.ContextUsage
		if err := call.Wait(&u); err != nil {
			s.log.Debug("reading the context window", "err", err)
			return
		}
		s.win.answered(gen, n, claudeWindow(&u))
	})
}

// answered is claude's answer, size, to ask n of generation gen. It
// counts unless another model came first, or a later ask's answer has
// counted already: answers are handled on goroutines of their own (an
// ask's before a prompt, the client's), so an earlier one's can come
// last, saying a window claude has since changed (/autocompact). claude
// answers beside its stream, so a usage_update may have gone out with
// the size before: it is sent again with the answer's, so the meter
// doesn't wait for the next one.
func (w *window) answered(gen, n, size int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if size <= 0 || w.gen != gen || n < w.heard {
		return
	}
	w.size, w.told, w.heard = size, true, n
	if w.shown.ok && w.shown.size != w.size {
		w.shown.size = w.size
		w.sendLocked(w.shown, nil, nil)
	}
}

// resultWindow takes the model's window a result says: its model's
// (model, the last top-level message's), else the largest it names. It
// is kept for the agent's next sessions on the same backend, as their
// first guess, and is the session's size only while claude hasn't said
// its auto-compact window (window.measured). A result with
// no message since a switch says nothing of the new model: its modelUsage
// counts the whole session, and the last message is the old model's.
func (s *session) resultWindow(r *claudeagent.Result, model string) {
	if s.win.isFrom(model) {
		return
	}
	size, id := 0, model
	if mu, ok := r.ModelUsage[model]; ok && mu.ContextWindow > 0 {
		size = mu.ContextWindow
	} else {
		for k, mu := range r.ModelUsage {
			if mu.ContextWindow > size {
				size, id = mu.ContextWindow, k
			}
		}
	}
	if size <= 0 {
		return
	}
	provider := s.win.measured(size)
	s.a.windows.keep(provider, id, size)
	if id != model {
		s.a.windows.keep(provider, model, size)
	}
}

// isFrom says model is the one a switch left.
func (w *window) isFrom(model string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.from != "" && w.from == model
}

// measured is the model's window as a result says it: the size unless
// claude has said its own. It returns the backend's key, for the cache.
func (w *window) measured(size int) (provider string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.told {
		w.size = size
	}
	return w.provider
}

// sizeLocked is the context window's: as known, else a million for model
// (the last top-level message's) when its id says 1m, else 200k.
func (w *window) sizeLocked(model string) int {
	switch {
	case w.size > 0:
		return w.size
	case oneM.MatchString(model):
		return 1_000_000
	}
	return 200_000
}
