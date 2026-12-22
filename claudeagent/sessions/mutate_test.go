// Partly ported from the Claude Agent SDK for Python's tests (commit
// 27858cbb, tests/test_session_mutations.py), MIT License, Copyright (c)
// 2025 Anthropic, PBC: see ../NOTICE.

package sessions

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// forkSource writes a session to fork: a prompt, a progress record, an
// answer through it, a subagent's record, a compaction, and a second turn.
func forkSource(t *testing.T, dir, id string) {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(string(jsonl(t,
		rec("user", "u1", "", "message", record{"content": "first question"}, "timestamp", "2026-01-01T00:00:00.000Z",
			"teamName", "t", "agentName", "n", "slug", "s", "cwd", "/w", "isSidechain", false),
		rec("progress", "p1", "u1"),
		rec("assistant", "a1", "p1", "message", record{"id": "msg_1", "content": "answer"}, "timestamp", "2026-01-01T00:00:01.000Z"),
		rec("assistant", "side", "a1", "isSidechain", true, "agentId", "x"),
		rec("system", "boundary", "", "subtype", "compact_boundary", "logicalParentUuid", "a1", "timestamp", "2026-01-01T00:00:02.000Z"),
		rec("user", "u2", "boundary", "message", record{"content": "second"}, "sourceToolAssistantUUID", "a1", "timestamp", "2026-01-01T00:00:03.000Z"),
		rec("assistant", "a2", "u2", "message", record{"id": "msg_2", "content": "again"}, "logicalParentUuid", "gone", "timestamp", "2026-01-01T00:00:04.000Z"),
	))), "\n")
	lines = append(lines,
		`{"type":"content-replacement","sessionId":"`+id+`","replacements":[{"kind":"tool-result","id":"r1"}]}`,
		`{"type":"content-replacement","sessionId":"another","replacements":[{"id":"r2"}]}`)
	writeLines(t, dir, id, lines...)
}

func testNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// readRecords reads a transcript's records as maps, in order.
func readRecords(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	testNoErr(t, err)
	var out []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		var r map[string]any
		testNoErr(t, json.Unmarshal([]byte(line), &r))
		out = append(out, r)
	}
	return out
}

func TestFork(t *testing.T) {
	config, cwd, dir := project(t)
	id := newUUID()
	forkSource(t, dir, id)
	before := time.Now().UTC().Add(-time.Second)

	newID, err := Store{ConfigDir: config}.Fork(id, cwd, ForkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if checkID(newID) != nil || newID == id {
		t.Fatalf("Fork = %q", newID)
	}
	path := filepath.Join(dir, newID+".jsonl")
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the fork's file: %v, %v", fi, err)
	}
	data, err := os.ReadFile(path)
	testNoErr(t, err)
	// The source's keys in their order (json.Marshal's, alphabetical), its
	// agentName gone, the new ones last.
	first, _, _ := strings.Cut(string(data), "\n")
	if !strings.HasPrefix(first, `{"cwd":"/w","isSidechain":false,"message":{"content":"first question"},"parentUuid":null,"sessionId":"`) ||
		!strings.HasSuffix(first, `,"logicalParentUuid":null,"forkedFrom":{"sessionId":"`+id+`","messageUuid":"u1"}}`) {
		t.Errorf("the fork's first record isn't in the source's order: %s", first)
	}
	if !strings.Contains(string(data), `"replacements":[{"kind":"tool-result","id":"r1"}]`) {
		t.Error("the content replacements aren't kept as written")
	}
	recs := readRecords(t, path)
	// u1, a1, boundary, u2, a2, then the replacements and the title.
	if len(recs) != 7 {
		t.Fatalf("the fork has %d records: %v", len(recs), recs)
	}
	from := []string{"u1", "a1", "boundary", "u2", "a2"}
	fresh := map[string]string{}
	for i, r := range recs[:5] {
		ff, _ := r["forkedFrom"].(map[string]any)
		if ff["sessionId"] != id || ff["messageUuid"] != from[i] || r["sessionId"] != newID || r["isSidechain"] == nil || r["isSidechain"].(bool) {
			t.Errorf("record %d = %v", i, r)
		}
		u, _ := r["uuid"].(string)
		if checkID(u) != nil {
			t.Errorf("record %d's uuid is %q", i, u)
		}
		fresh[from[i]] = u
		for _, k := range []string{"teamName", "agentName", "slug", "sourceToolAssistantUUID"} {
			if _, ok := r[k]; ok {
				t.Errorf("record %d kept %s", i, k)
			}
		}
	}
	links := []struct {
		at      int
		key     string
		want    any
		comment string
	}{
		{0, "parentUuid", nil, "the root"},
		{1, "parentUuid", fresh["u1"], "through the progress record"},
		{2, "parentUuid", nil, "a compaction starts again"},
		{2, "logicalParentUuid", fresh["a1"], "a compaction's link follows"},
		{3, "parentUuid", fresh["boundary"], ""},
		{4, "logicalParentUuid", nil, "a link to nothing copied"},
		{0, "logicalParentUuid", nil, "set where absent"},
		{0, "cwd", "/w", "other fields kept"},
		{0, "timestamp", "2026-01-01T00:00:00.000Z", "times kept"},
	}
	for _, l := range links {
		if got := recs[l.at][l.key]; got != l.want {
			t.Errorf("record %d's %s = %v, want %v (%s)", l.at, l.key, got, l.want, l.comment)
		}
	}
	if last, err := time.Parse(time.RFC3339, recs[4]["timestamp"].(string)); err != nil || last.Before(before) {
		t.Errorf("the last record's time is %v, %v; want now", recs[4]["timestamp"], err)
	}
	if r := recs[5]; r["type"] != "content-replacement" || r["sessionId"] != newID || len(r["replacements"].([]any)) != 1 {
		t.Errorf("replacements = %v", r)
	}
	if r := recs[6]; r["type"] != "custom-title" || r["customTitle"] != "first question (fork)" || r["sessionId"] != newID {
		t.Errorf("title = %v", r)
	}

	msgs, err := Store{ConfigDir: config}.Messages(newID, cwd)
	if err != nil || len(msgs) != 2 || msgs[1].UUID != fresh["a2"] {
		t.Errorf("the fork's messages = %s, %v", messageUUIDs(msgs), err)
	}
	if info, err := (Store{ConfigDir: config}).Get(newID, ""); err != nil || info.CustomTitle != "first question (fork)" {
		t.Errorf("Get(fork) = %+v, %v", info, err)
	}
}

