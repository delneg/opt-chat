package main

import (
	"crypto/rand"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// serveMCP serves zoom, date, search, spawn, fork, tell and wake to Claude Code over MCP (streamable HTTP,
// plain JSON replies) on a local port, behind a random secret in the path.
// It returns the --mcp-config that points at it, and one for subagents.
func serveMCP(a *Agent) (string, string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", "", err
	}
	path := "/" + rand.Text() + "/mcp"
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     jsontext.Value `json:"id"`
			Method string         `json:"method"`
			Params jsontext.Value `json:"params"`
		}
		if err := json.UnmarshalRead(r.Body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(req.ID) == 0 { // a notification
			w.WriteHeader(http.StatusAccepted)
			return
		}
		resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		q := r.URL.Query() // a subagent's: ?agent=its name
		if res, ok := mcpResult(a, req.Method, req.Params, q.Has("agent"), q.Get("agent")); ok {
			resp["result"] = res
		} else {
			resp["error"] = map[string]any{"code": -32601, "message": "Method not found: " + req.Method}
		}
		w.Header().Set("Content-Type", "application/json")
		// Sorted keys: Claude Code puts the tools as served at the head of
		// every call's cached prefix, so their bytes must not change.
		json.MarshalWrite(w, resp, json.Deterministic(true))
	})
	go http.Serve(ln, mux)
	cfg := func(url string) string {
		b, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"opt": map[string]any{"type": "http", "url": url}}})
		return string(b)
	}
	url := fmt.Sprintf("http://%s%s", ln.Addr(), path)
	return cfg(url), cfg(url + "?agent"), nil
}

func schema(required []string, props map[string]any) map[string]any {
	return map[string]any{"type": "object", "required": required, "properties": props}
}

var (
	str  = map[string]any{"type": "string"}
	num  = map[string]any{"type": "integer"}
	tool = func(name, desc string, input map[string]any) map[string]any {
		return map[string]any{"name": name, "description": desc, "inputSchema": input}
	}
	mcpTools = []map[string]any{
		tool("zoom", zoomDesc+zoomAgentTool,
			schema([]string{"id"}, map[string]any{"id": map[string]any{"type": []string{"integer", "string"}}, "n": num, "count": num})),
		tool("date", "The date and time of message id.", schema([]string{"id"}, map[string]any{"id": num})),
		tool("search", "Find the messages of the whole chat that hold text (a word, a name, a number, an error; any case), newest first, 20 at a time: "+
			"each with a snippet, its date, and the view's line that holds it, to zoom into; when none does, the 10 that best share its words. "+searchAgentTool+
			"before: go on from this message id.",
			schema([]string{"text"}, map[string]any{"text": str, "before": num})),
		tool("spawn", `Start a subagent on a task, in the background, and return at once. Its report comes back as a message starting "[Name]". Never wait for it. `+
			"A subagent sees the view and the user's instructions, but knows what you want only from its task. "+
			"effort: how long it thinks first; more is smarter and slower. Leave it out for the default. "+
			"model: the Claude it runs on: opus (the default), fable, sonnet, haiku, or a full model name; leave it out unless the user asks for one. "+
			"autocompact: for a long task, a context size in tokens: past it, the subagent's context is compacted between two steps, never in one; "+
			"leave it out for the user's setting (/autocompact) or the cap (-agent-compact-max, 400k by default), which it can only lower. "+
			"loop: keeps it at work turn after turn, as a Claude Code Stop hook would: after each turn opt-chat runs command (sh, in dir, the Stop hook's JSON on stdin), "+
			`and a {"decision":"block","reason":...} sends the reason as its next message; it reports once the hook lets it stop, or after max turns (60). `+
			"Leave it out unless asked. "+
			"spawn: true lets it start and tell subagents of its own, with these tools; their reports go to it, not to you, and theirs can't start any. "+
			"Leave it out unless the user asks, or its task is big enough to split among helpers.",
			schema([]string{"name", "task"}, map[string]any{"name": str, "task": str, "effort": map[string]any{"type": "string", "enum": efforts}, "model": str,
				"autocompact": map[string]any{"type": "integer", "minimum": windowMin, "maximum": windowMax},
				"loop":        schema([]string{"command", "dir"}, map[string]any{"command": str, "dir": str, "max": num}), "spawn": map[string]any{"type": "boolean"}})),
		tool("fork", "Copy a subagent into a new one, as Claude Code forks a session: the fork has all the other knew up to now, its context whole, and goes on apart from it. "+
			"The one forked stays as it is, so the same point can be gone on from again, or forked again. "+
			"The fork waits for a tell, which sets it to work, and reports to you; message, when given, is that tell, sent at once. "+
			"as: the fork's name; left out, Name-fork. Fork one that has reported, or was stopped, when the user wants to keep it as it is and go on in another.",
			schema([]string{"name"}, map[string]any{"name": str, "as": str, "message": str})),
		tool("tell", "Send a subagent a message. A running one gets it between its tool calls; any other goes on with it where it stopped "+
			"(after its report, or stopped by a restart of opt-chat), with all it knew, and reports again.",
			schema([]string{"name", "message"}, map[string]any{"name": str, "message": str})),
	}
	wakeTool = tool("wake", "Set a message to yourself, at a time: then opt-chat starts a turn with \""+wakeFrame+"<time>: <message>\", as a report does. "+
		"Kept across restarts; one missed while opt-chat was down comes once as it starts. "+
		"at: a duration from now (90m, 2h), a time (21:30: today, or tomorrow once passed) or a date and time (2026-10-20 09:00), local. "+
		"every: to have it come again every so often after that, a duration of 10m or more (2h, 24h, 7d; days keep its time of day), "+
		"its first time at, or every from now without at; it comes until canceled. "+
		"cancel: a pending one's id. With none of these, it lists those pending. A turn a wake-up started sets none.",
		schema(nil, map[string]any{"at": str, "message": str, "every": str, "cancel": num}))
)

