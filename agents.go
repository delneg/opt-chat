package main

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Agents run in the background, so a long task never blocks the chat. An
// agent is a fresh call whose first message is the view, then its task. Its
// own steps stay in its own log, agents/<Name>.log, out of the chat; its
// final reply comes back to the chat as one work message, "[Name] report".

// agentRest is how long a subagent that has reported waits, its context
// whole, for a tell that sets it to work again; then its call ends. An
// Agent's rest, when set, is in its place (tests).
const agentRest = 30 * time.Minute

// restMax is how many rest at once: each is a Claude Code process, a few
// hundred MB. One more ends the call of the one at rest longest.
const restMax = 4

// rest is a subagent that has reported, its call open until then. One
// whose context passed its window is compacted at rest; its next message
// then brings the view and its task again. One the page asked to compact
// at work rests here too while it compacts, between two of its steps, and
// then goes on with its task (goOn).
type rest struct {
	p          *proc
	until      time.Time
	task       string
	compacting bool   // its /compact is underway: tells wait in pending
	compacted  bool   // since its last message
	goOn       bool   // compacting mid-task: after it, it goes on with its task
	pending    []tell // tells that came while compacting
	late       []tell // tells that came as it ended its turn: they go after its report, ahead of the next
}

// k is a count of tokens, as 250k.
func k(n int) string {
	if n < 1000 {
		return fmt.Sprint(n)
	}
	return fmt.Sprintf("%dk", (n+500)/1000)
}

var badName = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// agentName is s as a subagent's name, the same however it is written:
// "[My agent]" is My-agent.
func agentName(s string) string {
	return strings.Trim(badName.ReplaceAllString(strings.Trim(s, "[] "), "-"), "-")
}

func (a *Agent) agentLog(name string) string { return filepath.Join(a.chat.dir, "agents", name+".log") }

var efforts = []string{"low", "medium", "high", "xhigh", "max"}

func validEffort(e string) bool { return slices.Contains(efforts, e) }

func joinEfforts() string { return strings.Join(efforts, ", ") }

// Spawn starts an agent and returns at once. An empty effort is
// -agent-effort; an empty model, -agent-model.
func (a *Agent) Spawn(name, task, effort, model string, window int, loop *loopHook, mcp ...string) string {
	return a.spawn("", false, name, task, effort, model, window, loop, mcp...)
}

// spawn is Spawn by parent, "" for Opt: see spawns.go. With spawns, it may
// start subagents of its own.
func (a *Agent) spawn(parent string, spawns bool, name, task, effort, model string, window int, loop *loopHook, mcp ...string) string {
	if strings.TrimSpace(task) == "" {
		return "No task given."
	}
	if effort != "" && !slices.Contains(efforts, effort) {
		return "effort must be one of " + strings.Join(efforts, ", ") + ", or left out."
	}
	if model != "" && !modelName.MatchString(model) {
		return "model is one word: opus, fable, sonnet, haiku, or a full model name; or left out."
	}
	most := cmp.Or(a.agentCap, windowMax) // spawn's window is under the cap
	if window != 0 && (window < windowMin || window > most) {
		return fmt.Sprintf("autocompact must be from %d to %d tokens, or left out.", windowMin, most)
	}
	if loop != nil {
		if bad := loop.check(); bad != "" {
			return bad
		}
	}
	grant, bad := a.checkMCP(mcp)
	if bad != "" {
		return bad
	}
	if effort == "" {
		effort = a.aeffort
	}
	if model == "" {
		model = a.amodel
	}
	name = agentName(name)
	if name == "" {
		name = "agent"
	}
	if !a.begin() {
		return "opt-chat is quitting."
	}
	a.mu.Lock()
	name = a.freeNameLocked(name)
	a.running[name] = nil // reserved until its call starts
	a.subLocked(name, func(s *sub) {
		*s = sub{Name: name, Model: model, Effort: effort, State: "starting", Started: nowMs(), MCP: grant, Parent: parent}
	})
	h := a.haltLocked(name)
	a.mu.Unlock()
	go func() {
		defer a.calls.Done() // after its report is in the chat
		a.runAgent(name, h, agentRecord{Session: newSession(), Model: model, Effort: effort, Window: window, Task: task, Loop: loop, MCP: grant, Spawns: spawns, Parent: parent}, nil)
	}()
	with := ""
	if len(grant) > 0 {
		with = ", with " + strings.Join(grant, ", ")
	}
	if parent != "" { // so Opt knows who it is
		a.chat.Log("work", fmt.Sprintf("[opt-chat] [%s] started subagent [%s] of its own, on %s%s: its reports go to [%s], not to you. Its task: %s\n\nIts chat: zoom(%q)",
			parent, name, strings.TrimSpace(model+" "+effort), with, parent, head(task, 300), name))
	}
	return fmt.Sprintf("Started [%s] in the background, on %s%s. Its report will come as a message starting \"[%s]\".", name, model, with, name)
}

// freeNameLocked is name, or name-2, -3 and so on, the first no subagent
// has had. a.mu held.
func (a *Agent) freeNameLocked(name string) string {
	base := name
	for n := 2; ; n++ { // names are forever: zoom("Name") opens its log
		if _, taken := a.running[name]; !taken {
			_, lerr := os.Stat(a.agentLog(name))
			_, merr := os.Stat(strings.TrimSuffix(a.agentLog(name), ".log") + ".mem") // its log gone by hand: the chat would take its steps for the old ones
			if os.IsNotExist(lerr) && os.IsNotExist(merr) {
				return name
			}
		}
		name = fmt.Sprintf("%s-%d", base, n)
	}
}

