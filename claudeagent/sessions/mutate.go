// Ported from the Claude Agent SDK for Python (commit 27858cbb,
// src/claude_agent_sdk/_internal/session_mutations.py), MIT License,
// Copyright (c) 2025 Anthropic, PBC: see ../NOTICE. Modified: restructured
// as Go, the functions a Store's methods, records read into typed structs
// and new ones written from them; Fork can write into another folder's
// history, and Delete clears every folder the session may be in and
// succeeds when it isn't there.

package sessions

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// ErrNothingToFork is Fork's error for a session whose conversation has no
// messages: all of it was taken back, say. A new session is the same.
var ErrNothingToFork = errors.New("sessions: no messages to fork")

// ForkOptions says what Fork keeps and where it writes.
type ForkOptions struct {
	// UpTo is the uuid of the last record to keep, itself included; ""
	// keeps the whole conversation as it stands: what claude's rewind cut
	// last (rewind_conversation) stays behind.
	UpTo string
	// Title is the fork's title; "" is the session's own title (else its
	// first prompt) followed by " (fork)".
	Title string
	// Cwd is the working directory in whose project folder the fork is
	// written, since the CLI resumes a session only from its working
	// directory's folder; "" writes it beside the session's transcript.
	Cwd string
}

// Fork copies session id's conversation into a new session and returns
// its id. Every record gets a fresh uuid, its links follow, and each
// carries forkedFrom with the record it was copied from. The fork ends
// with a custom-title record. A session with no messages left can't be
// forked (ErrNothingToFork).
//
// What stays behind: subagents' records and progress records in the
// transcript; the session's file history snapshots, so the fork can't
// undo file changes made before it; and the subagents' own transcripts
// (the <id>/subagents folder). The fork keeps the Agent tool calls and
// their results, but Subagents finds none for it, so a replay of the fork
// shows those calls without the subagents' messages.
func (s Store) Fork(id, cwd string, o ForkOptions) (string, error) {
	if o.UpTo != "" {
		if err := checkID(o.UpTo); err != nil {
			return "", err
		}
	}
	path, err := s.find(id, cwd, anyWorktrees)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	records, replacements := parseFork(data, id)
	newCwd := ""
	if o.Cwd != "" {
		newCwd = canonical(o.Cwd)
	}
	upTo := o.UpTo
	if upTo == "" {
		// The rewind's record isn't copied, so what it cut mustn't be.
		entries, rw := parseTranscript(data)
		if leaf, rewound := linksOf(entries).leaf(entries, rw); rewound {
			if leaf == nil {
				return "", fmt.Errorf("session %s: %w", id, ErrNothingToFork)
			}
			upTo = leaf.uuid
		}
	}
	newID, lines, err := forkLines(records, replacements, id, upTo, newCwd)
	if err != nil {
		return "", err
	}
	title := strings.TrimSpace(o.Title)
	if title == "" {
		title = cmp.Or(titleOf(data), "Forked session") + " (fork)"
	}
	lines = append(lines, string(marshal(titleRecord{
		Type: "custom-title", SessionID: newID, CustomTitle: title, UUID: newUUID(), Timestamp: stamp(),
	})))

	dir := filepath.Dir(path)
	if o.Cwd != "" {
		projects, err := s.projects()
		if err != nil {
			return "", err
		}
		var ok bool
		if dir, ok = findProjectDir(projects, canonical(o.Cwd)); !ok {
			dir = s.ProjectDir(o.Cwd)
		}
	}
	return newID, writeNew(filepath.Join(dir, newID+".jsonl"), []byte(strings.Join(lines, "\n")+"\n"))
}

// copied is a record a fork copies: its fields as read, and the record
// itself, which Fork rewrites keeping every key, in its place, as the CLI
// wrote it.
type copied struct {
	recordFields
	obj *object
}

