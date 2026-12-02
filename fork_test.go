package main

import (
	"bytes"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/samber/lo"
)

// A fork is a new subagent with the session of the one forked, which
// Claude Code forks at once, and a copy of its log and memory; the one
// forked stays as it was. The fork's first message says who it is now, and
// it reports under its own name.
func TestFork(t *testing.T) {
	t.Parallel()
	c, _ := fakeChat(t, t.TempDir(), 100)
	a, calls := fakeAgent(t, c)
	a.Spawn("Scout", "look around", "", "", 0, nil)
	waitFor(t, "Scout at rest", func() bool { return agentState(a, "Scout") == "resting" })
	if _, err := a.mems.chat("Scout"); err != nil { // its memory, open
		t.Fatal(err)
	}
	before, _ := os.ReadFile(a.agentLog("Scout"))
	src, _ := a.loadRecord("Scout")

	name, ok := a.Fork("[Scout]", "", false)
	if !ok || name != "Scout-fork" {
		t.Fatalf("forked: %q, %v", name, ok)
	}
	rec, err := a.loadRecord(name)
	if err != nil || rec.State != "forked" || rec.Fork != "Scout" || rec.Session == "" || rec.Session == src.Session || !saved(rec.Session) ||
		rec.Task != "look around" || rec.Model != src.Model || rec.Effort != src.Effort {
		t.Fatalf("its record: %+v, %v", rec, err)
	}
	all := calls()
	if len(all) != 2 {
		t.Fatalf("%d calls", len(all))
	}
	if args := all[1]; flagOf(args, "--resume") != src.Session || !slices.Contains(args, "--fork-session") || flagOf(args, "--session-id") != rec.Session {
		t.Fatalf("the fork's call: %q", args)
	}
	if s := agentState(a, name); s != "forked" {
		t.Fatalf("the rail's: %q", s)
	}
	// The one forked: as it was.
	if now, _ := a.loadRecord("Scout"); now.Session != src.Session || now.State != "resting" || agentState(a, "Scout") != "resting" {
		t.Fatalf("Scout's record: %+v", now)
	}
	if after, _ := os.ReadFile(a.agentLog("Scout")); !bytes.Equal(before, after) {
		t.Fatalf("Scout's log changed:\n%s", after)
	}
	// The fork's log: Scout's steps, then where they end; its chat holds each once.
	log, _ := os.ReadFile(a.agentLog(name))
	if !bytes.HasPrefix(log, before) || !strings.Contains(string(log[len(before):]), ": of [Scout]: the steps before this one are [Scout]'s own") {
		t.Fatalf("the fork's log:\n%s", log)
	}
	sc, err := a.mems.chat(name)
	if err != nil {
		t.Fatal(err)
	}
	steps := lo.Filter(parseSteps(log), func(s step, _ int) bool { return s.Kind != "thinking" })
	sc.mu.Lock()
	held := lo.Map(sc.msgs, func(m Msg, _ int) string { return m.Kind + ": " + m.Text })
	sc.mu.Unlock()
	if want := lo.Map(steps, func(s step, _ int) string { return s.Kind + ": " + s.Text }); !slices.Equal(held, want) || held[len(held)-1][:5] != "fork:" {
		t.Fatalf("the fork's chat: %q\nits log: %q", held, want)
	}

	// Its first message: who it is now. It reports as itself.
	if got := a.Tell(name, "go on"); !strings.HasPrefix(got, "Started [Scout-fork], the fork of [Scout]") {
		t.Fatal(got)
	}
	waitFor(t, "the fork's report", func() bool { return len(workLines(c, "[Scout-fork] ")) == 1 })
	if got := workLines(c, "[Scout-fork] ")[0]; !strings.Contains(got, "You are now subagent [Scout-fork], a fork of subagent [Scout]") || !strings.Contains(got, `Opt's message:\ngo on`) {
		t.Fatalf("its report: %q", got)
	}
	if all := calls(); len(all) != 3 || flagOf(all[2], "--resume") != rec.Session || slices.Contains(all[2], "--fork-session") {
		t.Fatalf("its call: %q", all)
	}
	if after, _ := os.ReadFile(a.agentLog("Scout")); !bytes.Equal(before, after) {
		t.Fatalf("Scout's log changed:\n%s", after)
	}
	if now, _ := a.loadRecord(name); now.State != "resting" || now.Fork != "Scout" {
		t.Fatalf("its record, told: %+v", now)
	}

	// The same point again, and a fork of the fork, by the tool, which tells it too.
	if again, ok := a.Fork("Scout", "", false); !ok || again != "Scout-fork-2" {
		t.Fatalf("forked again: %q, %v", again, ok)
	}
	out, _ := callTool(a, false, "", "fork", toolArgs{Name: "Scout-fork", As: "Two", Message: "more"})
	if !strings.HasPrefix(out, "Forked [Scout-fork] into [Two]") || !strings.Contains(out, "Started [Two], the fork of [Scout-fork]") {
		t.Fatal(out)
	}
	waitFor(t, "Two's report", func() bool { return len(workLines(c, "[Two] ")) == 1 })
	if r := a.forkRoot("Two", lo.T2(a.loadRecord("Two")).A); r != "Scout" {
		t.Fatalf("its first message is %q's", r)
	}

	// None of one that is not there, of one with no session yet, or by a subagent.
	if out, ok := a.Fork("Nobody", "", false); ok || out != "No subagent [Nobody]." {
		t.Fatalf("%q, %v", out, ok)
	}
	own, _ := a.NewAgent("Mine", t.TempDir(), "", "", 0)
	if out, ok := a.Fork(own, "", false); ok || !strings.Contains(out, "has no session to fork yet") {
		t.Fatalf("%q, %v", out, ok)
	}
	if out, _ := callTool(a, true, "Scout", "fork", toolArgs{Name: "Scout"}); out != "Only Opt forks subagents." {
		t.Fatal(out)
	}
}