// zoom's text on subagents, in the tool and the prompt: their chats as
// lines, or with -agent-memory=false their whole logs.
const (
	zoomAgentLines = "- zoom(\"Name\") gives an agent's chat as lines, and zoom(\"Name:id\", n) opens\n  them as zoom(id, n) does, and zoom(\"Name:id\", 1, count) reads a run of them\n"
	zoomAgentWhole = "- zoom(\"Name\") gives an agent's whole chat\n"
	zoomDesc       = "Open the line id+n of the view into the two lines of n/2 under it; n = 1 gives the message whole, with its images. " +
		"With n = 1, count gives the count messages from id on, whole, up to 64 KB. "
	zoomAgentTool      = `zoom("Name") gives a subagent's chat as lines, and zoom("Name:id", n) opens its line id+n, and zoom("Name:id", 1, count) its messages, as for the chat's.`
	zoomAgentWholeTool = `zoom("Name") gives a subagent's whole chat.`
	// search's text on subagents' chats, which it leaves out with -agent-memory=false.
	searchAgentLines = "\n  its words; then a line per subagent whose chat holds it, with the zooms\n  that open its hits\n"
	searchAgentTool  = `On its first page, then, a line per subagent whose chat holds text, with zoom("Name:id", 1) for its newest hits. `
)

// mcpList is the tools the chat serves: wake only with -wake. spawn's
// autocompact goes up to the cap; spawn and tell take mcp when the user
// has servers for subagents only, which it names. zoom says what it gives
// of a subagent.
func (a *Agent) mcpList() []map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	tools := slices.Clone(mcpTools)
	for i, t := range tools {
		if t["name"] == "spawn" && a.agentCap > 0 {
			t = withWindowMax(t, a.agentCap)
		}
		if (t["name"] == "spawn" || t["name"] == "tell") && len(a.mcpAgents) > 0 {
			what := "MCP servers to give it, from those the user keeps for subagents only: "
			if t["name"] == "tell" {
				what = "MCP servers to give it now, before your message, from those the user keeps for subagents only: "
			}
			t = withProp(t, "mcp", map[string]any{"type": "array", "items": str,
				"description": what + strings.Join(a.mcpAgents, ", ") + ". It has the servers on for all anyway. Leave it out unless its task needs one."})
		}
		if t["name"] == "zoom" && a.mems == nil {
			t = maps.Clone(t)
			t["description"] = zoomDesc + zoomAgentWholeTool
		}
		if t["name"] == "search" && a.mems == nil {
			t = maps.Clone(t)
			t["description"] = strings.Replace(t["description"].(string), searchAgentTool, "", 1)
		}
		tools[i] = t
	}
	if a.wakes == nil {
		return tools
	}
	return append(tools, wakeTool)
}

// withWindowMax is the spawn tool t with autocompact's maximum at most.
func withWindowMax(t map[string]any, most int) map[string]any {
	return withProp(t, "autocompact", map[string]any{"type": "integer", "minimum": windowMin, "maximum": most})
}

// withProp is the tool t with its input's property name set to schema.
func withProp(t map[string]any, name string, schema map[string]any) map[string]any {
	in := maps.Clone(t["inputSchema"].(map[string]any))
	props := maps.Clone(in["properties"].(map[string]any))
	props[name] = schema
	in["properties"] = props
	t = maps.Clone(t)
	t["inputSchema"] = in
	return t
}

