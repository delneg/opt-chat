package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A fork is a new subagent with all another knew, as Claude Code's own
// fork of a session: the same context up to the fork, then a chat of its
// own. The one forked stays as it is, so the same point can be gone on
// from again. Claude Code forks the session itself (--fork-session); the
// fork's log and memory start as a copy of the other's.

// forkWait is how long Claude Code gets to fork a session.
const forkWait = 2 * time.Minute

// Fork copies the subagent src into a new one named as, or src-fork: its
// Claude Code session, forked now, its log and its memory. The fork waits
// in the rail for its first message, Opt's or the user's, which sets it to
// work; its reports go to Opt. It keeps src's model, effort, window,
// folder, task and servers, and no loop. user: asked from the page, so the
// chat notes it for Opt. It gives the fork's name, or, false, why it made
// none.
func (a *Agent) Fork(src, as string, user bool) (string, bool) {
	src = agentName(src)
	rec, err := a.loadRecord(src)
	switch {
	case src == "" || err != nil:
		return fmt.Sprintf("No subagent [%s].", src), false
	case rec.State == "new" || rec.Session == "":
		return fmt.Sprintf("[%s] has no session to fork yet: its first message starts it.", src), false
	case !saved(rec.Session):
		return fmt.Sprintf("[%s] has no saved session in Claude Code's (not written yet, or gone), so it can't be forked.", src), false
	}
	a.mu.Lock()
	name := a.freeNameLocked(cmp.Or(agentName(as), src+"-fork"))
	mem := strings.TrimSuffix(a.agentLog(name), ".log") + ".mem"
	if err := os.MkdirAll(mem, 0o700); err != nil { // there now, it keeps the name: see freeNameLocked
		a.mu.Unlock()
		return fmt.Sprintf("[%s] was not forked: %v", src, err), false
	}
	size := 0
	if s := a.subs[src]; s != nil {
		size = s.Context
	}
	a.subLocked(name, func(s *sub) {
		*s = rec.sub(name)
		s.State, s.Started, s.Parent, s.Fork = "starting", nowMs(), "", src
	})
	a.mu.Unlock()
	fail := func(err error) (string, bool) {
		os.RemoveAll(mem)
		os.Remove(a.agentLog(name))
		a.mu.Lock()
		delete(a.subs, name)
		a.mu.Unlock()
		return fmt.Sprintf("[%s] was not forked: %v", src, err), false
	}
	// Its memory first: with no log yet, nothing opens it.
	log, files, err := a.mems.snapshot(a.chat.dir, src)
	for path, b := range files {
		if err == nil {
			err = os.MkdirAll(filepath.Dir(filepath.Join(mem, path)), 0o700)
		}
		if err == nil {
			err = os.WriteFile(filepath.Join(mem, path), b, 0o600)
		}
	}
	if err != nil {
		return fail(err)
	}
	frec := rec
	frec.Session, frec.State, frec.Fork = newSession(), "forked", src
	frec.Loop, frec.Turns, frec.Cut, frec.Resumes, frec.Pid, frec.User, frec.Cleared, frec.Parent = nil, 0, false, 0, 0, false, false, ""
	if err := a.forkSession(name, rec, frec.Session); err != nil {
		return fail(err)
	}
	if err := writeAtomic(a.agentLog(name), log); err != nil {
		return fail(err)
	}
	a.agentWrite(name, "fork", fmt.Sprintf("of [%s]: the steps before this one are [%s]'s own, up to the fork", src, src))
	a.mu.Lock()
	a.note(name, func(r *agentRecord) { *r = frec })
	a.subLocked(name, func(s *sub) {
		*s = frec.sub(name)
		s.Started, s.Context = nowMs(), size
	})
	a.mu.Unlock()
	if user { // so Opt knows who it is
		a.chat.Log("work", fmt.Sprintf("[opt-chat] The user forked subagent [%s] into [%s], from the page: [%s] has all [%s] knew up to now, and waits for a message, "+
			"theirs or yours (tell), which sets it to work; [%s] stays as it was. Its chat: zoom(%q)", src, name, name, src, src, name))
	}
	a.chat.hub.notice("info", "[%s] forked into [%s]", src, name)
	return name, true
}

