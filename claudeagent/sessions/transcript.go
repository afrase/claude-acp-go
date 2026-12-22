// Ported from the Claude Agent SDK for Python (commit 27858cbb,
// src/claude_agent_sdk/_internal/sessions.py), MIT License,
// Copyright (c) 2025 Anthropic, PBC: see ../NOTICE. Modified: restructured
// as Go, records read into typed structs.

package sessions

import (
	"bytes"
	"encoding/json"
	"slices"
)

// entry is one record of a transcript, with the fields that place it in
// the conversation, read leniently (see recordFields).
type entry struct {
	raw       json.RawMessage
	typ       string
	uuid      string
	parent    string // parentUuid
	sessionID string
	sidechain bool   // written by a subagent
	meta      bool   // isMeta: the CLI's, not the user's
	team      bool   // has a teamName
	agentID   string // agentId's JSON, "" when absent
	timestamp string
	source    string          // sourceToolAssistantUUID: the call a result answers
	message   json.RawMessage // the API message
	msgID     string          // an assistant record's API message id
	calls     []string        // its tool_use blocks' ids
	answers   []string        // its tool_result blocks' tool_use_ids
	hasResult bool            // it has a tool_result block
}

// chainTypes are the records that have a uuid and a place in the chain.
var chainTypes = map[string]bool{"user": true, "assistant": true, "progress": true, "system": true, "attachment": true}

// parseEntries reads a transcript's records of chainTypes that have a
// uuid, skipping lines that aren't JSON objects.
func parseEntries(data []byte) []*entry {
	entries, _ := parseTranscript(data)
	return entries
}

// rewind is claude's latest rewind of the conversation in a transcript
// (rewind_conversation's): a "last-prompt" record with rewound set. claude
// doesn't rewrite the transcript: what was cut stays, as a branch nothing
// follows, and the conversation goes on from leaf, the last record kept
// ("" when nothing was). at is how many chain records came before it.
type rewind struct {
	ok   bool
	leaf string
	at   int
}

// parseTranscript reads a transcript's records as parseEntries does, and
// its latest rewind.
func parseTranscript(data []byte) ([]*entry, rewind) {
	var out []*entry
	var rw rewind
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		r, ok := decodeRecord(line)
		if ok && r.Type == "last-prompt" && bool(r.Rewound) {
			rw = rewind{ok: true, leaf: r.LeafUUID.val, at: len(out)}
		}
		if !ok || !r.inChain() {
			continue
		}
		e := &entry{
			raw: line, typ: string(r.Type), uuid: r.UUID.val, parent: string(r.Parent), sessionID: string(r.SessionID),
			sidechain: bool(r.Sidechain), meta: bool(r.Meta), team: bool(r.Team),
			timestamp: string(r.Timestamp), source: string(r.Source), message: r.Message,
		}
		if id := bytes.TrimSpace(r.AgentID); string(id) != "null" {
			e.agentID = string(id)
		}
		e.readMessage()
		out = append(out, e)
	}
	return out, rw
}

// readMessage reads the message's id and its tool calls and results.
func (e *entry) readMessage() {
	var msg apiMessage
	if json.Unmarshal(e.message, &msg) != nil {
		return
	}
	if e.typ == "assistant" {
		e.msgID = string(msg.ID)
	}
	for _, b := range msg.Content {
		switch b.Type {
		case "tool_use":
			if b.ID.ok {
				e.calls = append(e.calls, b.ID.val)
			}
		case "tool_result":
			e.hasResult = true
			if b.ToolUseID.ok {
				e.answers = append(e.answers, b.ToolUseID.val)
			}
		}
	}
}

// chain returns the conversation as it stands: from the latest message of
// the main conversation back to the first by parentUuid, oldest first, with
// the tool calls and results of parallel calls that the walk misses put
// back. logicalParentUuid (a compaction's link to what it replaced) isn't
// followed: the compaction's summary stands for what came before, with the
// messages the compaction kept after it (withKept).
func chain(entries []*entry, rw rewind) []*entry {
	l := linksOf(entries)
	leaf, _ := l.leaf(entries, rw)
	return l.walkBack(leaf)
}