// ForkedFrom is where a fork's record was copied from: the session, and the
// uuid the record had there. claude writes it on each record of a fork it
// makes (claude --fork-session), as Fork does.
type ForkedFrom struct {
	SessionID   string `json:"sessionId"`
	MessageUUID string `json:"messageUuid"`
}

// replacementRecord carries the session's content replacements into the
// fork.
type replacementRecord struct {
	Type         string            `json:"type"` // "content-replacement"
	SessionID    string            `json:"sessionId"`
	Replacements []json.RawMessage `json:"replacements"`
	UUID         string            `json:"uuid"`
	Timestamp    string            `json:"timestamp"`
}

// titleRecord names a session.
type titleRecord struct {
	Type        string `json:"type"` // "custom-title"
	SessionID   string `json:"sessionId"`
	CustomTitle string `json:"customTitle"`
	UUID        string `json:"uuid"`
	Timestamp   string `json:"timestamp"`
}

// parseFork reads the records a fork copies, and the session's content
// replacements (tool results the CLI stored apart), which the fork keeps.
func parseFork(data []byte, id string) (records []copied, replacements []json.RawMessage) {
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		line = bytes.TrimSpace(line)
		r, ok := decodeRecord(line)
		switch {
		case !ok:
		case r.inChain():
			if o, err := parseObject(line); err == nil {
				records = append(records, copied{r, o})
			}
		case r.Type == "content-replacement" && string(r.SessionID) == id:
			var list []json.RawMessage
			if json.Unmarshal(r.Replacements, &list) == nil {
				replacements = append(replacements, list...)
			}
		}
	}
	return records, replacements
}

// forkLines turns records into the fork's lines, up to the record upTo.
// A record's cwd becomes cwd, when given: the fork is the new folder's,
// and List and claude's resume read a session's folder from it.
func forkLines(records []copied, replacements []json.RawMessage, id, upTo, cwd string) (string, []string, error) {
	kept, found := cut(records, upTo)
	if upTo != "" && !found {
		return "", nil, fmt.Errorf("sessions: message %s isn't in session %s", upTo, id)
	}
	// Progress records only link others: they get a uuid for the links
	// through them, but aren't written.
	fresh, byUUID := map[string]string{}, map[string]copied{}
	var writable []copied
	for _, r := range kept {
		fresh[r.UUID.val], byUUID[r.UUID.val] = newUUID(), r
		if r.Type != "progress" {
			writable = append(writable, r)
		}
	}
	if len(writable) == 0 {
		return "", nil, fmt.Errorf("session %s: %w", id, ErrNothingToFork)
	}
	newID, now := newUUID(), stamp()
	var lines []string
	for i, r := range writable {
		old, o := r.UUID.val, r.obj
		o.set("uuid", fresh[old])
		o.set("parentUuid", forkParent(r, byUUID, fresh, len(kept)))
		// A compaction's link to what it replaced follows when that was
		// copied; otherwise it is null.
		if l := r.Logical; !l.present || l.set {
			var to *string
			if u, ok := fresh[string(l.uuid)]; ok && l.set {
				to = &u
			}
			o.set("logicalParentUuid", to)
		}
		// What a compaction says of the conversation names records by uuid:
		// the messages it kept as they were, which a resume puts back after
		// its summary only when it finds them.
		if o.has("compactMetadata") {
			o.put("compactMetadata", renamed(o.vals["compactMetadata"], fresh))
		}
		o.set("sessionId", newID)
		// The last record's time is now, so a resume takes it as the leaf.
		if !o.has("timestamp") || i == len(writable)-1 {
			o.set("timestamp", now)
		}
		o.set("isSidechain", false)
		if cwd != "" && o.has("cwd") {
			o.set("cwd", cwd)
		}
		o.set("forkedFrom", ForkedFrom{SessionID: id, MessageUUID: old})
		for _, k := range []string{"teamName", "agentName", "slug", "sourceToolAssistantUUID"} {
			o.remove(k)
		}
		lines = append(lines, string(o.encode()))
	}
	if len(replacements) > 0 {
		lines = append(lines, string(marshal(replacementRecord{
			Type: "content-replacement", SessionID: newID, Replacements: replacements, UUID: newUUID(), Timestamp: now,
		})))
	}
	return newID, lines, nil
}