// forkTool is the fork tool, for Opt: Fork, then its message as a tell.
func (a *Agent) forkTool(x toolArgs) string {
	name, ok := a.Fork(x.Name, x.As, false)
	if !ok {
		return name
	}
	src := agentName(x.Name)
	out := fmt.Sprintf("Forked [%s] into [%s], which has all [%s] knew up to now; [%s] stays as it was. ", src, name, src, src)
	if strings.TrimSpace(x.Message) == "" {
		return out + fmt.Sprintf("[%s] waits for a tell, which sets it to work. Its chat: zoom(%q)", name, name)
	}
	return out + a.Tell(name, x.Message)
}

// forkSession has Claude Code fork rec's session into a new one, id, for
// the subagent name: a call that resumes it with --fork-session, and gets
// /rename as its one message. Claude Code runs that itself, with no
// request to a model, and then saves the fork, the old session's messages
// under the new id; with no message it saves none. The old session is not
// written to, and one in a turn, a tool call underway, forks too, its turn
// going on. Measured on Claude Code 2.1.332.
func (a *Agent) forkSession(name string, rec agentRecord, id string) error {
	ctx, cancel := context.WithTimeout(a.life, forkWait)
	defer cancel()
	p, err := a.startAgent(ctx, name, rec.Dir, rec.Model, rec.Effort, rec.Window, "--resume", rec.Session, "--fork-session", "--session-id", id)
	if err != nil {
		return err
	}
	p.send(textBlock("/rename " + name))
	var u usage
	err = awaitResult(p, &u, nil)
	p.wait()
	if err != nil {
		return err
	}
	if !saved(id) {
		return errors.New("Claude Code saved no forked session")
	}
	return nil
}

// forkNote heads the first message of the fork name of the subagent src.
func forkNote(name, src string) string {
	return fmt.Sprintf("You are now subagent [%s], a fork of subagent [%s]: your session is a copy of its own, so all you remember up to here is what [%s] did and knew. "+
		"From here on you are [%s], apart from it: [%s] is still there, as it was, and what it does from now on you won't see. "+
		"If it was in the middle of a task when it was forked, your last tool call may show no result, and [%s] may still be at that work itself: "+
		"go on with it only if this message asks. Your reports start with \"[%s]\", and your own steps go to zoom(%q), after a copy of its steps.\n\n",
		name, src, src, name, src, src, name, name)
}

// forkRoot is the subagent whose first message the session of the
// subagent name starts with: name, or the one it was forked from, and so
// on back.
func (a *Agent) forkRoot(name string, rec agentRecord) string {
	for n := 0; rec.Fork != "" && n < 32; n++ {
		name = rec.Fork
		rec, _ = a.loadRecord(name)
	}
	return name
}

// snapshot reads the log of the subagent name in the chat dir, whole
// steps only, and the files of its memory, by their paths in its .mem, as
// they are between two of its steps: its chat's messages are then a first
// part of the log's steps, as a chat opened from the copies expects (see
// feed). It takes the locks a feed takes, in a feed's order, the entry's
// mu, then its chat's, and holds them over reading the subagent's own
// files; it writes none.
func (m *agentMems) snapshot(dir, name string) ([]byte, map[string][]byte, error) {
	if m != nil {
		am := m.lock(name)
		defer m.closeIdle(name) // once unlocked
		defer am.mu.Unlock()
		if sc := am.c; sc != nil {
			sc.mu.Lock()
			defer sc.mu.Unlock()
		}
	}
	base := filepath.Join(dir, "agents", name)
	log, err := os.ReadFile(base + ".log")
	if err != nil && !os.IsNotExist(err) {
		return nil, nil, err
	}
	if j := bytes.LastIndex(log, []byte("\n\n")); j >= 0 { // as a feed cuts it
		log = log[:j+2]
	} else {
		log = nil
	}
	files := map[string][]byte{}
	for _, pat := range []string{"main/*.jsonl", "tree/*.jsonl", "view.json"} { // its messages, its tree's lines, its view
		paths, _ := filepath.Glob(filepath.Join(base+".mem", pat))
		for _, p := range paths {
			b, err := os.ReadFile(p)
			if err != nil {
				return nil, nil, err
			}
			files[strings.TrimPrefix(p, base+".mem"+string(filepath.Separator))] = b
		}
	}
	return log, files, nil
}