// NewAgent makes a subagent of the user's own, as the page's menu asks:
// blank, with no view of the chat and no task, its tools run in dir, and
// its window as chosen, the -agent-compact-max cap left out (0: it never
// compacts). Its call starts with the first message the user or Opt sends
// it (see resume). Its name, unless given, is the folder's. It gives the
// name, or, false, why it made none.
func (a *Agent) NewAgent(name, dir, model, effort string, window int) (string, bool) {
	model, effort = cmp.Or(model, a.amodel), cmp.Or(effort, a.aeffort)
	switch {
	case effort != "" && !validEffort(effort):
		return "effort must be one of " + joinEfforts() + ".", false
	case !modelName.MatchString(model):
		return "model is one word: opus, fable, sonnet, haiku, or a full model name.", false
	case window != 0 && (window < windowMin || window > windowMax):
		return fmt.Sprintf("autocompact must be from %dk to %dk tokens, or off.", windowMin/1000, windowMax/1000), false
	}
	dir, err := userDir(dir)
	if err != nil {
		return err.Error(), false
	}
	name = cmp.Or(agentName(name), agentName(filepath.Base(dir)), "agent")
	if err := os.MkdirAll(filepath.Join(a.chat.dir, "agents"), 0o700); err != nil {
		return err.Error(), false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	name = a.freeNameLocked(name)
	rec := agentRecord{Session: newSession(), Model: model, Effort: effort, Window: window, Dir: dir, Blank: true, State: "new"}
	a.note(name, func(r *agentRecord) { *r = rec })
	a.agentWrite(name, "on", rec.on()) // its log, there now, keeps the name
	a.subLocked(name, func(s *sub) {
		*s = rec.sub(name)
		s.Started = nowMs()
	})
	return name, true
}

// on is what a subagent runs on, as its log and the chat say it: its model
// and effort, and for the user's own, its folder and window.
func (r agentRecord) on() string {
	on := strings.TrimSpace(r.Model + " " + r.Effort)
	if !r.Blank {
		return on
	}
	w := "autocompact off"
	if r.Window > 0 {
		w = "autocompact past " + k(r.Window) + " tokens"
	}
	return fmt.Sprintf("%s, in %s, %s", on, r.Dir, w)
}

// userDir is the folder the user named, whole, ~ for their home: one that
// is there.
func userDir(dir string) (string, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" || dir == "~" || strings.HasPrefix(dir, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = home + strings.TrimPrefix(dir, "~")
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("the folder is a full path, or one under ~, not %q", dir)
	}
	dir = filepath.Clean(dir)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("no folder %s", dir)
	}
	return dir, nil
}

// blankNote heads the first message of the user's own subagent name.
func blankNote(name, dir string) string {
	return fmt.Sprintf("You are subagent [%s], the user's own: they made you from the page to work with them directly. "+
		"You have no view of their chat with Opt, and no task from Opt; your replies go to the user, not to Opt, unless Opt writes to you. "+
		"Your tools run in %s.\n\n", name, dir)
}

// tell is a message for a subagent: Opt's, by the tell tool, or the
// user's, from the page, where they talk to it as to Opt. A turn that the
// user's message set going (the subagent was not at work) answers the user
// alone: its end reports nothing to Opt. A turn on its task or on Opt's
// tell reports at its end, the user's messages in it or not, and so does
// the user's turn once Opt tells it something. (UniiChat's agent tabs show
// an agent with the input off, https://github.com/VictorTaelin/UniiChat;
// here the user talks to it.)
type tell struct {
	user   bool     // the user's, from the page
	text   string   // as its log has it
	msg    []block  // the user's, as the subagent gets it: text, images, files
	logged bool     // in its log already: sent now (tellNow), its turn ended first
	grant  []string // MCP servers Opt gives it with this: see Tell
	from   string   // another subagent's, its parent's or its own's, text headed so: see spawns.go
}

func (t tell) kind() string {
	switch {
	case t.user:
		return "user"
	case t.from != "":
		return "sub"
	}
	return "opt"
}

const (
	optHead  = "Opt's new message:\n"
	userHead = "The user's message to you, from the page:\n"
)

// tellBlocks is ts as one message: each of the user's after userHead, and
// Opt's as they are, the first after head, one after the user's after
// optHead.
func tellBlocks(ts []tell, head string) []block {
	var out []block
	for i, t := range ts {
		if i > 0 {
			out = append(out, textBlock("\n\n"))
		}
		switch {
		case t.user:
			out = append(append(out, textBlock(userHead)), t.msg...)
		case t.from != "":
			out = append(out, textBlock(t.text))
		case i == 0:
			out = append(out, textBlock(head+t.text))
		case ts[i-1].user:
			out = append(out, textBlock(optHead+t.text))
		default:
			out = append(out, textBlock(t.text))
		}
	}
	return joinText(out)
}

// joinText merges a message's adjacent text blocks and drops empty ones.
func joinText(bs []block) []block {
	var out []block
	for _, b := range bs {
		switch {
		case b.Type == "text" && b.Text == "":
		case b.Type == "text" && len(out) > 0 && out[len(out)-1].Type == "text":
			out[len(out)-1].Text += b.Text
		default:
			out = append(out, b)
		}
	}
	return out
}

func anyOpt(ts []tell) bool { return slices.ContainsFunc(ts, func(t tell) bool { return !t.user }) }

// userTurnLocked notes whether the subagent name's turn underway is the
// user's, in its record too, so that a restart keeps it. a.mu held.
func (a *Agent) userTurnLocked(name string, user bool) {
	if a.userTurn == nil {
		a.userTurn = map[string]bool{}
	}
	a.userTurn[name] = user
	a.subLocked(name, func(s *sub) { s.User = user })
	a.note(name, func(r *agentRecord) { r.User = user })
}

// Tell hands a running agent Opt's message, between its tool calls, or sets
// one at rest to work again; with mcp, it grants it those servers first.
func (a *Agent) Tell(name, text string, mcp ...string) string {
	grant, bad := a.checkMCP(mcp)
	if bad != "" {
		return bad
	}
	out, ok := a.tell(agentName(name), tell{text: text, grant: grant})
	if ok && len(grant) > 0 {
		out += " Granted it: " + strings.Join(grant, ", ") + "."
	}
	return out
}

// restartLocked sets the call underway of the subagent name, if it lacks
// a server Opt granted it, to end and go on from its saved session, with
// the tells that come meanwhile: an MCP server can't come into a call
// underway, only into one starting. One at rest ends now; one at work at
// its next step, as the page's compact interrupts it; one compacting, once
// compacted. One in a loop has no restart: its next call has the server.
// a.mu held.
func (a *Agent) restartLocked(name string) {
	h, s, p := a.halts[name], a.subs[name], a.running[name]
	if h == nil || s == nil || h.restart != nil || a.looping(name) {
		return
	}
	r := a.resting[name]
	if r != nil {
		if r.compacting {
			return
		}
		p = r.p
	}
	if p == nil || !slices.ContainsFunc(s.MCP, func(m string) bool { return slices.Contains(p.deny, m) }) {
		return
	}
	h.restart = []tell{}
	if r != nil {
		p.close()
	}
}

// grantedNote heads the message that resumes a subagent restarted for
// servers Opt granted it.
func grantedNote(servers []string) string {
	return "opt-chat restarted your call from its saved session, to give you the MCP servers Opt granted you: " + strings.Join(servers, ", ") +
		". If you were mid-task, " + strings.ToLower(cutShort[:1]) + cutShort[1:] + " Then go on. "
}

// warnGranted tells the user which servers granted the subagent name are
// not connected in its call, as servers says, and what to do.
func (a *Agent) warnGranted(name string, servers []mcpServer, granted []string) {
	if servers == nil { // Claude Code never said
		return
	}
	for _, g := range granted {
		st := "not listed"
		if i := slices.IndexFunc(servers, func(s mcpServer) bool { return s.Name == g }); i >= 0 {
			st = servers[i].Status
			if servers[i].Error != "" {
				st += " (" + servers[i].Error + ")"
			}
		}
		if st != "connected" {
			a.chat.hub.notice("warn", "[%s]: MCP server %s, granted it, is %s: /mcp to sign in (a) or reconnect (r)", name, g, st)
		}
	}
}

