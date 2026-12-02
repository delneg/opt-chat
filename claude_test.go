package main

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The test binary doubles as a fake `claude -p`: run with OPT_FAKE_CLAUDE set,
// it speaks stream-json, answering each message by what it says.
func TestMain(m *testing.M) {
	if os.Getenv("OPT_FAKE_CLAUDE") != "" {
		fakeClaude()
		os.Exit(0)
	}
	dir, err := os.MkdirTemp("", "claude-config") // the fake's saved sessions: never the user's
	if err != nil {
		panic(err)
	}
	os.Setenv("CLAUDE_CONFIG_DIR", dir)
	os.Unsetenv("GROQ_API_KEY") // voice messages are off unless a test sets them up: no audio ever goes to Groq
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

const pngHead = "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"

func fakeClaude() {
	base := os.Getenv("OPT_FAKE_ARGS")
	if len(os.Args) > 2 && os.Args[1] == "plugin" && os.Args[2] == "list" { // as Claude Code: one installed for two folders
		fmt.Println(`[{"id":"plug@market","scope":"user","enabled":true,"projectEnabled":false},
			{"id":"other@market","scope":"local","enabled":true,"projectEnabled":false},
			{"id":"other@market","scope":"local","enabled":false,"projectEnabled":false}]`)
		return
	}
	b, _ := json.Marshal(os.Args[1:])
	appendRaw(base, append(b, '\n'))
	if wd, err := os.Getwd(); err == nil { // where the call runs
		appendRaw(base+".cwd", []byte(wd+"\n"))
	}
	if id := flagOf(os.Args, "--session-id"); id != "" { // saved, as Claude Code saves a session
		dir := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", "-fake")
		os.MkdirAll(dir, 0o700)
		os.WriteFile(filepath.Join(dir, id+".jsonl"), nil, 0o600)
	}
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "CLAUDE") || strings.HasPrefix(kv, "ENABLE_TOOL_SEARCH") {
			env = append(env, kv)
		}
	}
	b, _ = json.Marshal(env)
	appendRaw(base+".env", append(b, '\n'))
	appendRaw(base+".pgid", []byte(fmt.Sprintln(syscall.Getpgrp())))
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM)
	emit := func(v any) {
		b, _ := json.Marshal(v)
		os.Stdout.Write(append(b, '\n'))
	}
	say := func(bs ...block) { emit(map[string]any{"type": "assistant", "message": map[string]any{"content": bs}}) }
	stream := func(ev any) { emit(map[string]any{"type": "stream_event", "event": ev}) }
	// What the session spent, as its results count it: from the last
	// run's when resumed (as Claude Code restores it).
	cost, out := 0.0, 0
	if flagOf(os.Args, "--resume") != "" {
		cost, out = 0.5, 500
	}
	totals := func() map[string]any {
		return map[string]any{"claude-big": map[string]any{"inputTokens": 10, "outputTokens": out, "cacheReadInputTokens": 1000 * out / 10,
			"cacheCreationInputTokens": 100, "costUSD": cost, "contextWindow": 1_000_000}}
	}
	result := func(text string) {
		say(textBlock(text))
		cost, out = cost+0.25, out+10
		emit(map[string]any{"type": "result", "result": text, "usage": map[string]any{"cache_read_input_tokens": 1000},
			"total_cost_usd": cost, "duration_api_ms": 1500 * out / 10, "num_turns": 1, "modelUsage": totals()})
	}
	lines := make(chan string)
	go func() {
		in := bufio.NewScanner(os.Stdin)
		in.Buffer(nil, 64<<20)
		for in.Scan() {
			lines <- in.Text()
		}
		close(lines)
	}()
	read := func(line string) (text string, images int) {
		var m struct {
			Message struct {
				Content []block `json:"content"`
			} `json:"message"`
		}
		json.Unmarshal([]byte(line), &m)
		for _, b := range m.Message.Content {
			text += b.Text
			if b.Type == "image" || b.Type == "document" {
				images++
			}
		}
		return text, images
	}
	// replay echoes a message as Claude Code takes it, with --replay-user-messages.
	replay := func(line string) {
		if slices.Contains(os.Args, "--replay-user-messages") {
			var m map[string]any
			json.Unmarshal([]byte(line), &m)
			m["isReplay"] = true
			emit(m)
		}
	}
	statusAsks, mcpOff := 0, map[string]bool{}
	// control answers a control request as Claude Code would; false for
	// any other line.
	control := func(line string) bool {
		var r struct {
			Type      string         `json:"type"`
			RequestID string         `json:"request_id"`
			Request   map[string]any `json:"request"`
		}
		json.Unmarshal([]byte(line), &r)
		if r.Type != "control_request" {
			return r.Type == "control_response"
		}
		ok := func(v any) {
			emit(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": r.RequestID, "response": v}})
		}
		b, _ := json.Marshal(r.Request)
		appendRaw(base+".ctl", append(b, '\n'))
		switch name, _ := r.Request["serverName"].(string); r.Request["subtype"] {
		case "mcp_status": // alpha connects on the third ask; beta is off once turned off
			statusAsks++
			alpha := "pending"
			if statusAsks >= 3 {
				alpha = "connected"
			}
			beta := "connected"
			if mcpOff["beta"] {
				beta = "disabled"
			}
			ok(map[string]any{"mcpServers": []map[string]any{
				{"name": "opt", "status": "connected"},
				{"name": "alpha", "status": alpha, "scope": "user", "source": "user", "config": map[string]any{"headers": map[string]any{"Authorization": "Bearer SECRET"}}},
				{"name": "beta", "status": beta, "scope": "claudeai", "source": "claudeai"},
				{"name": "gamma", "status": "failed", "tools": []map[string]any{{"name": "g"}}, "scope": "user", "source": "user", "error": "connection refused"},
			}})
		case "mcp_toggle":
			if name != "alpha" && name != "beta" && name != "gamma" {
				emit(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "error", "request_id": r.RequestID, "error": "Server not found: " + name}})
				break
			}
			mcpOff[name] = r.Request["enabled"] == false
			ok(nil)
		case "mcp_authenticate":
			ok(map[string]any{"authUrl": "https://auth.example/" + name, "requiresUserAction": true})
		case "get_context_usage":
			ok(map[string]any{"maxTokens": 200000, "mcpTools": []map[string]any{
				{"name": "mcp__alpha__a", "serverName": "alpha", "tokens": 300},
				{"name": "mcp__alpha__b", "serverName": "alpha", "tokens": 200},
				{"name": "mcp__beta__c", "serverName": "beta", "tokens": 50},
			}, "mcpInstructions": []map[string]any{{"serverName": "alpha", "tokens": 25}}})
		case "get_skills_dialog":
			ok(map[string]any{"skills": []map[string]any{
				{"name": "one", "display_name": "one", "description": "the first", "source": "user", "tokens": 10, "state": "on"},
				{"name": "plug:two", "display_name": "plug:two", "description": "the second", "source": "plugin", "tokens": 20, "state": "on", "locked_by": "plugin"},
			}})
		case "initialize":
			ok(map[string]any{"claude_code_version": "9.9.9", "account": map[string]any{"email": "me@example.com", "subscriptionType": "Claude Max", "apiProvider": "firstParty"}})
		case "list_models":
			ok(map[string]any{"models": []map[string]any{
				{"value": "default", "displayName": "Default (recommended)", "description": "Big 2 · best", "supportsEffort": true},
				{"value": "big", "displayName": "Big 2", "description": "best", "supportsEffort": true, "supportedEffortLevels": []string{"low", "high"}},
				{"value": "claude-big-1", "displayName": "Big 1", "description": "older"},
			}})
		case "get_usage":
			at := func(u float64, unix int64) map[string]any {
				return map[string]any{"utilization": u, "resets_at": time.Unix(unix, 0).UTC().Format(time.RFC3339Nano), "limit_dollars": nil, "used_dollars": nil}
			}
			spend := at(0, 1_802_000_000)
			spend["limit_dollars"], spend["used_dollars"] = 250, 20
			ok(map[string]any{"subscription_type": "max", "session": map[string]any{"total_cost_usd": cost, "total_api_duration_ms": 150 * out, "model_usage": totals()},
				"behaviors": map[string]any{"day": map[string]any{"request_count": 2947, "session_count": 23,
					"behaviors":   []map[string]any{{"key": "long_context", "pct": 67, "count": 1542}},
					"agents":      []map[string]any{{"name": "general-purpose", "pct": 7}},
					"mcp_servers": []map[string]any{{"name": "plugin:playwright:playwright", "pct": 11}}}},
				"rate_limits": map[string]any{
					"limits": []map[string]any{
						{"kind": "session", "percent": 9, "resets_at": "2026-10-15T10:20:00.2+00:00"},
						{"kind": "weekly_scoped", "percent": 27, "resets_at": "2026-10-15T10:00:00+00:00", "scope": map[string]any{"model": map[string]any{"display_name": "Fable"}}},
					},
					"spend":               map[string]any{"enabled": true, "used": map[string]any{"amount_minor": 125, "exponent": 2}, "limit": map[string]any{"amount_minor": 5000, "exponent": 2}},
					"seven_day_breakdown": map[string]any{"rows": []map[string]any{{"display_name": "Claude Code", "percent": 96}, {"display_name": "Chats", "percent": 1}}},
					"five_hour":           at(12, 1_800_010_000), "seven_day": at(33, 1_800_500_000), "seven_day_opus": nil,
					"seven_day_sonnet": at(0, 1_800_500_000), "seven_day_fable": at(40, 1_800_500_000), "iguana_necktie": spend,
					"extra_usage": map[string]any{"is_enabled": true, "monthly_limit": 5000, "utilization": nil}, "odd": 5,
				}})
		case "fail":
			emit(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "error", "request_id": r.RequestID, "error": "no such thing"}})
		default:
			ok(map[string]any{})
		}
		return true
	}
	failRetry, longTries, ackAlways := false, -1, false
	for line := range lines {
		if control(line) {
			continue
		}
		replay(line)
		text, images := read(line)
		in := text // what follows the view: triggers in the view are of turns before
		if i := strings.LastIndex(text, "</chat>"); i >= 0 {
			in = text[i:]
		}
		switch {
		case strings.HasSuffix(text, viewGoesOn):
			if strings.Contains(text, "slow-ack") {
				select {
				case <-time.After(300 * time.Millisecond):
				case <-stop: // as Claude Code, which exits on SIGTERM
					return
				}
			}
			result("ok")
		case strings.Contains(in, "turn-hit-limit") || strings.Contains(in, "agent-hit-limit"): // the plan's limit, once, resetting in a second or two
			kind := "agent"
			if strings.Contains(in, "turn-hit-limit") {
				kind = "turn"
			}
			flag := base + ".limit-" + kind
			if _, err := os.Stat(flag); err == nil {
				result("went on after the limit")
			} else {
				os.WriteFile(flag, nil, 0o600)
				emit(map[string]any{"type": "result", "is_error": true, "result": fmt.Sprintf("Claude AI usage limit reached|%d", time.Now().Add(2*time.Second).Unix())})
			}
		case strings.Contains(in, "Too long:") && longTries >= 0: // each try a byte shorter, a head echoed
			longTries++
			result(fmt.Sprintf("3+1|%s", strings.Repeat("y", 700-longTries)))
		case strings.Contains(in, "Too long:") && failRetry:
			emit(map[string]any{"type": "result", "is_error": true, "result": "overloaded"})
		case strings.Contains(in, "Too long:"):
			if strings.Contains(text, "your line is 600 bytes") && strings.Contains(text, strings.Repeat("x", nodeMax)+"| ← LIMIT") {
				result("short line")
			} else {
				result("bad retry: " + text)
			}
		case strings.Contains(in, "was the reply to the view's first message only") && ackAlways:
			result("Ok.")
		case strings.Contains(in, "was the reply to the view's first message only"):
			result("the line at last")
		case strings.Contains(in, "Compaction:") && strings.Contains(in, "answers-ok"):
			ackAlways = strings.Contains(in, "always")
			result("ok")
		case strings.Contains(in, "Compaction:") && strings.Contains(in, "empty-error"):
			emit(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "result": ""})
		case strings.Contains(in, "Compaction:") && strings.Contains(in, "always-long"):
			longTries = 0
			result(fmt.Sprintf("3+1|%s", strings.Repeat("y", 700)))
		case strings.Contains(in, "Compaction:") && strings.Contains(in, "make-it-long"):
			failRetry = strings.Contains(in, "then-fail")
			result(strings.Repeat("x", 600))
		case strings.Contains(in, "Compaction:") && strings.Contains(in, "be-flagged") && (strings.Contains(in, "always") || flagOf(os.Args, "--model") != "opus"):
			emit(map[string]any{"type": "result", "is_error": true, "result": "API Error: Small's safeguards flagged this message (https://www.anthropic.com/legal/aup). This sometimes happens with safe, normal conversations.\n\nTry rephrasing the request in a new session or change your model.\n\nDetails: `[reasoning_extraction]`"})
		case strings.Contains(in, "Compaction:") && strings.Contains(in, "be-flagged"):
			result("opus line")
		case strings.Contains(in, "Compaction:"):
			result(fmt.Sprintf("line with %d images", images))
		case strings.HasPrefix(text, "/compact "): // at rest, a while
			time.Sleep(300 * time.Millisecond)
			emit(map[string]any{"type": "system", "subtype": "compact_boundary", "compact_metadata": map[string]any{"trigger": "manual", "pre_tokens": 300000, "post_tokens": 20000}})
			result("")
		case strings.Contains(in, "compacted in the middle of the task"): // the page's compact, mid-task: it goes on
			result(fmt.Sprintf("went on: view %v, task %v, message %v", strings.Contains(text, "<chat>"), strings.Contains(in, "step-task"), strings.Contains(in, "meanwhile")))
		case strings.Contains(in, "Your context was compacted"): // the view and the task again, then Opt's message
			result(fmt.Sprintf("anchored: view %v, task %v, message %v", strings.Contains(text, "<chat>"), strings.Contains(in, "big-task"), strings.Contains(in, "next step")))
		case strings.Contains(in, "grow-task"): // past its window mid-task: Claude Code compacts it between two steps
			say(block{Type: "tool_use", ID: "g1", Name: "Read", Input: []byte(`{"file_path":"big"}`)})
			emit(map[string]any{"type": "user", "message": map[string]any{"content": []block{{Type: "tool_result", ToolID: "g1", Content: []byte(`"lots"`)}}}})
			emit(map[string]any{"type": "system", "subtype": "status", "status": "compacting"})
			emit(map[string]any{"type": "system", "subtype": "status", "status": nil})
			emit(map[string]any{"type": "system", "subtype": "compact_boundary", "compact_metadata": map[string]any{"trigger": "auto", "pre_tokens": 410000, "post_tokens": 30000}})
			emit(map[string]any{"type": "assistant", "message": map[string]any{"content": []map[string]any{{"type": "text", "text": "grown"}},
				"usage": map[string]any{"input_tokens": 10, "cache_read_input_tokens": 31000}}})
			result("did the grown one")
		case strings.Contains(in, "slow-task"): // a call that runs until interrupted; a message meanwhile waits, as Claude Code's, and runs as a turn of its own after
			say(block{Type: "tool_use", ID: "s1", Name: "Bash", Input: []byte(`{"command":"sleep 600"}`)})
			var waiting []string
			for l := range lines {
				if !control(l) {
					waiting = append(waiting, l)
				} else if strings.Contains(l, `"interrupt"`) {
					emit(map[string]any{"type": "user", "message": map[string]any{"content": []block{{Type: "tool_result", ToolID: "s1", IsError: true,
						Content: []byte(`"The user doesn't want to proceed with this tool use. The tool use was rejected."`)}}}})
					emit(map[string]any{"type": "user", "message": map[string]any{"content": []block{{Type: "text", Text: "[Request interrupted by user for tool use]"}}}})
					emit(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "result": ""})
					break
				}
			}
			for _, l := range waiting {
				replay(l)
				text, _ := read(l)
				result("read now: " + text)
			}
		case strings.Contains(in, "hurry"):
			result("hurried: " + in)
		case strings.Contains(in, "step-task"): // a step at a time until interrupted, as Claude Code: a queued message runs as a turn of its own
			for n := 1; ; n++ {
				id := fmt.Sprint("t", n)
				say(block{Type: "tool_use", ID: id, Name: "Bash", Input: []byte(fmt.Sprintf(`{"command":"step %d"}`, n))})
				emit(map[string]any{"type": "user", "message": map[string]any{"content": []block{{Type: "tool_result", ToolID: id, Content: []byte(`"ok"`)}}}})
				l, interrupted := "", false
				select {
				case l = <-lines:
				case <-time.After(100 * time.Millisecond):
				}
				if l != "" {
					var r struct {
						Request map[string]any `json:"request"`
					}
					json.Unmarshal([]byte(l), &r)
					interrupted = r.Request["subtype"] == "interrupt"
					if !interrupted && !control(l) {
						replay(l)
						next, _ := read(l)
						say(textBlock("noted: " + next))
					}
				}
				if interrupted {
					appendRaw(base+".ctl", []byte(`{"subtype":"interrupt"}`+"\n"))
					emit(map[string]any{"type": "user", "message": map[string]any{"content": []block{{Type: "text", Text: "[Request interrupted by user]"}}}})
					emit(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "result": ""})
					break
				}
				if n == 50 {
					result("never interrupted")
					break
				}
			}
		case strings.Contains(in, "late-task"): // a step, then a while writing its reply: a message meanwhile runs as a turn of its own
			say(block{Type: "tool_use", ID: "l1", Name: "Bash", Input: []byte(`{"command":"step"}`)})
			emit(map[string]any{"type": "user", "message": map[string]any{"content": []block{{Type: "tool_result", ToolID: "l1", Content: []byte(`"ok"`)}}}})
			time.Sleep(500 * time.Millisecond)
			result("late done")
		case strings.Contains(in, "pile-task"): // as late-task; then, as Claude Code 2.1.318 took messages waiting at a turn's end, the first two as one turn, echoed alone and then together, the third as a turn of its own
			say(block{Type: "tool_use", ID: "p1", Name: "Bash", Input: []byte(`{"command":"step"}`)})
			emit(map[string]any{"type": "user", "message": map[string]any{"content": []block{{Type: "tool_result", ToolID: "p1", Content: []byte(`"ok"`)}}}})
			time.Sleep(500 * time.Millisecond)
			result("pile done")
			var waiting []string
			for len(waiting) < 3 {
				if l := <-lines; !control(l) {
					waiting = append(waiting, l)
				}
			}
			first, _ := read(waiting[0])
			second, _ := read(waiting[1])
			replay(waiting[0])
			var both map[string]any
			json.Unmarshal([]byte(waiting[1]), &both)
			both["isReplay"], both["message"] = true, map[string]any{"role": "user", "content": []block{textBlock(first + "\n"), textBlock(second)}}
			emit(both)
			result(fmt.Sprintf("together: %q", first+"\n"+second))
			replay(waiting[2])
			third, _ := read(waiting[2])
			result(fmt.Sprintf("answer to %q", third))
		case strings.Contains(in, "big-task"):
			emit(map[string]any{"type": "assistant", "message": map[string]any{"content": []map[string]any{{"type": "text", "text": "working"}},
				"usage": map[string]any{"input_tokens": 10, "cache_read_input_tokens": 300000}}})
			result("did the big one")
		case strings.Contains(in, "fail-then-ok"): // as a message sent mid-run: a second result in the same call
			emit(map[string]any{"type": "result", "is_error": true, "result": "overloaded"})
			result("recovered")
		case strings.Contains(in, "side-fail"):
			emit(map[string]any{"type": "result", "is_error": true, "result": "overloaded"})
		case strings.Contains(in, "side-ask"): // a side question's call asks, and gets the answer at once
			emit(map[string]any{"type": "control_request", "request_id": "perm-b", "request": map[string]any{
				"subtype": "can_use_tool", "tool_name": "mcp__opt__spawn", "input": map[string]any{"name": "X"}}})
			for l := range lines {
				var r struct {
					Response struct {
						RequestID string         `json:"request_id"`
						Response  jsontext.Value `json:"response"`
					} `json:"response"`
				}
				if json.Unmarshal([]byte(l), &r); r.Response.RequestID == "perm-b" {
					result(fmt.Sprintf("answered %s to %q", r.Response.Response, in))
					break
				}
			}
		case strings.Contains(in, "ask-then-cancel"):
			// Claude Code asks, then takes the question back.
			emit(map[string]any{"type": "control_request", "request_id": "perm-9", "request": map[string]any{
				"subtype": "can_use_tool", "tool_name": "Bash", "input": map[string]any{"command": "ls"}}})
			time.Sleep(time.Second)
			emit(map[string]any{"type": "control_cancel_request", "request_id": "perm-9"})
			result("taken back")
		case strings.Contains(in, "ask-permission"):
			// As Claude Code in manual mode: it asks, and waits for the
			// answer, taking mode switches meanwhile.
			say(block{Type: "tool_use", ID: "a1", Name: "Bash", Input: []byte(`{"command":"rm x"}`)})
			emit(map[string]any{"type": "control_request", "request_id": "perm-1", "request": map[string]any{
				"subtype": "can_use_tool", "tool_name": "Bash", "display_name": "Bash", "input": map[string]any{"command": "rm x"},
				"description": "Remove x", "tool_use_id": "a1", "permission_suggestions": []map[string]any{
					{"type": "addRules", "rules": []map[string]any{{"toolName": "Bash", "ruleContent": "rm *"}}, "behavior": "allow", "destination": "localSettings"},
					{"type": "addDirectories", "directories": []string{"/far"}, "destination": "session"}}}})
			var modes []string
			for l := range lines {
				var r struct {
					Type     string         `json:"type"`
					Request  map[string]any `json:"request"`
					Response struct {
						RequestID string         `json:"request_id"`
						Response  jsontext.Value `json:"response"`
					} `json:"response"`
				}
				json.Unmarshal([]byte(l), &r)
				if r.Type == "control_request" && r.Request["subtype"] == "set_permission_mode" {
					modes = append(modes, r.Request["mode"].(string))
				}
				if r.Type == "control_response" && r.Response.RequestID == "perm-1" {
					result(fmt.Sprintf("modes %v; %s", modes, r.Response.Response))
					break
				}
				control(l)
			}
		case strings.Contains(in, "wait-for-message"):
			say(textBlock("waiting"), block{Type: "tool_use", ID: "w1", Name: "Bash", Input: []byte(`{"command":"wait"}`)})
			// as Claude Code ends the message while the tool runs
			stream(map[string]any{"type": "content_block_stop"})
			stream(map[string]any{"type": "message_delta", "usage": map[string]any{"output_tokens": 7}})
			select {
			case l := <-lines:
				next, _ := read(l)
				result("got: " + next)
			case <-stop: // as Claude Code, stopped mid-tool
				os.Exit(143)
			}
		case strings.Contains(in, "tool-after-pause"):
			say(textBlock("pausing"))
			time.Sleep(400 * time.Millisecond)
			say(block{Type: "tool_use", ID: "p1", Name: "Bash", Input: []byte(`{"command":"x"}`)})
			next, _ := read(<-lines)
			result("got: " + next)
		case strings.Contains(in, "wait-for-stop"):
			say(textBlock("working"))
			<-stop
			os.Exit(143)
		case strings.Contains(in, "answer-then-linger"): // as Claude Code, slow to exit after its result
			result("answered")
			<-stop
			os.Exit(143)
		case strings.Contains(in, "stream-reply"):
			emit(map[string]any{"type": "rate_limit_event", "rate_limit_info": map[string]any{"status": "allowed", "unifiedWindows": map[string]any{
				"five_hour": map[string]any{"utilization": 0.09, "resetsAt": 1_800_010_000}, "seven_day": map[string]any{"utilization": 0.31, "resetsAt": 1_800_500_000}}}})
			stream(map[string]any{"type": "message_start", "message": map[string]any{"usage": map[string]any{"output_tokens": 5}}})
			stream(map[string]any{"type": "content_block_start", "content_block": map[string]any{"type": "thinking"}})
			stream(map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "thinking_delta", "thinking": "hmm"}})
			say(block{Type: "thinking", Thinking: "hmm"})
			stream(map[string]any{"type": "content_block_start", "content_block": map[string]any{"type": "text"}})
			stream(map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "text_delta", "text": "Hello"}})
			stream(map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "text_delta", "text": " world"}})
			say(textBlock("Hello world"))
			stream(map[string]any{"type": "message_delta", "usage": map[string]any{"output_tokens": 42}})
			emit(map[string]any{"type": "result", "result": "Hello world"})
		case strings.Contains(in, "stream-think-bare"): // its thinking streamed, its block without it
			stream(map[string]any{"type": "content_block_start", "content_block": map[string]any{"type": "thinking"}})
			stream(map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "thinking_delta", "thinking": "first, "}})
			stream(map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "thinking_delta", "thinking": "then"}})
			say(block{Type: "thinking"})
			say(textBlock("Hello world"))
			result("Hello world")
		case strings.Contains(in, "stream-tool"):
			stream(map[string]any{"type": "message_start", "message": map[string]any{"usage": map[string]any{"output_tokens": 1}}})
			stream(map[string]any{"type": "content_block_start", "content_block": map[string]any{"type": "tool_use", "name": "Bash"}})
			stream(map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "input_json_delta", "partial_json": `{"command": "echo `}})
			stream(map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "input_json_delta", "partial_json": `hi"}`}})
			time.Sleep(500 * time.Millisecond)
			say(block{Type: "tool_use", ID: "s1", Name: "Bash", Input: []byte(`{"command":"echo hi"}`)})
			emit(map[string]any{"type": "user", "message": map[string]any{"content": []block{{Type: "tool_result", ToolID: "s1", Content: []byte(`"hi"`)}}}})
			result("done")
		case strings.Contains(in, "stream-then-stop"):
			stream(map[string]any{"type": "message_start", "message": map[string]any{"usage": map[string]any{"output_tokens": 1}}})
			stream(map[string]any{"type": "content_block_start", "content_block": map[string]any{"type": "text"}})
			stream(map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "text_delta", "text": "half a"}})
			stream(map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "text_delta", "text": " reply"}})
			<-stop
			emit(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "result": ""})
			os.Exit(143)
		default:
			say(block{Type: "tool_use", Name: "Read", Input: []byte(`{"file_path":"x.png"}`)}, block{Type: "tool_use", Name: "mcp__opt__date", Input: []byte(`{"id":0}`)})
			img, _ := json.Marshal([]block{{Type: "image", Source: &source{Type: "base64", MediaType: "image/png", Data: "iVBORw0KGgoAAAANSUhEUg=="}}})
			emit(map[string]any{"type": "user", "message": map[string]any{"content": []block{{Type: "tool_result", Content: img}}}})
			result(fmt.Sprintf("answer to %q with %d images", text, images))
		}
	}
}

