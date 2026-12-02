# opt-chat

One chat with Claude that never ends, after Taelin's
[UniiChat recipe](https://gist.github.com/VictorTaelin/91837951a5ce5b38f341ec1ba1df6449).
Every message goes into an append-only log, and a cheap model folds the log
into a binary tree of one-line summaries. Each turn starts fresh from a
fixed-size view of the whole chat (recent messages one line each, older ones
coarser) and zooms into any line, down to the message itself, when it needs
more.

Claude Code is the tool loop, so every turn, subagent and summary is a
`claude -p` call on your Claude subscription. opt-chat owns the memory (the
log, the tree, the view and the `zoom`, `date`, `search`, `spawn`, `fork` and
`tell` tools it serves to those calls over MCP) and a local web page you chat in,
which works much like Claude Code in a terminal. The assistant is called
Opt.

[![opt-chat at work, a video on YouTube](https://img.youtube.com/vi/1qmN6YzLnUw/maxresdefault.jpg)](https://www.youtube.com/watch?v=1qmN6YzLnUw)

## Run

You need Go 1.27 and a logged-in `claude` CLI.

```sh
go build -o opt-chat .
./opt-chat                        # chat in ~/.opt-chat, tools run in a temp folder
./opt-chat -dir ~/chats/work -cwd ~/dev
./opt-chat -import ~/.claude      # import your past chats, then chat
```

`./opt-chat` prints the page's address and opens it in your browser. Ctrl-C
in the terminal quits and stops every call underway; `-repl` chats in the
terminal instead. Put your own instructions in `<dir>/AGENTS.md` (who you
are, how you like work done). They follow the system prompt, read again
when the file changes, so edit it rarely: every change starts the prompt
cache over.

## What the page does

- It keeps Claude Code's keys. Enter sends, Esc stops the turn, Shift+Tab
  cycles the permission mode, Alt+P picks the model, ⌘F finds in the whole
  chat, `/` lists your skills, `@` completes paths, and `?` lists the rest.
- A message typed while Opt works is queued and reaches Opt between its
  tool calls, or starts the next turn.
- You attach files by dropping, pasting or typing a path. Images and PDFs go
  to the model as they are, text files inline, anything else as a path.
- Alt+K records a voice message, transcribed by Whisper on Groq when
  `GROQ_API_KEY` is set. It plays in the chat; Opt reads its words.
- Your skills, plugins and claude.ai connectors come from Claude Code, never
  your hooks, CLAUDE.md or memory; MCP servers from Opt's own
  `<dir>/mcp.json`, at first a copy of yours. `/skills`, `/mcp` and
  `/plugins` switch them for Opt, or keep a server for its subagents.
- Subagents run in the background, in a rail beside the chat that stops
  and clears each. One that a quit, a crash or a reload cut off mid-task
  goes on by itself at the next start; one you stopped, when Opt tells it.
  Alt+N makes one of your own, as `claude` in a folder you pick, with its
  model, effort and autocompact, and no view of the chat. Opt can let
  one start helpers of its own, whose reports go to it. `fork` copies
  one, context and all, into a new one, and leaves the first as it was.
- `/reload` (or `kill -USR1`) rebuilds opt-chat from its source and, once
  the chat is idle, restarts it in place: same terminal, port and page.
- `-import` brings in past chats from Claude Code, Codex, or a Claude or
  ChatGPT export.
- The bar shows how big the memory is, the last turn's tokens and your
  plan's usage limits.
- `/notifications` sets a sound and a desktop notification for each kind of
  event, down to a subagent's own subagents; the page installs as an app.
- The page listens on 127.0.0.1 only, behind a secret key.

## Flags

| flag | default | |
|---|---|---|
| `-dir` | `~/.opt-chat` | where the chat lives |
| `-cwd` | `$TMPDIR/opt-chat` | where Opt's tools run |
| `-model`, `-effort` | `fable`, `high` | model and effort for turns |
| `-agent-model`, `-agent-effort` | `opus`, `high` | for subagents |
| `-agent-compact-max` | `400000` | compact a subagent's context past this, between two steps; `0`: never |
| `-compact-model`, `-compact-effort`, `-compact-bare` | `sonnet`, `medium`, on | for summaries (the recipe's: `haiku`); bare: on another model than the turns', no tools, so Claude Code's tool reminders stay out |
| `-permission-mode` | `auto` | `manual`, `acceptEdits` or `auto` |
| `-tools` | `Bash,Read,Edit,Write,WebSearch,WebFetch` | Claude Code tools |
| `-claude-config` | on | your skills, plugins, MCP servers and settings |
| `-claude-md`, `-wake` | on | the CLAUDE.md files of the folders Opt works in; wake-ups |
| `-resume-at-reset` | on | at the plan's usage-limit reset, start a turn and resume the subagents it stopped (`-reset-grace`, 90s); plan limits only, not spend, credit or 429 errors |
| `-auto-resume` | on | resume a cut-off turn and subagents at start |
| `-import` | | import past chats first; see `-import-since`, `-import-tools`, `-import-skip` in the guide |
| `-addr` | last run's port | `127.0.0.1:port` |
| `-open`, `-sounds` | on | open the page in the browser; play what happens from [peon-ping](https://github.com/PeonPing/peon-ping)'s sound pack |
| `-recall` | `8` | raw messages sharing your message's rare words, given to each turn |
| `-repl` | off | chat in the terminal |

## Files

The chat lives in `-dir`: append-only logs of the messages and the summary
tree, the view, attachments, and each subagent's log and what resuming it
takes (the [guide](docs/2026-10-12-guide.md#files) lists them). Back it up, and
never edit the logs: they're the chat's history.

## More

- [Guide](docs/2026-10-12-guide.md): every key, imports, attachments, your
  Claude Code setup, subagents, and who can reach the page.
- [Design notes](docs/2026-10-12-design.md): where opt-chat departs from the
  recipe and why, with what was measured.
- [CLAUDE.md](CLAUDE.md): notes for working on the code, and how to test
  it: the tests run against a fake `claude`, never the real one.

## License

[MIT](LICENSE). The libraries in `web/vendor` keep their own licenses
([web/vendor/LICENSES](web/vendor/LICENSES)).