// TellUser hands the subagent name the user's message from the page, its
// text and attachments, as Tell hands it Opt's, and notes it in the chat,
// starting no turn, so Opt knows what the user told it. With now, one at
// work gets it at once, as Cmd+Enter sends Opt a message: see tellNow.
// False, with why, when it took nothing.
func (a *Agent) TellUser(name, text string, atts []attachment, now bool) (string, bool) {
	name = agentName(name)
	a.mu.Lock()
	_, working := a.running[name]
	_, resting := a.resting[name]
	a.mu.Unlock()
	rec, err := a.loadRecord(name)
	if name == "" || !working && !resting && err != nil {
		return fmt.Sprintf("no subagent [%s]", name), false
	}
	c := a.chat
	m := c.compose(text, atts)
	t := tell{user: true, text: m.full(), msg: c.content(m)}
	out, ok := "", false
	if now {
		out, ok = a.tellNow(name, &t)
	}
	if !ok {
		out, ok = a.tell(name, t)
	}
	if ok && rec.State == "new" { // so Opt knows who it is
		c.Log("work", fmt.Sprintf("[opt-chat] The user made subagent [%s] of their own, from the page, on %s: it has no view of this chat and no task from you, "+
			"and it answers them, not you. Their messages to it show here. Its chat: zoom(%q)", name, rec.on(), name))
	}
	if ok {
		c.Log("work", userLine(c, name, text, atts), m.images...)
		c.hub.event("took", name, text)
	}
	return out, ok
}

// userLine is the chat's note of the user's message to a subagent: its
// text, then its attachments by name, a voice message with its words.
func userLine(c *Chat, name, text string, atts []attachment) string {
	s := strings.TrimSpace("[user → " + name + "] " + text)
	var names []string
	for _, at := range atts {
		n := at.Orig
		if words, ok := transcript(filepath.Join(c.dir, at.Name)); ok {
			n += fmt.Sprintf(" (its words: %q)", words)
		}
		names = append(names, n)
	}
	if len(names) > 0 {
		s += "\n\nAttached: " + strings.Join(names, ", ")
	}
	return s
}

// tell hands the subagent name ts: see Tell. False when it took none.
func (a *Agent) tell(name string, ts ...tell) (string, bool) {
	lines := a.chat.viewNow() // in case it was compacted: before a.mu
	a.mu.Lock()
	defer a.mu.Unlock()
	p, ok := a.running[name]
	r, resting := a.resting[name]
	if ok && p == nil {
		return fmt.Sprintf("[%s] is starting: tell it again in a moment.", name), false
	}
	for _, t := range ts {
		if len(t.grant) > 0 {
			a.grantLocked(name, t.grant)
			a.restartLocked(name)
		}
	}
	if resting && len(r.late) > 0 { // they go first, after its report
		ts = append(r.late, ts...)
		r.late = nil
	}
	if len(ts) == 0 {
		return "", false
	}
	opt := anyOpt(ts)
	switch h := a.halts[name]; {
	case h != nil && h.restart != nil:
		a.logTells(name, ts) // now, in its log, as a tell at work
		for i := range ts {
			ts[i].logged = true
		}
		h.restart = append(h.restart, ts...)
		return fmt.Sprintf("Sent: [%s] restarts its call from its saved session, to get the MCP servers Opt granted it; it gets this then.", name), true
	case !ok && !resting:
		return a.resume(name, ts, false, "")
	case !ok && r.compacting:
		a.logTells(name, ts)
		r.pending = append(r.pending, ts...)
		return fmt.Sprintf("Sent: [%s] is compacting its context; it gets this right after, and will report again.", name), true
	case !ok: // at work again; it reports again, unless the user set it going
		delete(a.resting, name)
		a.running[name], p = r.p, r.p
		a.subLocked(name, func(s *sub) { s.State, s.Started, s.Until = "working", nowMs(), 0 })
		a.note(name, func(r *agentRecord) { r.State = "working" })
		a.userTurnLocked(name, !opt)
		a.chat.hub.notice("info", "[%s] back at work", name)
		a.chat.hub.event("took", name, "")
	case a.looping(name) && (h == nil || !h.inTurn || !h.replays): // between two turns: it goes ahead of the next
		a.logTells(name, ts) // in its log at once, as a tell at work
		for i := range ts {
			ts[i].logged = true
		}
		a.held[name] = append(a.held[name], ts...)
		if opt && a.userTurn[name] {
			a.userTurnLocked(name, false)
		}
		return fmt.Sprintf("Sent: [%s] is in a loop, between two turns: it gets this ahead of the next.", name), true
	case opt && a.userTurn[name]: // Opt's tell in the user's turn: it reports at its end
		a.userTurnLocked(name, false)
	}
	a.logTells(name, ts)
	if h := a.halts[name]; h != nil && !resting { // queued in its turn: see CompactAgent
		h.told++
	}
	msg := tellBlocks(ts, "")
	if resting && r.compacted {
		msg = a.anchored(lines, name, r.task, tellBlocks(ts, optHead))
		a.note(name, func(r *agentRecord) { r.Compacted = false })
	}
	id, sent := p.sendID(msg...)
	if !sent {
		delete(a.running, name)
		delete(a.userTurn, name)
		return fmt.Sprintf("[%s] has just ended.", name), false
	}
	if h := a.halts[name]; h != nil && a.looping(name) {
		h.inTurn = true // one at rest is at work again
		h.queue(id, msg)
		if !resting {
			return fmt.Sprintf("Sent: [%s] is in a loop: it gets this after its current step, in this turn.", name), true
		}
	}
	if resting {
		return fmt.Sprintf("Sent: [%s] is at work on it, with all it knew, and will report again.", name), true
	}
	return "Sent.", true
}

// queueHeldLocked sends the tells held for name, in a loop, into the turn
// p has underway: Claude Code takes them after its current step. a.mu held.
func (a *Agent) queueHeldLocked(name string, h *halt, p *proc) {
	ts := a.held[name]
	if len(ts) == 0 {
		return
	}
	a.held[name] = nil
	a.logTells(name, ts)
	msg := tellBlocks(ts, "")
	if id, ok := p.sendID(msg...); ok {
		h.queue(id, msg)
		h.told++
	}
}

// queue notes msg, sent in a loop's turn with the uuid id, as queued until
// Claude Code echoes it; a.mu held. An empty one has nothing to take.
func (h *halt) queue(id string, msg []block) {
	if len(msg) > 0 {
		h.queued = append(h.queued, id)
	}
}