// jsonString matches a string in JSON.
var jsonString = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// renamed is raw with each string that is the uuid of a record in fresh
// replaced by the fork's; the rest stays as it was written.
func renamed(raw json.RawMessage, fresh map[string]string) json.RawMessage {
	return jsonString.ReplaceAllFunc(raw, func(s []byte) []byte {
		if u, ok := fresh[string(s[1:len(s)-1])]; ok {
			return marshal(u)
		}
		return s
	})
}

// forkParent is the fork's uuid of the nearest record above r that isn't
// progress, or nil; it takes at most steps steps, so a cycle ends.
func forkParent(r copied, byUUID map[string]copied, fresh map[string]string, steps int) *string {
	pid := string(r.Parent)
	for range steps {
		p, ok := byUUID[pid]
		if !ok {
			return nil
		}
		if p.Type != "progress" {
			u := fresh[pid]
			return &u
		}
		pid = string(p.Parent)
	}
	return nil
}

// cut returns the main conversation's records (not subagents') up to the
// one with uuid upTo, itself included, and whether it was there.
func cut(records []copied, upTo string) (kept []copied, found bool) {
	for _, r := range records {
		if r.Sidechain {
			continue
		}
		kept = append(kept, r)
		if upTo != "" && r.UUID.val == upTo {
			return kept, true
		}
	}
	return kept, false
}

// titleOf finds a transcript's title as List does, else its first prompt.
func titleOf(data []byte) string {
	head, tail := data[:min(len(data), liteRead)], data[max(0, len(data)-liteRead):]
	l := lite{head: strings.ToValidUTF8(string(head), "�"), tail: strings.ToValidUTF8(string(tail), "�")}
	return cmp.Or(l.customTitle(), firstPrompt(l.head))
}

// stamp is the time now as the CLI writes it (JavaScript's toISOString).
func stamp() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z") }

// writeNew writes a new file at path, never replacing one.
func writeNew(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path) // a part of a fork is no fork
	}
	return err
}

// Delete removes session id's transcript and its folder (its subagents'
// transcripts and the like) for good, from every project folder Get would
// look in, and the session's session-env folder in the config folder when
// it is empty. A session that isn't there is no error. A running CLI
// writes to a transcript as it ends, so stop the session's process first.
func (s Store) Delete(id, cwd string) error {
	if err := checkID(id); err != nil {
		return err
	}
	configDir, err := s.configDir()
	if err != nil {
		return err
	}
	projects := filepath.Join(configDir, "projects")
	// Every folder, not just the first with the transcript: the CLI leaves
	// empty transcripts in some, and one ahead of the real one must not
	// keep it.
	for _, dir := range candidates(projects, cwd, anyWorktrees) {
		path := filepath.Join(dir, id)
		if err := os.Remove(path + ".jsonl"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	return removeEmptyDir(filepath.Join(configDir, "session-env", id))
}

// removeEmptyDir removes dir when it is a folder, not a link, and holds
// nothing. The CLI makes <config>/session-env/<id> for a session that ran
// a command, and leaves it, empty, once the session ends; one that holds
// something is the CLI's and stays. A dir that isn't there is no error.
func removeEmptyDir(dir string) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return nil
	}
	err = os.Remove(dir) // removes a folder only when it is empty
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if empty, rerr := isEmptyDir(dir); rerr == nil && !empty {
		return nil
	}
	return err
}

// isEmptyDir says whether dir holds nothing.
func isEmptyDir(dir string) (bool, error) {
	f, err := os.Open(dir)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	_, err = f.Readdirnames(1)
	if errors.Is(err, io.EOF) {
		return true, nil
	}
	return false, err
}
