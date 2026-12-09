package sessions

import (
	"bytes"
	"cmp"
	"encoding/json"
	"os"
	"slices"
	"strings"
)

// Queued is a prompt claude queued for the model in a session that the
// transcript keeps other than as a user message: a task notification,
// or a prompt sent while a turn ran.
type Queued struct {
	// Prompt is the queued text.
	Prompt string
	// After is the uuid of the last message of Messages before it, ""
	// when none came before.
	After string
	// Pending says it was still queued when the transcript ends; else
	// claude took it into a running turn.
	Pending bool
	// ID is the uuid the SDK reads the prompt under, as a user message:
	// the message it came from (source_uuid), else the attachment's. ""
	// for a pending one.
	ID string
	// Meta says claude wrote it, not the user (isMeta).
	Meta bool
	// Notification says it is a task's end claude told the model of.
	Notification bool
}

// QueuedPrompts returns what claude queued in session id that reached
// the model, or was still waiting to, other than as a user message,
// oldest first. claude keeps a prompt it takes into a running turn only
// as an attachment of type queued_command on the conversation's chain,
// and one still queued when it closed only as queue-operation records
// (enqueue, then dequeue as a turn takes it or remove as a running one
// absorbs it), which come last. An error matching fs.ErrNotExist says
// the session isn't there.
func (s Store) QueuedPrompts(id, cwd string) ([]Queued, error) {
	t, err := s.open(id, cwd)
	if err != nil {
		return nil, err
	}
	return t.QueuedPrompts()
}

// QueuedPrompts returns what claude queued in the session, as
// Store.QueuedPrompts does.
func (t *Transcript) QueuedPrompts() ([]Queued, error) {
	data, err := os.ReadFile(t.path)
	if err != nil {
		return nil, err
	}
	main := slices.DeleteFunc(chain(parseTranscript(data)), func(e *entry) bool { return e.sidechain || e.team })
	out, last := queuedOn(main)
	for _, p := range stillQueued(data) {
		out = append(out, Queued{Prompt: p, After: last, Pending: true})
	}
	return out, nil
}

// SubagentQueuedPrompts returns what claude queued for session id's
// subagent agentID and took into its running turn, oldest first: a task
// notification about a subagent it started, among others. Such a
// notification is a queued_command attachment on the subagent's own
// chain, while its queue-operation records are in the session's
// transcript (QueuedPrompts), so what is still queued is there. An error
// matching fs.ErrNotExist says the session or the subagent isn't there.
func (s Store) SubagentQueuedPrompts(id, cwd, agentID string) ([]Queued, error) {
	a, err := s.subagent(id, cwd, agentID)
	if err != nil {
		return nil, err
	}
	return a.QueuedPrompts()
}

// QueuedPrompts returns what claude queued for the subagent and took into
// its running turn, as Store.SubagentQueuedPrompts does.
func (a Subagent) QueuedPrompts() ([]Queued, error) {
	if a.path == "" {
		return nil, notFound("subagent " + a.ID)
	}
	data, err := os.ReadFile(a.path)
	if err != nil {
		return nil, err
	}
	out, _ := queuedOn(linear(parseEntries(data)))
	return out, nil
}

// queuedOn reads the queued_command attachments of a conversation's
// chain, and the uuid of its last message.
func queuedOn(chain []*entry) (out []Queued, last string) {
	for _, e := range chain {
		switch {
		case (e.typ == "user" || e.typ == "assistant") && !e.meta:
			last = e.uuid
		case e.typ == "attachment":
			var rec struct {
				Attachment struct {
					Type        string     `json:"type"`
					Prompt      promptText `json:"prompt"`
					SourceUUID  str        `json:"source_uuid"`
					IsMeta      flag       `json:"isMeta"`
					CommandMode str        `json:"commandMode"`
					Origin      struct {
						Kind    str             `json:"kind"`
						Subkind json.RawMessage `json:"subkind"`
					} `json:"origin"`
				} `json:"attachment"`
			}
			if json.Unmarshal(e.raw, &rec) == nil && rec.Attachment.Type == "queued_command" {
				a := rec.Attachment
				if p := string(a.Prompt); p != "" {
					// The SDK's: a task-notification origin with no subkind, or
					// the command mode, marks a task's end; one with a subkind
					// is a prompt delivered.
					note := a.Origin.Kind == "task-notification" && a.Origin.Subkind == nil || a.Origin.Kind == "" && a.CommandMode == "task-notification"
					out = append(out, Queued{Prompt: p, After: last, ID: cmp.Or(string(a.SourceUUID), e.uuid), Meta: bool(a.IsMeta), Notification: note})
				}
			}
		}
	}
	return out, last
}

// stillQueued plays a transcript's queue-operation records, a queue in
// order, and returns what is left in it with text.
func stillQueued(data []byte) []string {
	var queue []string
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		var rec struct {
			Type      string     `json:"type"`
			Operation string     `json:"operation"`
			Content   promptText `json:"content"`
		}
		if json.Unmarshal(bytes.TrimSpace(line), &rec) != nil || rec.Type != "queue-operation" {
			continue
		}
		content := string(rec.Content)
		switch rec.Operation {
		case "enqueue":
			queue = append(queue, content)
		case "dequeue":
			if len(queue) > 0 {
				queue = queue[1:]
			}
		case "remove":
			if i := slices.Index(queue, content); i >= 0 {
				queue = slices.Delete(queue, i, i+1)
			}
		}
	}
	return slices.DeleteFunc(queue, func(s string) bool { return s == "" })
}

// promptText is a queued prompt's text: a string, or the text of its
// content blocks; "" when it is neither.
type promptText string

// UnmarshalJSON reads data's text; it never fails.
func (p *promptText) UnmarshalJSON(data []byte) error {
	*p = promptText(strings.Join(texts(data), ""))
	return nil
}