func (a *Agent) logTells(name string, ts []tell) {
	for _, t := range ts {
		if !t.logged {
			a.agentWrite(name, t.kind(), t.text)
		}
	}
}

// tellNow interrupts the subagent name at work for the user's message t,
// as Cmd+Enter stops Opt's turn for one: the tool calls it has underway
// are cut short, and it goes on with t at once, its task still whoever's
// it was. A tell waits for its step to end, which a long command makes a
// long wait, and in a loop between two turns for the next. In a loop, t goes first
// when the cut turn ends, ahead of the Stop hook's next message (see
// loopStep); between two of its turns, the interrupt finds nothing to cut
// and t goes as the next. False when it is not at work in a way an
// interrupt can cut (starting, compacting): t goes as a tell then.
func (a *Agent) tellNow(name string, t *tell) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	p, h, s := a.running[name], a.halts[name], a.subs[name]
	if p == nil || h == nil || s == nil || s.State != "working" {
		return "", false
	}
	// Logged before the interrupt, so the log has it ahead of the echo of
	// the call it cuts; if the interrupt fails, the tell that follows has
	// it logged already.
	a.logTells(name, []tell{*t})
	t.logged = true
	if !h.cut && !p.control("opt-now", map[string]any{"subtype": "interrupt"}) {
		return "", false
	}
	h.cut = true
	if a.looping(name) {
		a.held[name] = append(a.held[name], *t)
	} else {
		h.now = append(h.now, *t)
	}
	return fmt.Sprintf("Sent: [%s] was interrupted to read it now.", name), true
}

// anchored is the message that sets a compacted subagent to work again: the
// view and its task again, where its own steps are, then msg, the new
// messages with their heads. The user's own subagent, with no task, had no
// view: where its steps are, then msg.
func (a *Agent) anchored(lines []string, name, task string, msg []block) []block {
	// Its log keeps every step the compaction took out of its context.
	self := fmt.Sprintf("Your own steps before the compaction are in zoom(%q)", name)
	if a.mems != nil {
		self += fmt.Sprintf(", and zoom(%q, 1) gives one of them whole", name+":id")
	}
	if task == "" { // the user's own: no view and no task to bring back
		return joinText(append([]block{textBlock("Your context was compacted. " + self + ".\n\n")}, msg...))
	}
	_, second := viewMessages(lines, joinText(append([]block{textBlock(fmt.Sprintf("Your context was compacted. Above, the chat's view as it is now. %s. "+
		"You are still subagent [%s], and your task was:\n%s\n\n", self, name, task))}, msg...)))
	return second
}

func (a *Agent) agentWrite(name, kind, text string) { a.agentWriteRef(name, kind, text, "") }

// agentWriteRef logs a step of the subagent name with when it was written
// and, on a tool call and its echo, the call's id: see stepHead.
func (a *Agent) agentWriteRef(name, kind, text, ref string) {
	s := step{Kind: kind, Text: text, At: nowMs(), Ref: ref}
	if err := a.mems.appendStep(name, a.agentLog(name), []byte(stepHead(s)+text+"\n\n")); err != nil {
		warn("[%s] log: %v", name, err)
	}
	a.chat.hub.send(stepUpdate{T: "step", Name: name, Step: s})
}

// resume sets a subagent whose call has ended to work again: its saved
// session, with all it knew, and ts, Opt's message or the user's; or, from
// opt-chat (auto), ts is the whole message, and the turn stays whoever's
// it was. a.mu held.
func (a *Agent) resume(name string, ts []tell, auto bool, note string) (string, bool) {
	rec, err := a.loadRecord(name)
	fresh := err == nil && rec.State == "new" // the user's own, and its first message: its session starts now
	switch {
	case err != nil || rec.Session == "":
		return fmt.Sprintf("No subagent [%s] is taking messages, and none was saved to resume. A new one can read its chat with zoom(%q).", name, name), false
	case !fresh && !saved(rec.Session):
		return fmt.Sprintf("[%s]'s saved session is gone from Claude Code's, so it can't be resumed. A new one can read its chat with zoom(%q).", name, name), false
	case a.life.Err() != nil || a.cutting:
		return "opt-chat is quitting.", false
	}
	head := cmp.Or(note, resumeNote(rec.State))
	if fresh {
		head = blankNote(name, rec.Dir)
	}
	forked := err == nil && rec.State == "forked" // a fork, and its first message
	if forked {
		head = forkNote(name, rec.Fork)
	}
	msg := joinText(append([]block{textBlock(head)}, tellBlocks(ts, "Opt's message:\n")...))
	if auto {
		msg = tellBlocks(ts, "")
	} else {
		rec.User = !anyOpt(ts)
	}
	a.calls.Add(1) // as begin, a.mu held
	a.running[name] = nil
	a.subLocked(name, func(s *sub) {
		*s = rec.sub(name)
		s.State, s.Started = "starting", nowMs()
	})
	rec.Cleared = false // back on the rail
	a.userTurnLocked(name, rec.User)
	a.logTells(name, ts)
	h := a.haltLocked(name)
	go func() {
		defer a.calls.Done()
		a.runAgent(name, h, rec, msg)
	}()
	if fresh {
		return fmt.Sprintf("Started [%s] with your message.", name), true
	}
	if forked {
		return fmt.Sprintf("Started [%s], the fork of [%s], with all [%s] knew when it was forked, and your message: it will report again.", name, rec.Fork, rec.Fork), true
	}
	return fmt.Sprintf("Resuming [%s] where it stopped, from its saved session: it goes on with all it knew, and your message, and will report again.", name), true
}

// halt stops one subagent's call: see StopAgent.
type halt struct {
	ctx     context.Context
	cancel  context.CancelFunc
	byUser  bool   // stopped from the page; under a.mu
	compact bool   // the page asked it to compact at its next step; under a.mu
	told    int    // messages sent to it at work, queued in its turn; under a.mu
	now     []tell // the user's, sent now: it was interrupted for them (tellNow); under a.mu
	cut     bool   // interrupted for the user's message, until its turn's result; under a.mu
	restart []tell // non-nil: its call ends, to go on from its saved session with these (see restartLocked); under a.mu
	// In a loop: inTurn while Claude Code is in a turn of its task, not
	// between two (its hook runs, it compacts); replays once Claude Code has
	// echoed a message as it took it; queued, the uuid of each tell sent in
	// its turn, until it is echoed (see sendID). Under a.mu.
	inTurn, replays bool
	queued          []string
}

// haltLocked makes the halt of the subagent name's call about to run; a.mu held.
func (a *Agent) haltLocked(name string) *halt {
	ctx, cancel := context.WithCancel(a.life)
	h := &halt{ctx: ctx, cancel: cancel}
	if a.halts == nil {
		a.halts = map[string]*halt{}
	}
	a.halts[name] = h
	return h
}