// A compaction names the messages it kept word for word by uuid, and the
// running turn's prompt (compactMetadata, as Claude Code 2.1.354 writes
// it). In a fork it names the fork's copies, or claude resumes the fork
// without them; an id of no record stays.
func TestForkKeepsACompactionsMessages(t *testing.T) {
	config, cwd, dir := project(t)
	id := newUUID()
	transcript(t, dir, id,
		text("user", "u1", "", "plan the bakery"),
		text("assistant", "a1", "u1", "three loaves"),
		text("user", "u2", "a1", "and the rolls?"),
		rec("system", "boundary", "", "subtype", "compact_boundary", "logicalParentUuid", "u2", "compactMetadata", record{
			"trigger":           "auto",
			"preservedSegment":  record{"headUuid": "a1", "anchorUuid": "summary", "tailUuid": "u2"},
			"preservedMessages": record{"anchorUuid": "summary", "uuids": []any{"a1", "u2"}, "allUuids": []any{"a1", "unwritten", "u2"}},
			"runningTurnSends":  record{"uuids": []any{"u2"}, "openerUuid": "u2"},
		}),
		rec("user", "summary", "boundary", "isCompactSummary", true, "message", record{"content": "A bakery was planned."}),
		text("assistant", "a2", "summary", "twelve rolls"),
	)
	newID, err := Store{ConfigDir: config}.Fork(id, cwd, ForkOptions{})
	testNoErr(t, err)
	fresh := map[string]string{}
	var got any
	for _, r := range readRecords(t, filepath.Join(dir, newID+".jsonl")) {
		if from, ok := r["forkedFrom"].(map[string]any); ok {
			fresh[from["messageUuid"].(string)] = r["uuid"].(string)
		}
		if r["type"] == "system" {
			got = r["compactMetadata"]
		}
	}
	a1, u2, summary := fresh["a1"], fresh["u2"], fresh["summary"]
	want := map[string]any{
		"trigger":           "auto",
		"preservedSegment":  map[string]any{"headUuid": a1, "anchorUuid": summary, "tailUuid": u2},
		"preservedMessages": map[string]any{"anchorUuid": summary, "uuids": []any{a1, u2}, "allUuids": []any{a1, "unwritten", u2}},
		"runningTurnSends":  map[string]any{"uuids": []any{u2}, "openerUuid": u2},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the fork's compactMetadata = %v\nwant %v", got, want)
	}
}