// fakeArgsFile is where the fake agent a's calls record their arguments.
func fakeArgsFile(a *Agent) string { return filepath.Join(filepath.Dir(a.claude), "args") }

// fakeAgent runs its calls on fakeClaude, recording each call's arguments.
func fakeAgent(t *testing.T, c *Chat) (*Agent, func() [][]string) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	argsFile := filepath.Join(bin, "args")
	script := fmt.Sprintf("#!/bin/sh\nOPT_FAKE_CLAUDE=1 OPT_FAKE_ARGS=%q exec %q \"$@\"\n", argsFile, self)
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	a := &Agent{claude: filepath.Join(bin, "claude"), chat: c, system: "system", mcpConfig: "turn-mcp", agentMCP: "agent-mcp", model: "big", amodel: "mid", cmodel: "small",
		perm: "auto", cwd: t.TempDir(), tools: "Read", running: map[string]*proc{}, writing: map[string]chan struct{}{},
		report: func(text string) { c.Log("work", text) }, mems: newAgentMems(c, defaultAgentJobs)}
	a.life, a.stop = context.WithCancel(context.Background())
	t.Cleanup(a.quit)
	return a, func() [][]string {
		b, _ := os.ReadFile(argsFile)
		var calls [][]string
		for line := range strings.Lines(string(b)) {
			var args []string
			json.Unmarshal([]byte(line), &args)
			calls = append(calls, args)
		}
		return calls
	}
}