// StopAgent ends the subagent name's call, as the page's stop asks. One at
// work stops mid-step, and the chat gets a note saying so, not a report:
// the user knows, so no turn starts. One at rest has reported: its call
// just ends. False when it has no call underway.
func (a *Agent) StopAgent(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	h := a.halts[name]
	if h == nil {
		return false
	}
	_, working := a.running[name]
	if r := a.resting[name]; r != nil && r.goOn { // compacting mid-task
		working = true
	}
	h.byUser = working
	h.restart = nil
	if r := a.resting[name]; r != nil && !r.compacting {
		r.p.close() // with its input closed, Claude Code exits at once; a SIGTERM takes seconds
	} else {
		h.cancel()
	}
	a.subLocked(name, func(s *sub) { s.State = "stopping" }) // until its call has ended
	return true
}

// CompactAgent compacts the subagent name's context, as the page's compact
// asks. One at rest is compacted now, as one past its window is. One at
// work is compacted at its next step: once its tool calls have their
// results, it is interrupted there, compacted, and set to go on with its
// task; or as its turn ends, if that comes first. A message queued in its
// turn would run before the /compact, as a turn of its own, so it waits
// two steps past the one it first sees after such a message: Claude Code
// takes a queued message into the request after a step, that one or the
// next. Claude Code runs a /compact sent mid-turn only
// once the turn is over, and a window lowered mid-turn (apply_flag_settings)
// is not read until then: both measured on Claude Code 2.1.304. False,
// with why, when it can't.
func (a *Agent) CompactAgent(name string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	h, r, p, s := a.halts[name], a.resting[name], a.running[name], a.subs[name]
	switch {
	case h == nil:
		return fmt.Sprintf("[%s] has no call underway: nothing to compact.", name), false
	case r != nil && r.compacting, h.compact, s != nil && s.State == "compacting":
		return fmt.Sprintf("[%s] is compacting already.", name), false
	case r != nil:
		r.compacting = true
		a.subLocked(name, func(s *sub) { s.State = "compacting" })
		r.p.send(textBlock(compactAsk))
		return fmt.Sprintf("[%s] compacts its context now.", name), true
	case p == nil:
		return fmt.Sprintf("[%s] is starting: compact it in a moment.", name), false
	}
	h.compact = true
	a.subLocked(name, func(s *sub) { s.Compact = true })
	return fmt.Sprintf("[%s] compacts its context at its next step, then goes on.", name), true
}

// ChooseAgent switches the subagent name to model and effort, as the
// page's picker asks; an empty one keeps its own. Its call underway, at
// work or at rest, takes them at its next request, through Claude Code's
// set_model and apply_flag_settings (both measured on 2.1.322); its record
// keeps them for the calls after. One starting can't switch yet.
func (a *Agent) ChooseAgent(name, model, effort string) (string, error) {
	switch {
	case model != "" && !modelName.MatchString(model):
		return "", fmt.Errorf("%q is no model name", model)
	case effort != "" && !validEffort(effort):
		return "", fmt.Errorf("effort %q is none of %s", effort, joinEfforts())
	}
	a.mu.Lock()
	s := a.subs[name]
	p, running := a.running[name]
	switch {
	case s == nil:
		a.mu.Unlock()
		return "", fmt.Errorf("no subagent [%s]", name)
	case running && p == nil:
		a.mu.Unlock()
		return "", fmt.Errorf("[%s] is starting: choose again in a moment", name)
	}
	if r := a.resting[name]; r != nil {
		p = r.p
	}
	model, effort = cmp.Or(model, s.Model), cmp.Or(effort, s.Effort)
	a.subLocked(name, func(s *sub) { s.Model, s.Effort = model, effort })
	var rec agentRecord
	a.note(name, func(r *agentRecord) {
		r.Model, r.Effort = model, effort
		rec = *r
	})
	now := p != nil && p.control("opt-model", map[string]any{"subtype": "set_model", "model": model}) &&
		p.control("opt-effort", map[string]any{"subtype": "apply_flag_settings", "settings": map[string]any{"effortLevel": effort}})
	a.mu.Unlock()
	a.agentWrite(name, "on", rec.on()) // in its log, for zoom
	if now {
		return fmt.Sprintf("[%s] now runs on %s, effort %s.", name, model, effort), nil
	}
	return fmt.Sprintf("[%s] runs on %s, effort %s, from its next call.", name, model, effort), nil
}

// ClearAgent drops a subagent whose call has ended from the rail; its log
// stays, for zoom. False when its call is still underway.
func (a *Agent) ClearAgent(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.subs[name]
	if _, on := a.halts[name]; on || s == nil {
		return false
	}
	a.note(name, func(r *agentRecord) { // gone from the rail, after a restart too, until told again; the user's own never started, ended
		r.Cleared = true
		if r.State == "new" {
			r.State = "ended"
		}
	})
	delete(a.subs, name)
	return true
}