func TestForkUpTo(t *testing.T) {
	config, cwd, dir := project(t)
	// UpTo takes a UUID, so the records are named by them.
	ids := map[string]string{}
	for _, name := range []string{"u1", "p1", "a1", "side"} {
		ids[name] = newUUID()
	}
	other := newUUID()
	transcript(t, dir, other,
		text("user", ids["u1"], "", "q"),
		rec("progress", ids["p1"], ids["u1"]),
		text("assistant", ids["a1"], ids["p1"], "a"),
		rec("assistant", ids["side"], ids["a1"], "isSidechain", true),
		text("user", newUUID(), ids["a1"], "more"),
	)
	for _, c := range []struct {
		upTo string
		want int // records before the title
		err  bool
	}{
		{ids["u1"], 1, false},
		{ids["p1"], 1, false}, // the progress record isn't written, what it follows is
		{ids["a1"], 2, false},
		{ids["side"], 0, true},
		{newUUID(), 0, true},
		{"not-a-uuid", 0, true},
	} {
		newID, err := Store{ConfigDir: config}.Fork(other, cwd, ForkOptions{UpTo: c.upTo})
		if (err != nil) != c.err {
			t.Errorf("Fork up to %s: %v", c.upTo, err)
			continue
		}
		if err == nil {
			if recs := readRecords(t, filepath.Join(dir, newID+".jsonl")); len(recs) != c.want+1 {
				t.Errorf("Fork up to %s has %d records", c.upTo, len(recs))
			}
		}
	}
}

// A fork of a session whose last prompt was taken back is of the
// conversation as claude goes on with it: a copy of what the rewind cut
// would be the fork's latest, and in its conversation again.
func TestForkAfterARewind(t *testing.T) {
	config, cwd, dir := project(t)
	st := Store{ConfigDir: config}
	u2 := newUUID()
	before := []record{text("user", "u1", "", "plan the garden"), text("assistant", "a1", "u1", "three beds")}
	cut := []record{text("user", u2, "a1", "plant the beans"), text("assistant", "partial", u2, "planting")}
	for _, c := range []struct {
		name    string
		records []record
		upTo    string
		want    string // the records the fork's conversation is copied from
	}{
		{"nothing after", cat(before, cut, []record{rewound("a1", u2)}), "", "u1 a1"},
		{"a message after", cat(before, cut, []record{rewound("a1", u2), text("user", "u3", "a1", "and the peas?")}), "", "u1 a1 u3"},
		{"up to what was cut", cat(before, cut, []record{rewound("a1", u2)}), u2, "u1 a1 " + u2},
		{"everything", []record{text("user", u2, "", "plant the beans"), rewound(nil, u2)}, "", ""},
	} {
		id := newUUID()
		transcript(t, dir, id, c.records...)
		newID, err := st.Fork(id, cwd, ForkOptions{UpTo: c.upTo})
		if c.want == "" {
			if !errors.Is(err, ErrNothingToFork) {
				t.Errorf("%s: Fork = %q, %v; want ErrNothingToFork", c.name, newID, err)
			}
			continue
		}
		testNoErr(t, err)
		ms, err := st.Messages(newID, cwd)
		testNoErr(t, err)
		var from []string
		for _, m := range ms {
			var r struct{ ForkedFrom ForkedFrom }
			testNoErr(t, json.Unmarshal(m.Raw, &r))
			from = append(from, r.ForkedFrom.MessageUUID)
		}
		if got := strings.Join(from, " "); got != c.want {
			t.Errorf("%s: the fork has %s, want %s", c.name, got, c.want)
		}
	}
}

func TestForkTitleAndPlace(t *testing.T) {
	config, _, dir := project(t)
	titled, untitled, bare := newUUID(), newUUID(), newUUID()
	transcript(t, dir, titled, text("user", "u", "", "q"), record{"type": "custom-title", "customTitle": "Mine"}, record{"type": "ai-title", "aiTitle": "Generated"})
	transcript(t, dir, untitled, text("user", "u", "", "what now?"))
	transcript(t, dir, bare, rec("assistant", "a", ""))
	elsewhere := t.TempDir()
	for _, c := range []struct {
		id    string
		o     ForkOptions
		title string
		dir   string
	}{
		{titled, ForkOptions{}, "Mine (fork)", dir},
		{titled, ForkOptions{Title: "  Picked  "}, "Picked", dir},
		{untitled, ForkOptions{}, "what now? (fork)", dir},
		{bare, ForkOptions{}, "Forked session (fork)", dir},
		{untitled, ForkOptions{Cwd: elsewhere}, "what now? (fork)", Store{ConfigDir: config}.ProjectDir(elsewhere)},
	} {
		newID, err := Store{ConfigDir: config}.Fork(c.id, "", c.o)
		if err != nil {
			t.Errorf("Fork(%+v): %v", c.o, err)
			continue
		}
		recs := readRecords(t, filepath.Join(c.dir, newID+".jsonl"))
		if got := recs[len(recs)-1]["customTitle"]; got != c.title {
			t.Errorf("Fork(%+v)'s title = %v, want %q", c.o, got, c.title)
		}
	}
}