// leaf is the message the conversation ends at, nil when it has none: the
// latest of the main conversation. When claude rewound the conversation
// (rw) after that, it is the record the rewind kept, and rewound is true;
// once a message follows the rewind, it is on the kept branch and the
// latest anyway.
func (l links) leaf(entries []*entry, rw rewind) (leaf *entry, rewound bool) {
	index, parents := map[string]int{}, map[string]bool{}
	for i, e := range entries {
		index[e.uuid] = i
		if e.parent != "" {
			parents[e.parent] = true
		}
	}
	// From each record nothing follows, back to its nearest message.
	var leaves, main []*entry
	for _, e := range entries {
		if parents[e.uuid] {
			continue
		}
		seen := map[string]bool{}
		for cur := e; cur != nil && !seen[cur.uuid]; cur = l.up(cur) {
			seen[cur.uuid] = true
			if cur.typ == "user" || cur.typ == "assistant" {
				leaves = append(leaves, cur)
				if !cur.sidechain && !cur.team && !cur.meta {
					main = append(main, cur)
				}
				break
			}
		}
	}
	if len(main) > 0 {
		leaves = main
	}
	if len(leaves) == 0 {
		return nil, false
	}
	leaf = leaves[0] // the one written last
	for _, e := range leaves[1:] {
		if index[e.uuid] > index[leaf.uuid] {
			leaf = e
		}
	}
	if rw.ok && index[leaf.uuid] < rw.at {
		switch kept := l.byUUID[rw.leaf]; {
		case rw.leaf == "": // cut back to before the first message
			return nil, true
		case kept != nil: // else a record this file doesn't have: the walk goes as before
			return kept, true
		}
	}
	return leaf, false
}

// linear is a subagent's chain: nothing rewinds its transcript, so the walk
// starts at its last message. Its parallel calls branch it all the same.
func linear(entries []*entry) []*entry {
	var leaf *entry
	for _, e := range entries {
		if e.typ == "user" || e.typ == "assistant" {
			leaf = e
		}
	}
	return linksOf(entries).walkBack(leaf)
}

// links are a transcript's records by uuid (the last of each), and their
// uuids as first written.
type links struct {
	byUUID map[string]*entry
	order  []string
}

func linksOf(entries []*entry) links {
	l := links{byUUID: map[string]*entry{}}
	for _, e := range entries {
		if _, ok := l.byUUID[e.uuid]; !ok {
			l.order = append(l.order, e.uuid)
		}
		l.byUUID[e.uuid] = e
	}
	return l
}

// up is the record e follows by parentUuid; nil at the first.
func (l links) up(e *entry) *entry {
	if e.parent == "" {
		return nil
	}
	return l.byUUID[e.parent]
}

// walkBack is the chain from leaf back to the first record, oldest first,
// a loop cut where it comes round, with the parallel calls the walk misses
// and the messages a compaction kept put back.
func (l links) walkBack(leaf *entry) []*entry {
	var out []*entry
	seen := map[string]bool{}
	for cur := leaf; cur != nil && !seen[cur.uuid]; cur = l.up(cur) {
		seen[cur.uuid] = true
		out = append(out, cur)
	}
	slices.Reverse(out)
	return l.withKept(recoverParallel(l.byUUID, l.order, out, seen))
}

// withKept is a chain with the messages its compaction kept word for word
// put back after the summary, as the CLI's resume has them. They were
// written before the compaction, so the walk doesn't reach them: the
// compact_boundary record the chain starts at names them.
func (l links) withKept(chain []*entry) []*entry {
	if len(chain) == 0 || chain[0].typ != "system" {
		return chain
	}
	var rec struct {
		Compact struct {
			Kept struct {
				Anchor string   `json:"anchorUuid"` // the summary
				UUIDs  []string `json:"uuids"`
			} `json:"preservedMessages"`
		} `json:"compactMetadata"`
	}
	if json.Unmarshal(chain[0].raw, &rec) != nil {
		return chain
	}
	at := slices.IndexFunc(chain, func(e *entry) bool { return e.uuid == rec.Compact.Kept.Anchor })
	if at < 0 {
		return chain
	}
	var kept []*entry
	for _, u := range rec.Compact.Kept.UUIDs {
		if e := l.byUUID[u]; e != nil && !slices.Contains(chain, e) {
			kept = append(kept, e)
		}
	}
	return slices.Insert(chain, at+1, kept...)
}