// runAgent runs a subagent's call: rec's session anew, its task first, or,
// with a message, resumed. h stops it.
func (a *Agent) runAgent(name string, h *halt, rec agentRecord, msg []block) {
	defer func() {
		a.mu.Lock()
		if a.halts[name] == h {
			delete(a.halts, name)
			delete(a.held, name)
		}
		if ts := h.restart; ts != nil && h.ctx.Err() == nil {
			var servers []string
			if s := a.subs[name]; s != nil {
				servers = s.MCP
			}
			if out, ok := a.resume(name, ts, false, grantedNote(servers)); !ok {
				a.chat.hub.notice("warn", "[%s] did not restart: %s", name, out)
			}
		}
		a.mu.Unlock()
		h.cancel()
	}()
	task, effort, model, window := rec.Task, rec.Effort, rec.Model, rec.Window
	fresh := rec.State == "new" // the user's own: msg starts its session, with no view
	resumed := len(msg) > 0 && !fresh
	size := 0 // its context: the tokens its latest request read
	// ranOn is what it runs on now: the page may have switched it mid-call (ChooseAgent).
	ranOn := func() string {
		if now, err := a.loadRecord(name); err == nil {
			return strings.TrimSpace(now.Model + " " + now.Effort)
		}
		return strings.TrimSpace(model + " " + effort)
	}
	send := func(text string) {
		a.chat.hub.notice("info", "[%s] done", name)
		if !strings.HasPrefix(text, "["+name+"]") { // as the prompt asks of a report
			text = "[" + name + "] " + text
		}
		on := ranOn()
		if size > 0 {
			on += ", its context at " + k(size) + " tokens"
		}
		ref := a.chatRef(name)
		text = fmt.Sprintf("%s\n\nRan on %s.", text, on) // as UniiChat ends a report
		if rec.Parent != "" {
			if a.toParent(rec.Parent, name, text+" "+ref) {
				return
			}
			text += fmt.Sprintf("\n\n(opt-chat: [%s], which started it, can't take its report: the user stopped it, or it is gone. So it comes to you.)", rec.Parent)
		}
		a.report(text + " " + ref)
	}
	report := func(text string) { // the end
		a.mu.Lock()
		quit, reload := a.life.Err() != nil, a.cutting
		state := "failed"
		if quit || reload {
			state = "stopped"
		}
		byUser := h.byUser && !quit
		if byUser {
			state = "halted"
		}
		delete(a.running, name)
		a.subLocked(name, func(s *sub) { s.State, s.Compact = state, false })
		user := a.userTurn[name]
		delete(a.userTurn, name)
		a.mu.Unlock()
		if state == "failed" { // stopped by the user, a quit or a reload: not told of
			a.chat.hub.event("error", name, text)
		}
		var now agentRecord
		a.note(name, func(r *agentRecord) {
			r.State = state
			r.Cut = state == "stopped" && a.autoResume && r.Resumes < resumeMax && saved(r.Session)
			if fresh && !saved(r.Session) { // its first start ended before Claude Code saved its session: the next message starts it again
				r.State = "new"
			}
			now = *r
		})
		switch {
		case now.Cut: // the next start resumes it, the user's turn or not: no report
			a.chat.hub.notice("info", "[%s] cut off: it goes on when opt-chat starts again", name)
			return
		case user: // the user's turn, failed or stopped: the page alone hears of it
			switch {
			case byUser:
				a.chat.hub.notice("info", "[%s] stopped", name)
			case state == "stopped":
				a.chat.hub.notice("info", "[%s] stopped: opt-chat quit or reloaded before it answered you", name)
			default:
				a.chat.hub.notice("warn", "[%s] %s", name, head(text, 400))
			}
			return
		case byUser:
			a.chat.hub.notice("info", "[%s] stopped", name)
			a.chat.Log("work", fmt.Sprintf("[%s] stopped: the user stopped it from the page before it finished, so it sends no report. %s\n\nRan on %s. %s",
				name, resumeHint(name), ranOn(), a.chatRef(name)))
			return
		case state == "stopped":
			how, why := "quit", ""
			if !quit {
				how = "reloaded"
			}
			if a.autoResume && now.Resumes >= resumeMax {
				why = fmt.Sprintf(" opt-chat resumed it %d times since its last result, so not again on its own.", resumeMax)
			}
			text = fmt.Sprintf("stopped: opt-chat %s before this subagent finished.%s %s", how, why, resumeHint(name))
		}
		send(text)
	}
	if err := os.MkdirAll(filepath.Join(a.chat.dir, "agents"), 0o700); err != nil {
		report("failed: " + err.Error())
		return
	}
	c := a.chat
	failed := func(err error) string { return "failed: " + err.Error() } // stopped by a quit or a reload: report says so
	var lines []string
	switch {
	case resumed:
		a.chat.hub.notice("info", "[%s] resumed on %s", name, strings.TrimSpace(model+" "+effort))
		a.chat.hub.event("start", name, "")
	case fresh:
		a.chat.hub.notice("info", "[%s] started on %s", name, rec.on())
		a.chat.hub.event("start", name, "")
	default:
		a.agentWrite(name, "task", task)
		a.chat.hub.notice("info", "[%s] started on %s", name, strings.TrimSpace(model+" "+effort))
		a.chat.hub.event("start", name, task)
		a.agentWrite(name, "on", strings.TrimSpace(model+" "+effort))
		if err := c.settle(h.ctx, func(int, int) {}); err != nil {
			report(failed(err))
			return
		}
		c.mu.Lock()
		lines = c.callView()
		c.mu.Unlock()
		a.mu.Lock()
		if window == 0 {
			window = a.agentWindow
		}
		a.mu.Unlock()
		rec.Window = window // its own, saved; the cap applies as it runs
	}
	a.mu.Lock()
	if !rec.Blank { // the user's own: as they chose
		window = a.agentWindowLocked(window)
	}
	a.subLocked(name, func(s *sub) { s.Window, s.MCP = window, rec.MCP })
	a.mu.Unlock()
	rec.State = "working"
	a.note(name, func(r *agentRecord) { *r = rec })
	flags := []string{"--session-id", rec.Session}
	if resumed {
		flags = []string{"--resume", rec.Session}
	}
	p, err := a.startAgent(h.ctx, name, rec.Dir, model, effort, window, flags...)
	if err != nil {
		report(failed(err))
		return
	}
	a.note(name, func(r *agentRecord) { r.Pid = p.cmd.Process.Pid })
	acking := !resumed
	// Past its window, Claude Code compacts its context itself, between two
	// steps. The page's compact interrupts it at a step's end (forced: 1),
	// then compacts it (2); a restart (see restartLocked) interrupts it
	// there too (3), and ends its call. A step ends once each of its tool calls has its
	// result: open counts those without.
	forced, open, told, quiet, midCompacted := 0, 0, 0, 2, false
	phase := func(ph, tool string) { a.setSub(name, func(s *sub) { s.Phase, s.Tool = ph, tool }) }
	cutOpen := func() { // a turn or call ended, with calls underway: the page shows them cut short
		if open > 0 {
			a.agentWrite(name, "cut", "its tool calls underway were cut short")
		}
		open = 0
		phase("", "")
		a.agentDelta(name, "", "", true)
	}
	stepEnd := func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if h.told != told { // queued in its turn: see CompactAgent
			told, quiet = h.told, 0
		}
		quiet++
		if forced != 0 || quiet < 3 {
			return
		}
		if h.restart != nil {
			forced = 3
			p.control("opt-restart", map[string]any{"subtype": "interrupt"})
			return
		}
		if !h.compact {
			return
		}
		h.compact, forced = false, 1
		a.subLocked(name, func(s *sub) { s.State, s.Compact = "compacting", false })
		p.control("opt-compact", map[string]any{"subtype": "interrupt"})
	}
	each := func(e event) {
		if e.Parent != nil {
			return
		}
		if e.Type == "user" && e.Replay { // taken: the tells in it are queued no more
			a.mu.Lock()
			first := !h.replays
			h.replays = true
			if i := slices.Index(h.queued, e.UUID); i >= 0 { // it takes its input in order: this one and every one before
				h.queued = slices.Delete(h.queued, 0, i+1)
			}
			if first && h.inTurn && !h.cut { // tells held until now go in this turn
				a.queueHeldLocked(name, h, p)
			}
			a.mu.Unlock()
			return
		}
		if e.Type == "system" && e.Subtype == "status" {
			if e.Status == "compacting" { // its own, mid-task, or one asked
				a.setSub(name, func(s *sub) {
					if s.State == "working" {
						s.State = "compacting"
					}
				})
			} else { // over, even if it failed: one at work is at work again
				a.mu.Lock()
				if a.running[name] == p && forced == 0 {
					a.subLocked(name, func(s *sub) {
						if s.State == "compacting" {
							s.State = "working"
						}
					})
				}
				a.mu.Unlock()
			}
			return
		}
		if e.Type == "system" && e.Subtype == "compact_boundary" {
			size = e.Compact.Post
			if e.Compact.Trigger == "manual" && forced == 0 { // asked at rest, or between a loop's turns
				a.agentWrite(name, "compacted", fmt.Sprintf("%d tokens to %d", e.Compact.Pre, e.Compact.Post))
				a.chat.hub.notice("info", "[%s]'s context was compacted at rest, %s tokens to %s", name, k(e.Compact.Pre), k(e.Compact.Post))
				a.setSub(name, func(s *sub) { s.Context = size })
				return
			}
			a.agentWrite(name, "compacted", fmt.Sprintf("mid-task: %d tokens to %d", e.Compact.Pre, e.Compact.Post))
			a.chat.hub.notice("info", "[%s]'s context was compacted mid-task, between two steps, %s tokens to %s", name, k(e.Compact.Pre), k(e.Compact.Post))
			a.chat.hub.event("compact", name, fmt.Sprintf("%s tokens to %s", k(e.Compact.Pre), k(e.Compact.Post)))
			midCompacted = forced == 0 // its next message, after its report, brings the view and its task again
			a.setSub(name, func(s *sub) {
				s.Context = size
				if s.State == "compacting" && forced == 0 {
					s.State = "working"
				}
			})
			return
		}
		if e.Type == "stream_event" { // what it writes, as it writes it, as a turn's reply
			var s streamEvent
			if acking || json.Unmarshal(e.Event, &s) != nil {
				return
			}
			switch s.Type {
			case "message_start":
				phase("thinking", "")
			case "content_block_start":
				switch s.ContentBlock.Type {
				case "text":
					a.agentDelta(name, "text", "", true)
					phase("writing", "")
				case "tool_use":
					a.agentDelta(name, "input", "", true)
					phase("tool", strings.TrimPrefix(s.ContentBlock.Name, "mcp__opt__"))
				case "thinking":
					a.agentDelta(name, "thinking", "", true)
					phase("thinking", "")
				}
			case "content_block_delta":
				switch s.Delta.Type {
				case "text_delta":
					a.agentDelta(name, "text", s.Delta.Text, false)
				case "thinking_delta":
					a.agentDelta(name, "thinking", s.Delta.Thinking, false)
				case "input_json_delta":
					a.agentDelta(name, "input", s.Delta.JSON, false)
				}
			}
			return
		}
		if e.Type == "assistant" {
			if u := e.Message.Usage; u.Input+u.Read+u.Write > 0 {
				size = u.Input + u.Read + u.Write
				a.setSub(name, func(s *sub) { s.Context = size })
			}
		}
		results := 0
		for _, b := range e.blocks() {
			switch {
			case e.Type == "assistant" && b.Type == "thinking" && !acking:
				s := a.liveLogged(name, "thinking") // as it streamed: the block may come without its text
				if b.Thinking != "" {
					s = b.Thinking
				}
				if s != "" {
					a.agentWrite(name, "thinking", s)
				}
			case e.Type == "assistant" && b.Type == "text" && !acking:
				a.liveLogged(name, "text")
				a.agentWrite(name, "agent", b.Text)
			case e.Type == "assistant" && b.Type == "tool_use":
				a.liveLogged(name, "input")
				call := toolCall(b)
				a.setSub(name, func(s *sub) { s.Step, s.StepAt = head(call, 400), nowMs(); s.Steps++ })
				a.agentWriteRef(name, "tool", call, b.ID)
				open++
			case e.Type == "user" && b.Type == "tool_result":
				out, _ := resultContent(b.Content)
				a.agentWriteRef(name, "echo", clip(out, clipMax), b.ToolID)
				open, results = open-1, results+1
			}
		}
		if results > 0 && open <= 0 {
			open = 0
			phase("thinking", "") // with every result in, as a turn's
			stepEnd()
		}
	}
	var u usage
	if servers, granted := a.mcpSettle(p); len(granted) > 0 {
		a.warnGranted(name, servers, granted)
	}
	var second []block
	switch {
	case resumed && rec.Compacted: // its view and task again, as a tell after a compaction brings them
		second = a.anchored(c.viewNow(), name, task, msg)
		a.note(name, func(r *agentRecord) { r.Compacted = false })
	case resumed, fresh:
		second = msg
	default:
		var first []block
		first, second = viewMessages(lines, []block{textBlock(fmt.Sprintf("You are subagent [%s]. Your task:\n%s", name, task))})
		if err := a.ack(p, first, &u, each); err != nil {
			p.wait()
			report(failed(err))
			return
		}
	}
	acking = false
	a.mu.Lock()
	p.send(second...)
	h.inTurn = true
	a.running[name] = p
	a.subLocked(name, func(s *sub) { s.State = "working" })
	if rec.Loop != nil {
		if a.held == nil {
			a.held = map[string][]tell{}
		}
		a.held[name] = nil
	}
	a.mu.Unlock()
	lp := loopState{hook: rec.Loop, turns: rec.Turns}
	for {
		e, ok := p.next()
		if !ok {
			break
		}
		if e.Type != "result" {
			each(e)
			continue
		}
		cutOpen()
		lines := c.viewNow()
		a.mu.Lock()
		h.cut = false
		more := len(h.queued) > 0 // a tell came too late for this turn: Claude Code runs it as the next
		h.inTurn = more
		if r := a.resting[name]; r != nil && r.p == p && r.compacting { // the compaction's end, not a report
			r.compacting, r.compacted = false, true
			a.subLocked(name, func(s *sub) { s.State = "resting" })
			a.note(name, func(r *agentRecord) { r.Compacted = true })
			if msgs := r.pending; len(msgs) > 0 || r.goOn { // tells that waited for it; its task, cut at a step
				delete(a.resting, name)
				a.running[name] = p
				a.restartLocked(name) // for a server granted as it compacted
				a.subLocked(name, func(s *sub) {
					s.State, s.Until = "working", 0
					if !r.goOn {
						s.Started = nowMs()
					}
				})
				a.note(name, func(r *agentRecord) { r.State, r.Compacted = "working", false })
				var msg []block
				if r.goOn { // the turn stays whoever's it was, unless Opt told it something
					forced = 0
					a.userTurnLocked(name, a.userTurn[name] && !anyOpt(msgs))
					msg = []block{textBlock(goOn)}
					if len(msgs) > 0 {
						msg = joinText(append(append(msg, textBlock("\n\n")), tellBlocks(msgs, optHead)...))
					}
				} else {
					a.userTurnLocked(name, !anyOpt(msgs))
					msg = tellBlocks(msgs, optHead)
				}
				h.inTurn = true
				p.send(a.anchored(lines, name, task, msg)...)
			}
			a.mu.Unlock()
			continue
		}
		if forced == 3 && e.IsError && e.Subtype == "error_during_execution" { // interrupted at a step's end to restart: its call ends
			delete(a.running, name)
			h.restart, h.now = append(h.restart, h.now...), nil
			a.mu.Unlock()
			p.close()
			continue
		}
		if forced == 1 && e.IsError && e.Subtype == "error_during_execution" { // interrupted at a step's end, as asked: compacted, then it goes on
			forced = 2
			delete(a.running, name)
			if a.resting == nil {
				a.resting = map[string]*rest{}
			}
			a.resting[name] = &rest{p: p, until: time.Now().Add(cmp.Or(a.rest, agentRest)), task: task, compacting: true, goOn: true, pending: h.now}
			h.now = nil
			a.mu.Unlock()
			p.send(textBlock(compactAsk))
			continue
		}
		if len(h.now) > 0 && e.IsError && e.Subtype == "error_during_execution" { // interrupted for the user's message: it goes on with it
			ts := h.now
			h.now = nil
			a.mu.Unlock()
			p.send(tellBlocks(ts, "")...)
			continue
		}
		if lp.hook != nil && more && !lp.compacting { // the next turn is the tell's: the hook runs as that one ends
			lp.again = false
			a.queueHeldLocked(name, h, p) // the user's, sent now, cut this turn: it goes too
			a.mu.Unlock()
			continue
		}
		// Asked to compact at a step, but its turn ended first: compacted
		// now, as it reports.
		asked := forced == 1 || h.compact
		forced, h.compact = 0, false
		a.subLocked(name, func(s *sub) { s.Compact = false })
		if lp.compacting { // its compaction between turns is over: the next comes with the view and its task
			lp.compacting = false
			a.subLocked(name, func(s *sub) { s.State = "working" })
			if q := a.held[name]; len(q) > 0 { // Opt's tells first
				a.held[name] = nil
				a.logTells(name, q)
				lp.next = q
			}
			h.inTurn = true
			p.send(a.anchored(lines, name, task, tellBlocks(lp.next, optHead))...)
			a.mu.Unlock()
			continue
		}
		final := e.Result
		if e.IsError {
			final = "failed: " + final
			if line := a.limitHitLocked(e.Result, name); line != "" {
				final += " " + line
			}
		} else {
			a.limitWentLocked(name)
		}
		if lp.hook != nil {
			a.mu.Unlock() // the hook takes a while
			next, note := a.loopStep(name, h, &lp, rec.Session, e)
			a.note(name, func(r *agentRecord) { r.Turns, r.Resumes = lp.turns, 0 })
			if next != nil {
				if window > 0 && size > window || asked { // compacted now, between turns, never in one
					lp.compacting, lp.next = true, next
					a.setSub(name, func(s *sub) { s.State = "compacting" })
					p.send(textBlock(compactAsk))
				} else {
					a.mu.Lock()
					h.inTurn = true
					p.send(tellBlocks(next, "")...)
					a.queueHeldLocked(name, h, p) // came as it was sent
					a.mu.Unlock()
				}
				continue
			}
			if h.ctx.Err() != nil { // stopped: its call ends now
				continue
			}
			final += note
			a.mu.Lock()
		}
		// At rest: a tell sets it to work again, with all it knew. Past its
		// window, it is compacted now, between steps, never in one.
		if a.resting == nil {
			a.resting = map[string]*rest{}
		}
		delete(a.running, name)
		r := &rest{p: p, until: time.Now().Add(cmp.Or(a.rest, agentRest)), task: task, compacting: window > 0 && size > window || asked, compacted: midCompacted,
			late: append(a.held[name], h.now...)} // tells that came as its loop ended, or as it ended its turn
		mid := midCompacted
		midCompacted = false
		a.resting[name] = r
		a.subLocked(name, func(s *sub) {
			s.State, s.Until = "resting", r.until.UnixMilli()
			if r.compacting {
				s.State = "compacting"
			}
		})
		if len(a.resting) > restMax {
			done := slices.DeleteFunc(slices.Collect(maps.Keys(a.resting)), func(n string) bool { return a.resting[n].goOn }) // not one mid-task
			oldest := slices.MinFunc(done, func(x, y string) int { return a.resting[x].until.Compare(a.resting[y].until) })
			a.resting[oldest].p.close()
			delete(a.resting, oldest)
			a.subLocked(oldest, func(s *sub) { s.State = "ended" })
		}
		late := len(r.late) > 0
		h.now = nil
		if a.looping(name) {
			a.held[name] = nil
		}
		user := a.userTurn[name]
		delete(a.userTurn, name)
		a.note(name, func(r *agentRecord) { // under a.mu: a tell now comes after
			r.State, r.Resumes, r.User = "resting", 0, false
			r.Compacted = r.Compacted || mid
		})
		compact := r.compacting // read here: the page's compact may set it once unlocked, and sends its own
		a.mu.Unlock()
		kind := "report"
		if user { // its reply was the user's, in its log: Opt gets no report
			a.chat.hub.notice("info", "[%s] answered you", name)
			kind = "answer"
		} else {
			send(final)
		}
		if e.IsError {
			kind = "error"
		}
		a.chat.hub.event(kind, name, final)
		if late {
			a.tell(name) // unless a tell came first and took them
		}
		a.mu.Lock()
		again := h.restart != nil && a.resting[name] == r // asked while it ended its turn
		a.mu.Unlock()
		if again {
			p.close()
		} else if compact {
			p.send(textBlock(compactAsk))
		}
		time.AfterFunc(cmp.Or(a.rest, agentRest), func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			if r, ok := a.resting[name]; ok && r.p == p && !time.Now().Before(r.until) {
				delete(a.resting, name)
				a.subLocked(name, func(s *sub) { s.State = "ended" })
				p.close() // with its input closed, Claude Code exits
			}
		})
	}
	cutOpen()
	a.mu.Lock()
	working := a.running[name] == p // its task, or a tell's, left without a reply
	if r := a.resting[name]; r != nil && r.p == p {
		working = working || r.goOn // cut off compacting mid-task
		delete(a.resting, name)
	}
	a.subLocked(name, func(s *sub) {
		s.Compact = false
		if !working {
			s.State = "ended"
		}
	})
	a.mu.Unlock()
	if !working {
		a.note(name, func(r *agentRecord) { r.State = "ended" })
	}
	if err := p.wait(); working {
		report(failed(fmt.Errorf("no reply: %v", err)))
	}
}

const compactAsk = "/compact Keep what is needed to go on with your task: what was asked, what is done and how, what is left, the decisions and why, the files and commands."

// goOn sets a subagent compacted mid-task to work again.
const goOn = "It was compacted in the middle of the task, between two steps: go on with it where you left off."