// A fork written into another folder is that folder's: its records'
// cwd is the new one, so List and Get report it there.
func TestForkIntoAnotherCwd(t *testing.T) {
	config, _, dir := project(t)
	id := newUUID()
	forkSource(t, dir, id) // its records say cwd /w
	elsewhere := t.TempDir()
	st := Store{ConfigDir: config}
	newID, err := st.Fork(id, "", ForkOptions{Cwd: elsewhere})
	testNoErr(t, err)
	want := canonical(elsewhere)
	for _, r := range readRecords(t, filepath.Join(st.ProjectDir(elsewhere), newID+".jsonl")) {
		if c, ok := r["cwd"]; ok && c != want {
			t.Errorf("a record's cwd is %v, want %s", c, want)
		}
	}
	infos, err := st.List(elsewhere, 0, 0)
	testNoErr(t, err)
	if len(infos) != 1 || infos[0].ID != newID || infos[0].Cwd != want {
		t.Errorf("List = %+v", infos)
	}
	info, err := st.Get(newID, elsewhere)
	if err != nil || info.Cwd != want {
		t.Errorf("Get = %+v, %v", info, err)
	}
	// A fork kept beside its session keeps the cwd it had.
	beside, err := st.Fork(id, "", ForkOptions{})
	testNoErr(t, err)
	if r := readRecords(t, filepath.Join(dir, beside+".jsonl")); r[0]["cwd"] != "/w" {
		t.Errorf("a fork beside its session has cwd %v", r[0]["cwd"])
	}
}

func TestForkMissing(t *testing.T) {
	config, cwd, dir := project(t)
	empty, sideOnly := newUUID(), newUUID()
	writeLines(t, dir, empty)
	transcript(t, dir, sideOnly, rec("user", "u", "", "isSidechain", true))
	for _, id := range []string{newUUID(), empty} {
		if _, err := (Store{ConfigDir: config}).Fork(id, cwd, ForkOptions{}); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Fork(%s) = %v", id, err)
		}
	}
	if _, err := (Store{ConfigDir: config}).Fork(sideOnly, cwd, ForkOptions{}); !errors.Is(err, ErrNothingToFork) {
		t.Errorf("Fork of only a subagent's records = %v", err)
	}
}

func TestDelete(t *testing.T) {
	config, cwd, dir := project(t)
	id, keep, empty := newUUID(), newUUID(), newUUID()
	transcript(t, dir, id, text("user", "u", "", "q"))
	transcript(t, dir, keep, text("user", "u", "", "q"))
	writeLines(t, dir, empty)
	transcript(t, filepath.Join(dir, id, "subagents"), "agent-a", text("user", "u", "", "q"))

	for range 2 { // the second time there is nothing to delete
		if err := (Store{ConfigDir: config}).Delete(id, cwd); err != nil {
			t.Fatal(err)
		}
	}
	for _, gone := range []string{id + ".jsonl", id} {
		if _, err := os.Lstat(filepath.Join(dir, gone)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s is still there: %v", gone, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, keep+".jsonl")); err != nil {
		t.Errorf("another session went: %v", err)
	}
	if err := (Store{ConfigDir: config}).Delete(empty, ""); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(dir, empty+".jsonl")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("an empty transcript stayed: %v", err)
	}
	if err := (Store{ConfigDir: config}).Delete("../"+keep, cwd); err == nil {
		t.Error("Delete took a path")
	}
	if err := (Store{ConfigDir: filepath.Join(config, "none")}).Delete(newUUID(), ""); err != nil {
		t.Errorf("Delete with no projects folder = %v", err)
	}
}