// A fork whose session Claude Code does not save leaves nothing behind:
// no record, no log, no entry in the rail, and its name free again.
func TestForkFails(t *testing.T) {
	t.Parallel()
	c, _ := fakeChat(t, t.TempDir(), 100)
	a, _ := fakeAgent(t, c)
	a.Spawn("Scout", "look around", "", "", 0, nil)
	waitFor(t, "Scout at rest", func() bool { return agentState(a, "Scout") == "resting" })
	a.mu.Lock()
	a.claude = "/nonexistent/claude"
	a.mu.Unlock()
	out, ok := a.Fork("Scout", "Twin", false)
	if ok || !strings.HasPrefix(out, "[Scout] was not forked: ") {
		t.Fatalf("%q, %v", out, ok)
	}
	if _, err := a.loadRecord("Twin"); err == nil || agentState(a, "Twin") != "" {
		t.Fatal("it left a record or an entry in the rail")
	}
	a.mu.Lock()
	free := a.freeNameLocked("Twin")
	a.mu.Unlock()
	if free != "Twin" {
		t.Fatalf("its name is taken: %q", free)
	}
}

// The page's forkAgent: the fork shows in the rail, and the chat has a
// line of it for Opt; one that can't be forked says why.
func TestWebForkAgent(t *testing.T) {
	t.Parallel()
	wt := startWeb(t)
	a, c := wt.h.agent, wt.c
	a.Spawn("Scout", "look around", "", "", 0, nil)
	waitFor(t, "it at rest", func() bool { return agentState(a, "Scout") == "resting" })
	ws, err := wt.dial(-1, nil)
	if err != nil {
		t.Fatal(err)
	}
	ws.next("hello", typ("hello"))
	ws.send(map[string]any{"t": "forkAgent", "name": "[Scout]"})
	ws.next("forked", func(u map[string]any) bool { return u["t"] == "notice" && u["s"] == "[Scout] forked into [Scout-fork]" })
	waitFor(t, "the fork in the rail", func() bool { return agentState(a, "Scout-fork") == "forked" })
	if got := workLines(c, "[opt-chat] The user forked subagent [Scout] into [Scout-fork], from the page"); len(got) != 1 {
		t.Fatalf("the chat's line: %q", logged(c))
	}
	ws.send(map[string]any{"t": "forkAgent", "name": "Nobody"})
	ws.next("none", func(u map[string]any) bool {
		return u["t"] == "notice" && u["level"] == "warn" && u["s"] == "No subagent [Nobody]."
	})
}