func flagOf(args []string, name string) string {
	if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

// A turn: the view's first part answered "ok" and dropped, the message with
// its image after the rest, and every step logged, a tool result's image too.
func TestTurn(t *testing.T) {
	t.Parallel()
	c, _ := fakeChat(t, t.TempDir(), 100)
	for i := range 70 {
		c.Log("note", fmt.Sprint("note ", i))
	}
	a, calls := fakeAgent(t, c)
	img, _ := c.saveImage([]byte(pngHead))
	if err := (&Turn{agent: a}).Run(context.Background(), []message{{kind: "user", text: "hi", images: []string{img}}}); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range c.msgs[70:] {
		got = append(got, fmt.Sprintf("%s: %s %d", m.Kind, m.Text, len(m.Images)))
	}
	rest := "<chat>\n64+1|note: note 64\n65+1|note: note 65\n66+1|note: note 66\n67+1|note: note 67\n68+1|note: note 68\n69+1|note: note 69\n</chat>"
	want := []string{"user: hi 1", `tool: Read {"file_path":"x.png"} 0`, `tool: date {"id":0} 0`, "echo: [image] 1", fmt.Sprintf("opt: answer to %q with 1 images 0", rest+"hi")}
	if !slices.Equal(got, want) {
		t.Fatalf("logged:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	args := calls()[0]
	if flagOf(args, "--model") != "big" || flagOf(args, "--permission-mode") != "auto" || flagOf(args, "--mcp-config") != "turn-mcp" ||
		flagOf(args, "--tools") != "Read" || flagOf(args, "--system-prompt") != "system" || flagOf(args, "--settings") != `{"autoCompactEnabled":false}` {
		t.Fatalf("turn args: %q", args)
	}
}

// A compaction: same system prompt and tools, every call blocked, and a
// line too long tried again with the cut.
func TestCompact(t *testing.T) {
	t.Parallel()
	c, _ := fakeChat(t, t.TempDir(), 100)
	a, calls := fakeAgent(t, c)
	lines := make([]string, 70)
	for i := range lines {
		lines[i] = fmt.Sprintf("%d+1|note: %d", i, i)
	}
	got, err := a.Compact(context.Background(), lines, len(lines), []block{textBlock("Compaction: make-it-long")})
	if err != nil || got != "short line" {
		t.Fatalf("Compact = %q, %v", got, err)
	}
	img, _ := c.saveImage([]byte(pngHead))
	got, err = a.Compact(context.Background(), nil, 0, append([]block{textBlock("Compaction: x")}, c.fileBlocks([]string{img})...))
	if err != nil || got != "line with 1 images" {
		t.Fatalf("Compact = %q, %v", got, err)
	}
	args := calls()[0]
	if flagOf(args, "--model") != "small" || flagOf(args, "--permission-mode") != "default" || flagOf(args, "--mcp-config") != "turn-mcp" ||
		flagOf(args, "--tools") != "Read" || flagOf(args, "--system-prompt") != "system" || flagOf(args, "--settings") != noTools {
		t.Fatalf("compaction args: %q", args)
	}
	got, err = a.Compact(context.Background(), nil, 0, []block{textBlock("Compaction: make-it-long then-fail")})
	if err != nil || got != strings.Repeat("x", 600) {
		t.Fatalf("a failed retry lost the line in hand: %q, %v", got, err)
	}
	// Five tries, the shortest line kept, without a head it echoed.
	got, err = a.Compact(context.Background(), nil, 0, []block{textBlock("Compaction: always-long")})
	if err != nil || got != strings.Repeat("y", 696) {
		t.Fatalf("Compact = %d bytes %.8q, %v; want the fifth try's 696", len(got), got, err)
	}
	// An "ok" is the first message's reply, given to the input: asked again
	// once, then a failure, never a line.
	got, err = a.Compact(context.Background(), lines, len(lines), []block{textBlock("Compaction: answers-ok")})
	if err != nil || got != "the line at last" {
		t.Fatalf("an ok was not asked again: %q, %v", got, err)
	}
	got, err = a.Compact(context.Background(), nil, 0, []block{textBlock("Compaction: answers-ok always")})
	if err == nil {
		t.Fatalf("an ok twice became the line %q", got)
	}
	// A summary call on a different model from the turns, with -compact-bare,
	// gets no tools: Claude Code's reminders for them reached the summaries.
	a.cbare = true
	if _, err := a.Compact(context.Background(), nil, 0, []block{textBlock("Compaction: x")}); err != nil {
		t.Fatal(err)
	}
	all := calls()
	if args := all[len(all)-1]; flagOf(args, "--tools") != "" || flagOf(args, "--model") != "small" {
		t.Fatalf("bare compaction args: %q", args)
	}
	a.cbare = false
	if n, u := a.takeCompactions(); n != 7 || u.Read == 0 {
		t.Fatalf("compactions counted: %d, %v", n, u)
	}

	// One the safeguards flag goes to Opus at once, and if Opus refuses
	// too, fails as flagged: its content decides, so no try is left.
	got, err = a.Compact(context.Background(), nil, 0, []block{textBlock("Compaction: be-flagged")})
	if all := calls(); err != nil || got != "opus line" || flagOf(all[len(all)-2], "--model") != "small" || flagOf(all[len(all)-1], "--model") != "opus" {
		t.Fatalf("flagged: %q, %v", got, err)
	}
	n := len(calls())
	if _, err = a.Compact(context.Background(), nil, 0, []block{textBlock("Compaction: be-flagged always")}); !errors.Is(err, errFlagged) || len(calls()) != n+2 {
		t.Fatalf("flagged on both: %v, %d calls", err, len(calls())-n)
	}
	a.cmodel = "opus"
	if _, err = a.Compact(context.Background(), nil, 0, []block{textBlock("Compaction: be-flagged always")}); !errors.Is(err, errFlagged) || len(calls()) != n+3 {
		t.Fatalf("flagged on Opus: %v, %d calls", err, len(calls())-n-2)
	}
}

// A message sent while a turn runs reaches it, and is logged once.
func TestMidRun(t *testing.T) {
	t.Parallel()
	c, _ := fakeChat(t, t.TempDir(), 100)
	a, _ := fakeAgent(t, c)
	turn := &Turn{agent: a}
	done := make(chan error)
	go func() { done <- turn.Run(context.Background(), []message{{kind: "user", text: "wait-for-message"}}) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.mu.Lock()
		working := len(c.msgs) == 3
		c.mu.Unlock()
		if working {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the turn never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !turn.Send(&message{kind: "user", text: "banana"}) {
		t.Fatal("the running turn took no message")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if turn.Send(&message{kind: "user", text: "late"}) {
		t.Fatal("a finished turn took a message")
	}
	var got []string
	for _, m := range c.msgs {
		got = append(got, m.Kind+": "+m.Text)
	}
	if !slices.Equal(got, []string{"user: wait-for-message", "opt: waiting", `tool: Bash {"command":"wait"}`, "user: banana", "opt: got: banana"}) {
		t.Fatalf("logged: %q", got)
	}
}

// A subagent: same tools from its own MCP address, its steps in its own log,
// its report back as one work message; quitting stops it and says so.
func TestSubagentsAndQuit(t *testing.T) {
	t.Parallel()
	c, _ := fakeChat(t, t.TempDir(), 100)
	a, calls := fakeAgent(t, c)
	reported := make(chan string, 2)
	a.report = func(text string) { c.Log("work", text); reported <- text }
	if got := a.Spawn("Scout", "look around", "", "", 0, nil); !strings.HasPrefix(got, "Started [Scout]") {
		t.Fatal(got)
	}
	report := func() string {
		select {
		case got := <-reported:
			return got
		case <-time.After(10 * time.Second):
			t.Fatal("no report")
			return ""
		}
	}
	if got, want := report(), fmt.Sprintf("[Scout] answer to %q with 0 images\n\nRan on mid. Its chat: zoom(\"Scout\")", "<chat>\n</chat>You are subagent [Scout]. Your task:\nlook around"); got != want {
		t.Fatalf("report %q, want %q", got, want)
	}
	if !strings.Contains(agentPlain(c.dir, "[Scout]"), `tool: Read {"file_path":"x.png"}`+"\n\ntool: date {\"id\":0}") {
		t.Fatalf("Scout's log: %q", agentPlain(c.dir, "Scout"))
	}
	if got := a.Spawn("Scout", "again", "max", "fable", 0, nil); !strings.HasPrefix(got, "Started [Scout-2]") || !strings.HasPrefix(report(), "[Scout-2] ") {
		t.Fatalf("a second Scout: %q", got)
	}
	if args := calls()[0]; flagOf(args, "--model") != "mid" || flagOf(args, "--mcp-config") != "agent-mcp" || flagOf(args, "--tools") != "Read" ||
		flagOf(args, "--settings") != `{"autoCompactEnabled":false}` || slices.Contains(args, "--autocompact") || slices.Contains(args, "--effort") {
		t.Fatalf("subagent args: %q", args)
	}
	if args := calls()[1]; flagOf(args, "--effort") != "max" || flagOf(args, "--model") != "fable" {
		t.Fatalf("a subagent spawned on fable at max effort: %q", args)
	}
	if got := a.Spawn("Scout", "x", "", "two words", 0, nil); !strings.HasPrefix(got, "model is one word") {
		t.Fatal(got)
	}
	if got := a.Spawn("Scout", "x", "huge", "", 0, nil); !strings.HasPrefix(got, "effort must be one of") {
		t.Fatal(got)
	}

	a.Spawn("Sleeper", "wait-for-stop", "", "", 0, nil)
	deadline := time.Now().Add(10 * time.Second)
	for {
		a.mu.Lock()
		p := a.running["Sleeper"]
		a.mu.Unlock()
		if p != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Sleeper never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := a.Tell("[Sleeper]", "hurry"); got != "Sent." {
		t.Fatal(got)
	}
	quit := make(chan struct{})
	go func() { a.quit(); close(quit) }()
	select {
	case <-quit:
	case <-time.After(10 * time.Second):
		t.Fatal("quit hung")
	}
	if last := c.msgs[len(c.msgs)-1]; last.Text != "[Sleeper] stopped: opt-chat quit before this subagent finished. "+resumeHint("Sleeper")+"\n\nRan on mid. Its chat: zoom(\"Sleeper\")" {
		t.Fatalf("last message: %q", last.Text)
	}
	if !strings.Contains(agentPlain(c.dir, "Sleeper"), "opt: hurry") {
		t.Fatalf("Sleeper's log: %q", agentPlain(c.dir, "Sleeper"))
	}
	if got := a.Spawn("Late", "x", "", "", 0, nil); got != "opt-chat is quitting." {
		t.Fatal(got)
	}
}

// The rail's stop: one at work stops mid-step, with a note in the chat and
// no report; one at rest just ends. Each then clears from the rail.
func TestStopAgent(t *testing.T) {
	t.Parallel()
	c, _ := fakeChat(t, t.TempDir(), 100)
	a, _ := fakeAgent(t, c)
	reported := make(chan string, 4)
	a.report = func(text string) { c.Log("work", text); reported <- text }
	state := func(name string) string {
		a.mu.Lock()
		defer a.mu.Unlock()
		if s := a.subs[name]; s != nil {
			return s.State
		}
		return ""
	}
	waitState := func(name, want string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); state(name) != want; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("[%s] is %q, never %q", name, state(name), want)
			}
		}
	}

	a.Spawn("Scout", "look around", "", "", 0, nil)
	<-reported
	waitState("Scout", "resting")
	if a.ClearAgent("Scout") {
		t.Fatal("cleared at rest")
	}
	if !a.StopAgent("Scout") {
		t.Fatal("no stop at rest")
	}
	waitState("Scout", "ended")
	waitFor(t, "Scout's call to end", func() bool { return a.ClearAgent("Scout") }) // "ended" comes just before
	if state("Scout") != "" {
		t.Fatal("Scout not cleared")
	}

	a.Spawn("Sleeper", "wait-for-stop", "", "", 0, nil)
	waitState("Sleeper", "working")
	if !a.StopAgent("Sleeper") {
		t.Fatal("no stop at work")
	}
	waitState("Sleeper", "halted")
	select {
	case got := <-reported:
		t.Fatalf("a report: %q", got)
	case <-time.After(100 * time.Millisecond):
	}
	waitFor(t, "the stop logged", func() bool { // by the subagent's goroutine, maybe after its state shows
		c.mu.Lock()
		defer c.mu.Unlock()
		last := c.msgs[len(c.msgs)-1]
		return last.Kind == "work" && strings.HasPrefix(last.Text, "[Sleeper] stopped: the user stopped it from the page")
	})
	if r, _ := a.loadRecord("Sleeper"); r.State != "halted" {
		t.Fatalf("record: %q", r.State)
	}
	if a.StopAgent("Sleeper") || !a.ClearAgent("Sleeper") {
		t.Fatal("Sleeper stopped twice, or not cleared")
	}
}

// Calls drop the launching Claude Code session's variables and run without
// background shells.
func TestChildEnv(t *testing.T) {
	t.Parallel()
	env := childEnvOf([]string{"CLAUDECODE=1", "CLAUDE_CODE_SESSION_ID=s", "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=0", "OPT_KEEP=yes"})
	has := func(kv string) bool { return slices.Contains(env, kv) }
	if slices.ContainsFunc(env, func(kv string) bool {
		return strings.HasPrefix(kv, "CLAUDECODE=") || strings.HasPrefix(kv, "CLAUDE_CODE_SESSION_ID=")
	}) || has("CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=0") || !has("CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1") || !has("OPT_KEEP=yes") {
		t.Fatalf("childEnv: %q", env)
	}
}

// A message that comes while the view's first part is being answered is
// taken by the turn, and sent right after its input.
func TestSendDuringAck(t *testing.T) {
	t.Parallel()
	c, _ := fakeChat(t, t.TempDir(), 100)
	c.Log("note", "slow-ack")
	for i := range 69 {
		c.Log("note", fmt.Sprint("note ", i))
	}
	a, _ := fakeAgent(t, c)
	turn := &Turn{agent: a}
	done := make(chan error)
	go func() { done <- turn.Run(context.Background(), []message{{kind: "user", text: "hi"}}) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		turn.mu.Lock()
		acking := turn.open && turn.p == nil
		turn.mu.Unlock()
		if acking {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the turn never started")
		}
		time.Sleep(time.Millisecond)
	}
	if !turn.Send(&message{kind: "user", text: "early"}) {
		t.Fatal("the turn took no message during its ack")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range c.msgs[70:] {
		got = append(got, m.Kind+": "+m.Text)
	}
	if len(got) < 2 || got[0] != "user: hi" || got[1] != "user: early" || !strings.Contains(got[len(got)-1], `answer to "early"`) {
		t.Fatalf("logged: %q", got)
	}
}

func TestAgentName(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{"[Scout]": "Scout", "My agent": "My-agent", " [a/b] ": "a-b", "[]": "", "x_y-2": "x_y-2"} {
		if got := agentName(in); got != want {
			t.Errorf("agentName(%q) = %q, want %q", in, got, want)
		}
	}
}

// The harness: a message starts a turn, one sent meanwhile joins it, and
// quit logs what still waits.
func TestHarness(t *testing.T) {
	t.Parallel()
	c, _ := fakeChat(t, t.TempDir(), 100)
	a, _ := fakeAgent(t, c)
	h := &harness{agent: a}
	a.report = func(text string) { h.input(message{kind: "work", text: text}) }
	h.input(message{kind: "user", text: "wait-for-message"})
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.mu.Lock()
		n := len(c.msgs)
		c.mu.Unlock()
		if n == 3 { // its "waiting", and its tool call
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no turn")
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.input(message{kind: "user", text: "banana"})
	for {
		h.mu.Lock()
		idle := !h.running
		h.mu.Unlock()
		if idle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the turn never ended")
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.quit()
	h.input(message{kind: "user", text: "after quit"})
	var got []string
	for _, m := range c.msgs {
		got = append(got, m.Kind+": "+m.Text)
	}
	if !slices.Equal(got, []string{"user: wait-for-message", "opt: waiting", `tool: Bash {"command":"wait"}`, "user: banana", "opt: got: banana", "user: after quit"}) {
		t.Fatalf("logged: %q", got)
	}
}

// A subagent is compacted past the window the user set or spawn asked
// for: by Claude Code between two steps (its settings), and at rest if it
// reported past it. Its next message brings the view and its task again; a
// tell that comes while it compacts waits for it.
func TestAgentAutocompact(t *testing.T) {
	t.Parallel()
	c, _ := fakeChat(t, t.TempDir(), 100)
	a, calls := fakeAgent(t, c)
	reported := make(chan string, 4)
	a.report = func(text string) { reported <- text }
	report := func() string {
		select {
		case got := <-reported:
			return got
		case <-time.After(10 * time.Second):
			t.Fatal("no report")
			return ""
		}
	}
	if out, _, err := command(a, "/autocompact 250k"); err != nil || !strings.Contains(out, "past 250k tokens") {
		t.Fatal(out, err)
	}
	if s := loadSettings(c.dir); s.AgentAutocompact != 250_000 {
		t.Fatalf("saved: %d", s.AgentAutocompact)
	}
	for _, bad := range []string{"50k", "2m", "lots"} {
		if _, _, err := command(a, "/autocompact "+bad); err == nil {
			t.Fatalf("/autocompact %s taken", bad)
		}
	}
	a.Spawn("Long", "big-task", "", "", 0, nil)
	if got := report(); !strings.Contains(got, "did the big one") || !strings.Contains(got, "its context at 300k tokens") {
		t.Fatalf("first report: %q", got)
	}
	if got := a.Tell("Long", "next step"); !strings.HasPrefix(got, "Sent: [Long] is compacting its context") {
		t.Fatal(got)
	}
	if got := report(); !strings.Contains(got, "anchored: view true, task true, message true") || !strings.Contains(got, "its context at 20k tokens") {
		t.Fatalf("after the compaction: %q", got)
	}
	if !strings.Contains(agentPlain(c.dir, "Long"), "compacted: 300000 tokens to 20000") {
		t.Fatalf("Long's log: %q", agentPlain(c.dir, "Long"))
	}

	a.Spawn("Later", "big-task", "", "", 0, nil) // told once its compaction is over
	report()
	waitFor(t, "the compaction at rest", func() bool { return strings.Contains(agentPlain(c.dir, "Later"), "compacted:") })
	waitFor(t, "its end", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return !a.resting["Later"].compacting
	})
	a.Tell("Later", "next step")
	if got := report(); !strings.Contains(got, "anchored: view true, task true, message true") {
		t.Fatalf("after the compaction: %q", got)
	}

	if _, _, err := command(a, "/autocompact off"); err != nil {
		t.Fatal(err)
	}
	a.Spawn("Small", "big-task", "", "", 0, nil)
	report()
	a.Spawn("Asked", "big-task", "", "", 400_000, nil) // spawn's own window: not reached
	report()
	if got := a.Spawn("Bad", "x", "", "", 5, nil); !strings.HasPrefix(got, "autocompact must be") {
		t.Fatal(got)
	}
	time.Sleep(500 * time.Millisecond)
	for _, name := range []string{"Small", "Asked"} {
		if strings.Contains(agentPlain(c.dir, name), "compacted:") {
			t.Fatalf("[%s] compacted under its window", name)
		}
	}
	if err := (&Turn{agent: a}).Run(context.Background(), []message{{kind: "user", text: "hi"}}); err != nil {
		t.Fatal(err)
	}
	on := func(n int) string {
		return fmt.Sprintf(`{"autoCompactEnabled":true,"autoCompactWindow":%d}`, n+ccBuffer)
	}
	want := []string{on(250_000), on(250_000), `{"autoCompactEnabled":false}`, on(400_000), `{"autoCompactEnabled":false}`} // Long, Later, Small, Asked, the turn
	got := calls()
	if len(got) != len(want) {
		t.Fatalf("%d calls", len(got))
	}
	for i, args := range got {
		if slices.Contains(args, "--autocompact") || flagOf(args, "--settings") != want[i] {
			t.Fatalf("call %d: %q, want settings %s", i, args, want[i])
		}
	}
}

// -agent-compact-max caps every subagent's window, its own or none: Claude
// Code compacts it past the cap, between two steps, and says so; spawn
// can ask only for less. The chat's turns, compactions and control calls
// never compact.
func TestAgentCompactCap(t *testing.T) {
	t.Parallel()
	c, _ := fakeChat(t, t.TempDir(), 100)
	a, calls := fakeAgent(t, c)
	a.agentCap = 400_000
	reported := make(chan string, 4)
	a.report = func(text string) { reported <- text }
	report := func() string {
		select {
		case got := <-reported:
			return got
		case <-time.After(10 * time.Second):
			t.Fatal("no report")
			return ""
		}
	}
	if got := a.Spawn("Over", "x", "", "", 500_000, nil); got != "autocompact must be from 100000 to 400000 tokens, or left out." {
		t.Fatal(got)
	}
	for _, tl := range a.mcpList() {
		if tl["name"] == "spawn" {
			if w := tl["inputSchema"].(map[string]any)["properties"].(map[string]any)["autocompact"].(map[string]any); w["maximum"] != 400_000 {
				t.Fatalf("spawn's autocompact: %v", w)
			}
		}
	}
	a.Spawn("Grow", "grow-task", "", "", 0, nil)
	if got := report(); !strings.Contains(got, "did the grown one") || !strings.Contains(got, "its context at 31k tokens") {
		t.Fatalf("report: %q", got)
	}
	if log := agentPlain(c.dir, "Grow"); !strings.Contains(log, "compacted: mid-task: 410000 tokens to 30000") {
		t.Fatalf("Grow's log: %q", log)
	}
	a.mu.Lock()
	s, compacted := *a.subs["Grow"], a.resting["Grow"].compacting
	a.mu.Unlock()
	if s.Window != 400_000 || s.State != "resting" || compacted {
		t.Fatalf("after a mid-task compaction: %+v, compacting again %v", s, compacted)
	}
	if got := a.Tell("Grow", "next step"); !strings.HasPrefix(got, "Sent: [Grow] is at work on it") {
		t.Fatal(got)
	}
	if got := report(); !strings.Contains(got, "anchored: view true") { // its view and task again, after a compaction
		t.Fatalf("after its report: %q", got)
	}
	a.Spawn("Lower", "x", "", "", 250_000, nil)
	report()
	a.agentWindow = 600_000 // the user's own: capped too
	a.Spawn("Mine", "x", "", "", 0, nil)
	report()
	if err := (&Turn{agent: a}).Run(context.Background(), []message{{kind: "user", text: "hi"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.control(context.Background(), map[string]any{"subtype": "initialize"}); err != nil {
		t.Fatal(err)
	}
	on := func(n int) string {
		return fmt.Sprintf(`{"autoCompactEnabled":true,"autoCompactWindow":%d}`, n+ccBuffer)
	}
	off := `{"autoCompactEnabled":false}`
	want := []string{on(400_000), on(250_000), on(400_000), off, off} // Grow, Lower, Mine, the turn, the control call
	got := calls()
	if len(got) != len(want) {
		t.Fatalf("%d calls: %q", len(got), got)
	}
	for i, args := range got {
		if flagOf(args, "--settings") != want[i] {
			t.Fatalf("call %d: %q, want settings %s", i, args, want[i])
		}
	}
	lines := make([]string, 70)
	for i := range lines {
		lines[i] = "line"
	}
	if _, err := a.Compact(context.Background(), lines, len(lines), []block{textBlock("Compaction: x")}); err != nil {
		t.Fatal(err)
	}
	if args := calls()[len(want)]; !strings.Contains(strings.Join(args, " "), `"autoCompactEnabled":false`) || strings.Contains(strings.Join(args, " "), "autoCompactWindow") {
		t.Fatalf("a compaction: %q", args)
	}
}

// The page's compact: one at rest compacts now, and its next message brings
// the view and its task again; one at work is interrupted at the end of a
// step, two after a message queued in its turn, compacted, and set to go
// on with its task, a tell meanwhile with it.
func TestCompactAgent(t *testing.T) {
	t.Parallel()
	c, _ := fakeChat(t, t.TempDir(), 100)
	a, _ := fakeAgent(t, c)
	reported := make(chan string, 4)
	a.report = func(text string) { reported <- text }
	report := func() string {
		select {
		case got := <-reported:
			return got
		case <-time.After(10 * time.Second):
			t.Fatal("no report")
			return ""
		}
	}
	if _, ok := a.CompactAgent("Nobody"); ok {
		t.Fatal("compacted no one")
	}
	a.Spawn("Idle", "look around", "", "", 0, nil)
	report()
	if out, ok := a.CompactAgent("Idle"); !ok || out != "[Idle] compacts its context now." {
		t.Fatal(out, ok)
	}
	if _, ok := a.CompactAgent("Idle"); ok {
		t.Fatal("compacted twice at once")
	}
	waitFor(t, "the compaction at rest", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		r := a.resting["Idle"]
		return r != nil && r.compacted && !r.compacting && a.subs["Idle"].State == "resting"
	})
	if !strings.Contains(agentPlain(c.dir, "Idle"), "compacted: 300000 tokens to 20000") {
		t.Fatalf("Idle's log: %q", agentPlain(c.dir, "Idle"))
	}
	a.Tell("Idle", "next step")
	if got := report(); !strings.Contains(got, "anchored: view true") {
		t.Fatalf("after the compaction: %q", got)
	}

	a.Spawn("Busy", "step-task", "", "", 0, nil)
	waitFor(t, "its steps", func() bool { return strings.Contains(agentPlain(c.dir, "Busy"), "step 2") })
	a.Tell("Busy", "a note")
	if out, ok := a.CompactAgent("Busy"); !ok || out != "[Busy] compacts its context at its next step, then goes on." {
		t.Fatal(out, ok)
	}
	a.mu.Lock()
	asked := a.subs["Busy"].Compact
	a.mu.Unlock()
	if !asked {
		t.Fatal("the page doesn't show it asked")
	}
	waitFor(t, "the interrupt", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.resting["Busy"] != nil && a.resting["Busy"].goOn
	})
	if got := a.Tell("Busy", "meanwhile"); !strings.HasPrefix(got, "Sent: [Busy] is compacting its context") {
		t.Fatal(got)
	}
	if got := report(); !strings.Contains(got, "went on: view true, task true, message true") || !strings.Contains(got, "its context at") {
		t.Fatalf("after the compaction: %q", got)
	}
	log := agentPlain(c.dir, "Busy")
	note := strings.Index(log, "agent: noted: a note")
	steps := strings.Count(log[note:strings.Index(log, "compacted: ")], "tool: Bash")
	if note < 0 || steps < 2 || !strings.Contains(log, "compacted: mid-task: 300000 tokens to 20000") {
		t.Fatalf("Busy's log, %d steps after the note: %q", steps, log)
	}
	if n := strings.Count(strings.Join(fakeFiles(a, ".ctl"), ""), `"interrupt"`); n != 1 {
		t.Fatalf("%d interrupts", n)
	}
	if strings.Contains(strings.Join(logged(c), "\n"), "never interrupted") {
		t.Fatal("it reported before it was compacted")
	}
}

// The page switches a subagent's model and effort: its call underway at
// once, through Claude Code's set_model and apply_flag_settings; its
// record for the calls after, and its report says what it ran on.
func TestChooseAgent(t *testing.T) {
	t.Parallel()
	c, _ := fakeChat(t, t.TempDir(), 100)
	a, args := fakeAgent(t, c)
	reported := make(chan string, 4)
	a.report = func(text string) { reported <- text }
	report := func() string {
		select {
		case got := <-reported:
			return got
		case <-time.After(10 * time.Second):
			t.Fatal("no report")
			return ""
		}
	}
	on := func(name string) (agentRecord, sub) {
		r, _ := a.loadRecord(name)
		a.mu.Lock()
		defer a.mu.Unlock()
		return r, *a.subs[name]
	}
	if _, err := a.ChooseAgent("Nobody", "sonnet", "low"); err == nil {
		t.Fatal("chose for no one")
	}
	a.Spawn("Idle", "look around", "high", "opus", 0, nil)
	report()
	out, err := a.ChooseAgent("Idle", "sonnet", "low")
	if err != nil || out != "[Idle] now runs on sonnet, effort low." {
		t.Fatal(out, err)
	}
	ctl := strings.Join(fakeFiles(a, ".ctl"), "\n")
	if !strings.Contains(ctl, `"set_model"`) || !strings.Contains(ctl, `"model":"sonnet"`) || !strings.Contains(ctl, `"apply_flag_settings"`) || !strings.Contains(ctl, `"settings":{"effortLevel":"low"}`) {
		t.Fatalf("its call at rest wasn't switched: %s", ctl)
	}
	if r, s := on("Idle"); r.Model != "sonnet" || r.Effort != "low" || s.Model != "sonnet" || s.Effort != "low" {
		t.Fatalf("record %s %s, rail %s %s", r.Model, r.Effort, s.Model, s.Effort)
	}
	for _, bad := range [][2]string{{"two words", "low"}, {"sonnet", "lots"}} {
		if _, err := a.ChooseAgent("Idle", bad[0], bad[1]); err == nil {
			t.Fatalf("took %q", bad)
		}
	}
	if out, err := a.ChooseAgent("Idle", "", "medium"); err != nil || out != "[Idle] now runs on sonnet, effort medium." { // the model kept
		t.Fatal(out, err)
	}
	if r, _ := on("Idle"); r.Model != "sonnet" || r.Effort != "medium" {
		t.Fatalf("record %s %s", r.Model, r.Effort)
	}
	if !strings.Contains(agentPlain(c.dir, "Idle"), "on: sonnet medium") {
		t.Fatalf("Idle's log doesn't say: %q", agentPlain(c.dir, "Idle"))
	}

	a.StopAgent("Idle")
	waitFor(t, "its call's end", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.halts["Idle"] == nil
	})
	if out, err := a.ChooseAgent("Idle", "fable", "high"); err != nil || out != "[Idle] runs on fable, effort high, from its next call." {
		t.Fatal(out, err)
	}
	a.Tell("Idle", "go on")
	if got := report(); !strings.Contains(got, "Ran on fable high") {
		t.Fatalf("report: %q", got)
	}
	calls := args()
	last := strings.Join(calls[len(calls)-1], " ")
	if !strings.Contains(last, "--model fable") || !strings.Contains(last, "--effort high") || !strings.Contains(last, "--resume") {
		t.Fatalf("resumed as %s", last)
	}

	a.mu.Lock()
	a.running["Soon"] = nil // starting
	a.subs["Soon"] = &sub{Name: "Soon", State: "starting"}
	a.mu.Unlock()
	if out, err := a.ChooseAgent("Soon", "sonnet", "low"); err == nil {
		t.Fatal("chose for one starting:", out)
	}
}

// A turn's input holds the messages recall finds for the user's words (a
// voice message's here), ahead of the user's message, and the log holds
// only that message.
func TestTurnRecalls(t *testing.T) {
	t.Parallel()
	c, _ := fakeChat(t, t.TempDir(), 100)
	a, _ := fakeAgent(t, c)
	c.Log("opt", "The vault key is in Zanzibar. "+strings.Repeat("pad ", 200))
	for i := range 5 { // a word in half the messages or more weighs nothing
		c.Log("note", fmt.Sprint("other ", i))
	}
	waitIdle(t, c)
	a.recall = 8
	voice := `<attachment name="voice 0:02.webm" path="/c/files/ab.webm" size="9 KB">` + "\nwhere is the Zanzibar key?\n</attachment>"
	if err := (&Turn{agent: a}).Run(context.Background(), []message{{kind: "user", extra: voice}}); err != nil { // the words of a voice message
		t.Fatal(err)
	}
	last := c.msgs[len(c.msgs)-1]
	if !strings.Contains(last.Text, `<recall>\n0+1|opt, `) || !strings.Contains(last.Text, `</recall>\n\n<attachment name=\"voice`) {
		t.Fatalf("reply: %q", last.Text)
	}
	if user := c.msgs[6]; user.Text != voice {
		t.Fatalf("logged: %q", user.Text)
	}
}

// A message a call took and logged before it died is never recalled to
// the turn that takes it on.
func TestTurnRecallsNotItself(t *testing.T) {
	t.Parallel()
	c, _ := fakeChat(t, t.TempDir(), 100)
	a, _ := fakeAgent(t, c)
	for i := range 6 {
		c.Log("note", fmt.Sprint("other ", i))
	}
	long := "where is the Zanzibar key? " + strings.Repeat("pad ", 200) // over nodeMax: not shown whole
	c.Log("user", long)                                                 // 6, logged by Send, then the call died
	waitIdle(t, c)
	a.recall = 8
	if err := (&Turn{agent: a}).Run(context.Background(), []message{{kind: "user", text: long, logged: true, at: 6}}); err != nil {
		t.Fatal(err)
	}
	if last := c.msgs[len(c.msgs)-1]; strings.Contains(last.Text, "<recall>") {
		t.Fatalf("recalled itself: %.200q", last.Text)
	}
}

// How long a subagent has been at work, as the turn's input says it.
func TestAtIt(t *testing.T) {
	t.Parallel()
	const m = 60_000
	for _, c := range []struct {
		started, now int64
		want         string
	}{
		{0, 99 * m, ""}, // no record yet
		{10 * m, 10 * m, "under a minute"},
		{10 * m, 11*m - 1, "under a minute"},
		{10 * m, 9 * m, "under a minute"}, // the clock went back
		{10 * m, 11 * m, "1 min"},
		{10 * m, 69*m + 59_999, "59 min"},
		{10 * m, 70 * m, "1 h"},
		{10 * m, 135 * m, "2 h 5 min"},
		{10 * m, 10*m + 50*60*m, "50 h"},
	} {
		if got := atIt(c.started, c.now); got != c.want {
			t.Errorf("atIt(%d, %d) = %q, want %q", c.started, c.now, got, c.want)
		}
	}
}

// A turn's input names the subagents at work, so Opt never starts one again.
func TestTurnNamesRunning(t *testing.T) {
	t.Parallel()
	c, _ := fakeChat(t, t.TempDir(), 100)
	a, _ := fakeAgent(t, c)
	a.running["Scout"], a.running["Ann"], a.running["New"] = nil, nil, nil
	a.subLocked("Ann", func(s *sub) { s.Started = nowMs() - 12*60_000 - 30_000 })
	a.subLocked("New", func(s *sub) { s.Started = nowMs() })
	if err := (&Turn{agent: a}).Run(context.Background(), []message{{kind: "user", text: "hi"}}); err != nil {
		t.Fatal(err)
	}
	last := c.msgs[len(c.msgs)-1]
	// Each with how long it has been at it; Scout's call is reserved, with no record yet.
	if !strings.Contains(last.Text, `[opt-chat] Subagents at work now: [Ann] (for 12 min), [New] (for under a minute), [Scout].\n\nhi`) {
		t.Fatalf("reply: %q", last.Text)
	}
	if user := c.msgs[0]; user.Text != "hi" {
		t.Fatalf("logged: %q", user.Text)
	}
}

// A subagent that has reported rests with its call open: a tell sets it to
// work again, with all it knew, and it reports again; after its rest, its
// call ends.
func TestTellResumes(t *testing.T) {
	t.Parallel()
	c, _ := fakeChat(t, t.TempDir(), 100)
	a, calls := fakeAgent(t, c)
	a.rest = 300 * time.Millisecond
	reported := make(chan string, 2)
	a.report = func(text string) { reported <- text }
	report := func() string {
		select {
		case got := <-reported:
			return got
		case <-time.After(10 * time.Second):
			t.Fatal("no report")
			return ""
		}
	}
	state := func() string { // as the agents rail shows it
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.subsLocked()[0].State
	}
	a.Spawn("Rest", "first", "", "", 0, nil)
	report()
	if got := state(); got != "resting" {
		t.Fatalf("after its report: %s", got)
	}
	if got := a.Tell("Rest", "now the second"); !strings.HasPrefix(got, "Sent: [Rest] is at work on it") {
		t.Fatal(got)
	}
	if got := report(); !strings.HasPrefix(got, `[Rest] answer to "now the second"`) {
		t.Fatalf("second report: %q", got)
	}
	if n := len(calls()); n != 1 {
		t.Fatalf("%d calls: a tell after the report started another", n)
	}
	waitFor(t, "its rest to end", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		_, ok := a.resting["Rest"]
		return !ok
	})
	waitFor(t, "it to show ended", func() bool { return state() == "ended" })
	steps, cut, err := a.steps("Rest")
	var kinds []string
	for _, s := range steps {
		kinds = append(kinds, s.Kind)
	}
	if err != nil || cut || kinds[0] != "task" || steps[0].Text != "first" || !slices.Contains(kinds, "opt") {
		t.Fatalf("its steps: %q %v %v", kinds, cut, err)
	}
	if out, _, _ := command(a, "/agents"); out != "No subagent is at work." {
		t.Fatal(out)
	}
	if got := a.Tell("Rest", "third"); !strings.HasPrefix(got, "Resuming [Rest]") { // its call ended: its saved session goes on
		t.Fatal(got)
	}
	if got := report(); !strings.Contains(got, fmt.Sprintf("%q", resumeNote("ended")+"Opt's message:\nthird")) {
		t.Fatalf("third report: %q", got)
	}
	if all := calls(); len(all) != 2 || flagOf(all[1], "--resume") != flagOf(all[0], "--session-id") {
		t.Fatalf("calls: %q", all)
	}
}

// A subagent stopped by a quit, or by a crash, goes on where it stopped
// when told, its Claude Code session resumed; one whose session is gone
// can't be.
func TestResumeAgent(t *testing.T) {
	t.Parallel()
	c, _ := fakeChat(t, t.TempDir(), 100)
	a, calls := fakeAgent(t, c)
	a.Spawn("Long", "wait-for-stop", "", "", 0, nil)
	waitFor(t, "Long at work", func() bool { return strings.Contains(agentPlain(c.dir, "Long"), "agent: working") })
	a.quit()
	rec, err := a.loadRecord("Long")
	session := flagOf(calls()[0], "--session-id")
	if err != nil || rec.State != "stopped" || rec.Session == "" || rec.Session != session || rec.Task != "wait-for-stop" || rec.Model != "mid" {
		t.Fatalf("its record: %+v, %v; session %q", rec, err, session)
	}

	b, calls := fakeAgent(t, c) // opt-chat again
	if msgs, _ := b.recoverAgents(); len(msgs) != 0 {
		t.Fatalf("after a quit: %v", msgs)
	}
	b.mu.Lock()
	listed := b.subsLocked()
	b.mu.Unlock()
	if len(listed) != 1 || listed[0].State != "stopped" {
		t.Fatalf("the rail: %+v", listed)
	}
	reported := make(chan string, 1)
	b.report = func(text string) { reported <- text }
	if got := b.Tell("Long", "go on"); !strings.HasPrefix(got, "Resuming [Long]") {
		t.Fatal(got)
	}
	select {
	case got := <-reported:
		if !strings.Contains(got, fmt.Sprintf("answer to %q", resumeNote("stopped")+"Opt's message:\ngo on")) {
			t.Fatalf("report: %q", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no report")
	}
	if args := calls()[0]; flagOf(args, "--resume") != session || slices.Contains(args, "--session-id") || slices.Contains(args, "--no-session-persistence") {
		t.Fatalf("resumed with %q", args)
	}

	b.note("Long", func(r *agentRecord) { r.State, r.Pid = "working", 0 }) // as a crash leaves it, its call gone
	b.subs = nil
	if msgs, _ := b.recoverAgents(); len(msgs) != 1 || !strings.HasPrefix(msgs[0].text, "[Long] stopped: opt-chat ended without quitting") {
		t.Fatalf("after a crash: %v", msgs)
	}
	if rec, _ := b.loadRecord("Long"); rec.State != "stopped" {
		t.Fatalf("after a crash: %s", rec.State)
	}
	waitFor(t, "Long at rest", func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.resting["Long"] != nil
	})
	b.mu.Lock()
	b.resting["Long"].p.close()
	b.mu.Unlock()
	waitFor(t, "its call to end", func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.resting["Long"] == nil
	})
	rec, _ = b.loadRecord("Long")
	os.Remove(filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", "-fake", rec.Session+".jsonl"))
	if got := b.Tell("Long", "again"); !strings.Contains(got, "saved session is gone") {
		t.Fatal(got)
	}
	if got := b.Tell("Nobody", "hi"); !strings.Contains(got, "none was saved to resume") {
		t.Fatal(got)
	}
}

// The user's instructions in AGENTS.md reach each call as the file is then:
// read again when it changes, and gone when it is.
func TestAgentsReload(t *testing.T) {
	t.Parallel()
	c, _ := fakeChat(t, t.TempDir(), 100)
	record(c)
	a, calls := fakeAgent(t, c)
	a.agentsMD = filepath.Join(t.TempDir(), "AGENTS.md")
	turn := func() string {
		t.Helper()
		if err := (&Turn{agent: a}).Run(context.Background(), []message{{kind: "user", text: "hi"}}); err != nil {
			t.Fatal(err)
		}
		all := calls()
		return flagOf(all[len(all)-1], "--system-prompt")
	}
	if got := turn(); got != "system" {
		t.Fatalf("no AGENTS.md: %q", got)
	}
	os.WriteFile(a.agentsMD, []byte("- bun only (12)\n"), 0o600)
	if got := turn(); got != "system\n# The user's instructions\n\n- bun only (12)\n" {
		t.Fatalf("with AGENTS.md: %q", got)
	}
	os.WriteFile(a.agentsMD, []byte("- bun only (12)\n- never deploy (40)\n"), 0o600)
	os.Chtimes(a.agentsMD, time.Now(), time.Now().Add(time.Hour)) // a later mtime, however coarse the clock
	if got := turn(); !strings.HasSuffix(got, "- never deploy (40)\n") {
		t.Fatalf("after an edit: %q", got)
	}
	os.Remove(a.agentsMD)
	if got := turn(); got != "system" {
		t.Fatalf("after removal: %q", got)
	}
}

// A leader's ack lets the calls waiting on its first message go as its
// response begins: not at its own events, nor at the answer to a mode
// switch sent meanwhile.
func TestAckReleases(t *testing.T) {
	t.Parallel()
	a := &Agent{writing: map[string]chan struct{}{}}
	out := strings.Join([]string{
		`{"type":"system","subtype":"init"}`,
		`{"type":"control_response","response":{"subtype":"success","request_id":"opt-mode-1"}}`,
		`{"type":"stream_event","event":{"type":"message_start"}}`,
		`{"type":"result","result":"ok"}`,
	}, "\n")
	p := &proc{prefix: "p", ctx: t.Context(), out: bufio.NewScanner(strings.NewReader(out))}
	var held []bool
	err := a.ack(p, []block{textBlock("view")}, &usage{}, func(event) {
		a.mu.Lock()
		_, ok := a.writing["p\x00view"]
		a.mu.Unlock()
		held = append(held, ok)
	})
	if err != nil || !slices.Equal(held, []bool{true, true, false}) {
		t.Fatalf("held %v, err %v", held, err)
	}
}

// A subagent's thinking is logged as a step before what it then wrote, as
// its block gives it or, without, as it streamed, and is left out of what
// Opt reads of it.
func TestSubagentThinking(t *testing.T) {
	t.Parallel()
	c, _ := fakeChat(t, t.TempDir(), 100)
	a, _ := fakeAgent(t, c)
	a.report = func(string) {}
	for _, tc := range []struct{ name, task, want string }{
		{"Thinker", "stream-reply", "hmm"},
		{"Streamer", "stream-think-bare", "first, then"}, // only as it streamed
	} {
		name, want := tc.name, tc.want
		a.Spawn(name, tc.task, "", "", 0, nil)
		var steps []step
		waitFor(t, "its reply logged", func() bool {
			steps, _, _ = a.steps(name)
			return slices.ContainsFunc(steps, func(s step) bool { return s.Kind == "agent" })
		})
		i := slices.IndexFunc(steps, func(s step) bool { return s.Kind == "thinking" })
		if i < 0 || steps[i].Text != want || steps[i+1].Kind != "agent" {
			t.Fatalf("%s steps: %+v", name, steps)
		}
		if z := agentPlain(c.dir, name); strings.Contains(z, want) || !strings.Contains(z, "Hello world") {
			t.Fatalf("%s zoom: %q", name, z)
		}
	}
}

// After a compaction, a subagent is told where its own steps before it are:
// its chat, by zoom on its own name; the user's own subagent too, which has
// no task to be anchored to.
func TestAnchoredSelfZoom(t *testing.T) {
	text := func(bs []block) string {
		var s strings.Builder
		for _, b := range bs {
			s.WriteString(b.Text)
		}
		return s.String()
	}
	msg := []block{textBlock("Opt's message:\nnext")}
	on, off := &Agent{mems: new(agentMems)}, &Agent{}
	for _, c := range []struct {
		a          *Agent
		task, want string
		not        string
	}{
		{on, "dig", `Your context was compacted. Above, the chat's view as it is now. Your own steps before the compaction are in zoom("Lead"), and zoom("Lead:id", 1) gives one of them whole. You are still subagent [Lead], and your task was:` + "\ndig\n\nOpt's message:\nnext", ""},
		{off, "dig", `Your own steps before the compaction are in zoom("Lead"). You are still subagent [Lead]`, `"Lead:id"`},
		{on, "", `Your context was compacted. Your own steps before the compaction are in zoom("Lead"), and zoom("Lead:id", 1) gives one of them whole.` + "\n\nOpt's message:\nnext", "<chat>"},
		{off, "", `Your context was compacted. Your own steps before the compaction are in zoom("Lead").` + "\n\nOpt's message:\nnext", "<chat>"},
	} {
		got := text(c.a.anchored([]string{"0+1|user, a line"}, "Lead", c.task, msg))
		if !strings.Contains(got, c.want) || c.not != "" && strings.Contains(got, c.not) {
			t.Errorf("task %q, memory %v:\n%s", c.task, c.a.mems != nil, got)
		}
	}
}