// Delete takes the session's session-env folder, which the CLI makes for
// a session that ran a command, when it is empty; one holding anything, a
// link, and another session's stay.
func TestDeleteSessionEnv(t *testing.T) {
	mkdir := func(t *testing.T, dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	exists := func(t *testing.T, path string) bool {
		t.Helper()
		_, err := os.Lstat(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		return err == nil
	}
	del := func(t *testing.T, config, id string) {
		t.Helper()
		if err := (Store{ConfigDir: config}).Delete(id, ""); err != nil {
			t.Fatalf("Delete = %v", err)
		}
	}

	t.Run("empty", func(t *testing.T) {
		config, _, dir := project(t)
		id, other := newUUID(), newUUID()
		transcript(t, dir, id, text("user", "u", "", "q"))
		env := filepath.Join(config, "session-env")
		mkdir(t, filepath.Join(env, id))
		mkdir(t, filepath.Join(env, other))
		del(t, config, id)
		if exists(t, filepath.Join(env, id)) {
			t.Error("the empty session-env folder stayed")
		}
		if !exists(t, filepath.Join(env, other)) {
			t.Error("another session's session-env folder went")
		}
		if !exists(t, env) {
			t.Error("the session-env folder itself went")
		}
	})

	t.Run("from CLAUDE_CONFIG_DIR", func(t *testing.T) {
		config := t.TempDir()
		t.Setenv("CLAUDE_CONFIG_DIR", config)
		id := newUUID()
		mkdir(t, filepath.Join(config, "session-env", id))
		del(t, "", id)
		if exists(t, filepath.Join(config, "session-env", id)) {
			t.Error("the empty session-env folder stayed")
		}
	})

	t.Run("holding a file", func(t *testing.T) {
		config := t.TempDir()
		id := newUUID()
		file := filepath.Join(config, "session-env", id, "env")
		mkdir(t, filepath.Dir(file))
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		del(t, config, id)
		if !exists(t, file) {
			t.Error("a session-env folder holding a file went")
		}
	})

	t.Run("a link", func(t *testing.T) {
		config := t.TempDir()
		id := newUUID()
		target := filepath.Join(t.TempDir(), "elsewhere")
		mkdir(t, target)
		mkdir(t, filepath.Join(config, "session-env"))
		link := filepath.Join(config, "session-env", id)
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("no symlinks here: %v", err)
		}
		del(t, config, id)
		if !exists(t, link) {
			t.Error("a link named for the session went")
		}
		if !exists(t, target) {
			t.Error("the link's empty target went")
		}
	})

	t.Run("a file", func(t *testing.T) {
		config := t.TempDir()
		id := newUUID()
		mkdir(t, filepath.Join(config, "session-env"))
		file := filepath.Join(config, "session-env", id)
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		del(t, config, id)
		if !exists(t, file) {
			t.Error("a file named for the session went")
		}
	})

	t.Run("missing", func(t *testing.T) {
		config := t.TempDir()
		del(t, config, newUUID())
		mkdir(t, filepath.Join(config, "session-env"))
		del(t, config, newUUID())
	})

	t.Run("a path for an id", func(t *testing.T) {
		config := t.TempDir()
		id := newUUID()
		env := filepath.Join(config, "session-env", id)
		mkdir(t, env)
		for _, bad := range []string{"../session-env/" + id, id + "/", "./" + id} {
			if err := (Store{ConfigDir: config}).Delete(bad, ""); !errors.Is(err, ErrInvalidID) {
				t.Errorf("Delete(%q) = %v, want ErrInvalidID", bad, err)
			}
		}
		if !exists(t, env) {
			t.Error("a refused id removed a folder")
		}
	})
}

// An empty transcript in a folder looked in first doesn't keep the real
// one, whether the folders are a repository's worktrees or every folder.
func TestDeleteBehindEmptyTranscript(t *testing.T) {
	config := t.TempDir()
	main, other := canonical(t.TempDir()), canonical(t.TempDir())
	stubWorktrees(t, map[string][]string{main: {main, other}})
	for _, cwd := range []string{main, ""} {
		id := newUUID()
		writeLines(t, Store{ConfigDir: config}.ProjectDir(main), id)
		transcript(t, Store{ConfigDir: config}.ProjectDir(other), id, text("user", "u", "", "q"))
		transcript(t, filepath.Join(Store{ConfigDir: config}.ProjectDir(other), id, "subagents"), "agent-a", text("user", "u", "", "q"))
		if err := (Store{ConfigDir: config}).Delete(id, cwd); err != nil {
			t.Fatalf("Delete(%q) = %v", cwd, err)
		}
		for _, dir := range []string{main, other} {
			for _, gone := range []string{id + ".jsonl", id} {
				if _, err := os.Lstat(filepath.Join(Store{ConfigDir: config}.ProjectDir(dir), gone)); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("Delete(%q) left %s in %s: %v", cwd, gone, dir, err)
				}
			}
		}
		if _, err := (Store{ConfigDir: config}).Get(id, cwd); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Get(%q) after Delete = %v", cwd, err)
		}
	}
}