func mcpResult(a *Agent, method string, params jsontext.Value, fromAgent bool, caller string) (any, bool) {
	switch method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(params, &p)
		return map[string]any{"protocolVersion": p.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{"name": "opt", "version": "1"}}, true
	case "ping":
		return map[string]any{}, true
	case "tools/list":
		return map[string]any{"tools": a.mcpList()}, true
	case "tools/call":
		var p struct {
			Name string   `json:"name"`
			Args toolArgs `json:"arguments"`
		}
		json.Unmarshal(params, &p)
		text, images := callTool(a, fromAgent, caller, p.Name, p.Args)
		content := []map[string]any{}
		for _, b := range a.chat.interleave(text, images) { // each image where its message has it
			switch {
			case b.Source == nil: // text, or a file lost
				content = append(content, map[string]any{"type": "text", "text": b.Text})
			case b.Type == "document": // a tool result carries no PDF: its mark names its path, which Read opens
				content = append(content, map[string]any{"type": "text", "text": "[PDF: " + filepath.Join(a.chat.dir, b.file) + "]"})
			default:
				content = append(content, map[string]any{"type": "image", "data": b.Source.Data, "mimeType": b.Source.MediaType})
			}
		}
		return map[string]any{"content": content}, true
	}
	return nil, false
}

type toolArgs struct {
	ID      jsontext.Value `json:"id"`
	N       int            `json:"n"`
	Name    string         `json:"name"`
	Task    string         `json:"task"`
	Message string         `json:"message"`
	As      string         `json:"as"`
	Effort  string         `json:"effort"`
	Model   string         `json:"model"`
	Window  int            `json:"autocompact"`
	Loop    *loopHook      `json:"loop"`
	Spawns  bool           `json:"spawn"`
	MCP     []string       `json:"mcp"`
	Text    string         `json:"text"`
	Before  int            `json:"before"`
	At      string         `json:"at"`
	Cancel  int            `json:"cancel"`
	Every   string         `json:"every"`
	Count   int            `json:"count"`
}

// callTool runs one tool and returns its text and the images that go with
// it; caller is the subagent's that calls it, when it says.
func callTool(a *Agent, fromAgent bool, caller, tool string, x toolArgs) (string, []string) {
	id, n := x.ID, x.N
	var s string
	isName := json.Unmarshal(id, &s) == nil
	i, err := strconv.Atoi(s) // a message id sent as a string
	if !isName {
		err = json.Unmarshal(id, &i)
	} else if err == nil {
		isName = false
	}
	if agent, line, ok := strings.Cut(s, ":"); tool == "zoom" && isName && ok { // "Name:id": a line of a subagent's chat
		if j, err := strconv.Atoi(line); err == nil {
			return a.ZoomAgentLine(agent, j, n, x.Count)
		}
	}
	switch {
	case tool == "zoom" && isName:
		return a.ZoomAgent(s), nil
	case tool == "zoom" && err != nil:
		return "id must be a message id or a subagent's name.", nil
	case tool == "zoom" && x.Count > 1 && n > 1:
		return "count goes with n = 1 only.", nil
	case tool == "zoom" && x.Count > 1:
		return a.chat.ZoomRun(i, x.Count)
	case tool == "zoom" && n == 0: // n left out: the message
		return a.chat.Zoom(i, 1)
	case tool == "zoom":
		return a.chat.Zoom(i, n)
	case tool == "date" && (isName || err != nil):
		return "id must be a message id.", nil
	case tool == "date":
		return a.chat.Date(i), nil
	case tool == "search":
		s := a.chat.Search(x.Text, x.Before)
		if x.Before <= 0 { // the first page: the subagents' chats too
			s += a.searchAgents(x.Text)
		}
		return s, nil
	case (tool == "spawn" || tool == "tell") && fromAgent:
		return a.subCall(caller, tool, x), nil
	case tool == "spawn":
		return a.spawn("", x.Spawns, x.Name, x.Task, x.Effort, x.Model, x.Window, x.Loop, x.MCP...), nil
	case tool == "tell":
		return a.Tell(x.Name, x.Message, x.MCP...), nil
	case tool == "fork" && fromAgent:
		return "Only Opt forks subagents.", nil
	case tool == "fork":
		return a.forkTool(x), nil
	case tool == "wake":
		return a.wakeTool(fromAgent, x), nil
	}
	return "No tool " + tool + ".", nil
}
