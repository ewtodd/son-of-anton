```
███████╗  ██████╗  ███╗   ██╗      ██████╗  ███████╗
██╔════╝ ██╔═══██╗ ████╗  ██║     ██╔═══██╗ ██╔════╝
███████╗ ██║   ██║ ██╔██╗ ██║     ██║   ██║ █████╗
╚════██║ ██║   ██║ ██║╚██╗██║     ██║   ██║ ██╔══╝
███████║ ╚██████╔╝ ██║ ╚████║     ╚██████╔╝ ██║
╚══════╝  ╚═════╝  ╚═╝  ╚═══╝      ╚═════╝  ╚═╝
 █████╗   ███╗   ██╗ ████████╗  ██████╗  ███╗   ██╗
██╔══██╗  ████╗  ██║ ╚══██╔══╝ ██╔═══██╗ ████╗  ██║
███████║  ██╔██╗ ██║    ██║    ██║   ██║ ██╔██╗ ██║
██╔══██║  ██║╚██╗██║    ██║    ██║   ██║ ██║╚██╗██║
██║  ██║  ██║ ╚████║    ██║    ╚██████╔╝ ██║ ╚████║
╚═╝  ╚═╝  ╚═╝  ╚═══╝    ╚═╝     ╚═════╝  ╚═╝  ╚═══╝
```

An always-on agent you talk to from a terminal or from Signal.

One daemon per account, `soa-d`, written in Go, holds the sessions, runs the
agent loop and its tools, serves Signal and runs scheduled jobs. The terminal
UI and the `son-of-anton` command are its clients. It speaks to one
OpenAI-compatible endpoint (here, [maitred](https://github.com/ewtodd/maitred)
in front of local models). Linux and Nix only.

## Status

Everything runs on soa-d. There is no Python left; the physics mode is being rebuilt in Go.
Versions are dates: `son-of-anton --version` prints the day the build's
commit was made, as `YY.MM.DD`.

## The command

```
son-of-anton                    the terminal UI (-c continues here, -r ID|latest resumes)
son-of-anton "a question"       one answer, printed (also -q, --query-file FILE|-)
son-of-anton -z "a task"        a delegated one-shot: lean prompt, no memory
son-of-anton status             which daemon serves this home, Signal, cron, models
son-of-anton sessions ...       list, rename, delete, report, import (Claude Code, Codex, opencode)
son-of-anton view NAME [ID]     watch an instance's sessions read-only (see NixOS: viewerGroup)
```

`sessions report ID` (and `view NAME report ID`) renders a session as a PDF:
its requests and replies with their markdown, each tool call on one line with
the start of its output, and its subagents in place. `-o FILE` names the file
(`-` for standard output); the default is `./ID.pdf`. No model is involved; the
package carries the typst that lays it out.

`-m MODEL`, `--reasoning LEVEL` and `--yolo` apply to all three ways in. A
one-shot denies dangerous commands unless `--yolo`, since nobody is there to
approve them.

## The terminal UI

A port of [opencode](https://github.com/sst/opencode)'s session layout: the
transcript, a sidebar on wide screens (`ctrl+b`), the prompt below.

- `ctrl+p` opens the command palette, `ctrl+g` your editor, `shift+tab`
  cycles the permission mode (default, ask, lockdown, yolo), `ctrl+x ↓` opens
  the newest subagent (`←`/`→` between them, `↑` back), `ctrl+t` expands or
  folds the newest tool row.
- `/model`, `/reasoning`, `/resume` and `/cancel` open pickers; `/new`,
  `/compact`, `/commit`, `/stop`, `/sendnow`, `/sendall`, `/status`.
  `!cmd` runs a shell command without a model turn. The `/model` picker lists
  only the models the gateway is serving, and picking one opens its reasoning
  picker right after (`/reasoning` still works on its own; a session whose
  model is down is told `<model> is not being served; pick another model`,
  in a chat as a message, once per outage; a chat that falls back to this
  instance's model is told `<model> is not being served; asking son-of-anton`
  instead). Naming an unloaded model with
  `/model <name>` still works. A tool row folds to one line; click it (or
  `ctrl+t`) to see its output. Clicking a code block opens the whole command in
  a card: arrows scroll it, `enter` or `c` copies it all. The sidebar keeps the
  session's todo checklist.
- A message typed during a turn queues in the daemon, survives a restart and
  goes in as soon as the running tools end, or when the model answers with no
  more tool calls. `/sendnow` sends it sooner, cutting off a reply in progress
  but still letting a running tool finish; so does `ctrl+enter` on a terminal
  with the [kitty keyboard protocol](https://sw.kovidgoyal.net/kitty/keyboard-protocol/).
- Under a routed model (maitred's `auto`), the meta row and the context bar
  show the model that answered and its window.

## Tools

Wherever Claude Code has a counterpart, the agent's builtin tools take its
names, parameters and behaviour, the shape most models are trained on:
`Bash` (with `BashOutput` and `KillShell` for commands left running in the
background), `Read`, `Write`, `Edit`, `Glob`, `Grep`, `TodoWrite`,
`AskUserQuestion`, `WebSearch`, `WebFetch` and `Task`. `Write` and `Edit` need
a `Read` of the file earlier in the session, and refuse a file that changed on
disk since. `WebFetch` returns the page itself, with the prompt beside it;
no model condenses it. soa's own tools keep their own shape: `memory`,
`session_search`, `cronjob`, `reminder`, `relay`, `execute_code` and the MCP
trio (`tool_search`, `tool_describe`, `tool_call`). With `[images] model`
set, `generate_image` makes and changes pictures through the provider's
images API (`/v1/images/generations` and `/v1/images/edits`): in a chat they
arrive as attachments, elsewhere as PNG files under the home's
`cache/images/`. In a Signal chat, `/image [WIDTHxHEIGHT] <prompt>` sends the
prompt to the same API as typed, with no model in between; pictures sent with
it are the ones it changes. Sessions from before the
change keep their tool rows under the old names (`terminal`, `read_file`, …)
in the terminal UI and in reports, and a model that calls an old name is told
which tool replaced it.

## Signal

Each instance answers its own Signal groups (all can share one signal-cli
number). The chat's agent is **fiona**, the front desk: she answers, looks
things up, reads images and keeps her own notes and memory, and hands real
work (code, files, commands) to an **agent**, a terminal session in the
directory you name, through her `relay` tool. Agents keep
`[relay] agent_hours` (`relay.worker_hours` is still read as its old name);
their approvals and questions come to the chat as `/approve <id>` and
`/deny <id>`, and their results are posted straight to the chat as messages
headed `[agent <title> (<id>) finished]` (or plainly, when the chat is in
agents mode talking to that agent), with no chat model in between. An agent
is just a session with no terminal attached: `/resume` in the terminal UI, or
`son-of-anton -r`, takes one over; `son-of-anton -r ID --view` only watches
it, and leaves it to fiona. Ask fiona for a report of an agent and she sends
its PDF to the chat.

`/agents` puts fiona aside and the chat's messages go straight to the agent
bound to it; `/agents list` shows the agents it can drive, `/agents use
<number|id|title>` selects one, `/agents new <directory>` starts one there,
and `/agents status`, `/agents stop` and `/agents detach` manage it. `/fiona`
goes back to fiona. `/status`, `/model`, `/stop`, `/sendnow` and `/sendall`
act on the bound agent in agents mode. The mode is kept per chat and survives
a restart. In agents mode no @mention is needed: plain messages go to the
agent even in a group with `require_mention = true`. `/chat <message>` sends
one message to fiona through the regular chat path without leaving agents
mode; it follows the mention rule, so a tagged `/chat` (or any `/chat` where
mention is not required) is answered by fiona, while an untagged one in a
`require_mention` group is not answered and, with `read_unmentioned`, is
recorded in her history for later context.

`/web` replies with the instance's read-only web view address and a one-use
code, good for 10 minutes. Signing in with the code (the page asks for it)
shows the sessions the chat may see, live: on a single-user instance every
session, on a shared one only that chat's agents and their subagents. The
page cannot send, approve or answer anything. It is served on `[webui]
listen` by the daemon itself and shown as `[webui] url`; in the deployed fleet
`url` is `https://soa.ethanwtodd.com/<instance>/`.

On a single-user instance it works the other way too: fiona can see your
terminal sessions and continue one from the chat, in place. If a terminal still
has it open, that terminal closes and prints how to take the session back.
`/handoff` gives the session to Signal from the terminal and leaves the
terminal open watching: Signal gets its approvals, questions and results (so
fiona texts you when it needs you), and Signal messages go to it. `/pickup`
(or `/resume`, or `son-of-anton -r`) takes it back and lets the chat go of it.
Quitting the terminal UI during a turn asks whether to stop the turn or leave
it running.

In a group, `[platforms.signal] require_mention = true` has fiona answer only
when she is tagged. Add `read_unmentioned = true` and she still reads every
other message from an allowed member into the chat's conversation, without
answering it, so a tagged question can build on what was said before. When
the chat goes quiet (`prefill_after`, 10 s) and the model that last answered
declares `prefill_only` (eklow does), its server prefills the conversation
then, so the tagged reply does not wait on it.

With `[gateway] group_sessions_per_user = false` a group shares one
conversation: each message reaches fiona with its sender's name, and her turn
ends with a line naming whom to answer (`[Reply to Alice.]`), which the chat
never sees. An agent started or fed from there works for whoever sent to it
last: its result messages say `finished, for Alice`, and its approvals and
questions start `Agent <title> (for Alice):`.

fiona runs on `gateway.model` (here maitred's `fiona` route: whatever eklow
serves) and falls back to `model.default` when it is down. Each message tells
her which model answered the last one. In a chat: `/new`, `/stop`, `/status`,
`/model [name|default]`, `/sendnow`, `/sendall`, `/approve`, `/deny`, `/fiona`,
`/agents`, `/chat`, `/web`. When her
model is not being served, the chat is told once per outage —
`<model> is not being served; asking son-of-anton` where she falls back to
`model.default`, `<model> is not being served; pick another model` where she
does not. A chat starts a fresh conversation with the first message after 4am
(`[gateway] daily_reset`, `daily_reset_hour`), keeping its `/model`;
`/new` does it any time. Subagents a session
delegates work to run on the parent's model, or `[delegation] model` when you
set one; a `Task` call may pin `model` for that call.

With `[checker]`, a reply from one of its `models` is read by a small judge
(a laya-style `/v1/systemone` endpoint) before it reaches the chat: one that
claims an action no tool call made, answers a question about a job, file or
agent without checking it, or answers an earlier topic goes back to the model
with a note, at most `max_retries` (2) times. Neither the draft nor the note is
kept. A checker that is down lets the reply through. With `log_only = true` it
sends nothing back and only logs what it would have, and with `record = true`
every check goes to `checker/checks.jsonl` in the home, to label and refit on.

## Memory

TOML under `~/.son-of-anton/memories/`, addressed by id:

- **Rules** (`rules.toml`): standing instructions in the system prompt,
  frozen for a session. Every change needs your approval; a full store
  refuses rather than evicts.
- **Facts**: knowledge recalled when its topic comes up, never in the
  system prompt.

The terminal never sees the chat's memory (`scope = "gateway"`), and
`session_search` never finds a chat from the terminal. With `memory.rag`,
recall and `session_search` also match by meaning, and with
`memory.rag.rerank_model` a reranker orders what both find.

## Scheduled jobs

The agent schedules with its `cronjob` tool; with `[daemon] cron = true` the
daemon runs the jobs and delivers to the chat that asked. A job set up in a
chat runs with the chat's limits wherever it delivers, and a chat cannot change
a job set up outside one or run it with extra instructions. A chat's reminders
are its `reminder` tool's: at their time the text itself is sent ("⏰ Reminder:
…"), with no model run.

## Physics

The physics mode is being rebuilt in Go (daemon/phases/11b); `son-of-anton
problem` says so and exits 2. The interpreter it will run model-written code
under is kept: `nix build .#physics-runtime`.

## NixOS

```nix
services.son-of-anton.instances.work = {
  enable = true;
  user = "e-work";
  son-of-antonHome = "/home/e-work/.son-of-anton";
  environmentFiles = [ config.age.secrets.son-of-anton-work-env.path ];
};
```

Each instance is a `soa-d serve` unit. `settings` is merged into `config.toml`
three ways (dropping a key from Nix removes it, runtime writes survive), and a
rebuild that changes the settings restarts the unit. `memoryRules` or
`memoryRulesFile` seed `rules.toml` the same way. An instance for a group with
other people gets its own service account (`createUser = true`); on a
person's own account (`managedAccount`) the unit drops its filesystem sandbox,
since it is that person's terminal agent too. Nothing soa-d runs can gain
privileges: no sudo, on any instance.

`viewerGroup` lets the members of a group watch an instance's sessions without
being able to touch them, or reading its home:

```nix
services.son-of-anton.instances.ricky.viewerGroup = "soa-viewers";
users.users.e-play.extraGroups = [ "soa-viewers" ];
```

```
son-of-anton view ricky                 the agents (--all: every kind but chats)
son-of-anton view ricky ID              one session in the terminal UI, read-only and live
son-of-anton view ricky show ID         its transcript, printed (pipe it anywhere)
son-of-anton view ricky report ID       the same as a PDF (-o FILE)
```

The daemon then also listens on `/run/son-of-anton-<name>/view.sock` (0660,
the viewer group), in a directory tmpfiles makes owner-writable and setgid with
that group (2750), so the socket is born with the group and the service user
is never a member of it (otherwise its agent could watch every instance that
shares the group). The socket's permissions are the authorization: the daemon
refuses everything on it but listing, reading and following sessions
(`hello`, `session.list`, `session.history`, `session.children`,
`session.attach` as a viewer, `session.detach`, `model.list`, `physics.list`,
`physics.watch`). A viewer is never a session's driver, so
an agent it watches still reports to fiona, asks her for approvals and keeps
its hours. Chats are not visible, as on the owner's socket. Default `null`: no
view socket. The group is created if nothing else defines it, and must not be
the instance's own `group`, whose members can already read and write the home.

## Development

```bash
cd daemon && go test ./...    # the gates are in daemon/AGENTS.md
nix flake check               # packages and modules
```

## Provenance

Son of Anton began as a hard fork of
[Nous Research's hermes-agent](https://github.com/NousResearch/hermes-agent)
v0.20.5, and its physics mode began as a port of
[huggingface/physics-intern](https://github.com/huggingface/physics-intern).
The Python is gone, the physics mode included: soa-d and its terminal UI are a
new implementation in Go, written against a spec with the Python as the
behavioural reference, not a line-by-line port. Since November 2026 none of
hermes-agent's code or text remains: the prompts, tool descriptions,
messages, command-safety rules, skins and Nix packaging were rewritten from
what they have to do. Only names were kept (options, config keys,
environment variables), so existing setups keep working.

Two things are still borrowed. The terminal UI's layout is a port of
[opencode](https://github.com/sst/opencode)'s session view, and some of its
code follows opencode's closely (the palette, the subagent footer, small
formatters); that stays. No code of physics-intern remains. The daemon design and
permission modes come from the archived
[temple](https://github.com/ewtodd/temple) harness.

The builtin tools' names and parameters are Claude Code's (since November
2026), so that models trained on them call them as they expect; their
descriptions are soa's own, written from what each tool does.

## AI Full Disclosure

This software is developed with strong assistance from AI, with humans leading
the ideas, testing, and debugging. This project is not my day job, so it is
developed with as little actual coding from me as possible. If you are not
happy with AI-developed code, this software is not for you. (This statement
inspired by that of [antirez/ds4](https://github.com/antirez/ds4).)

## License

[0BSD](LICENSE), © 2026 Ethan Todd. The parts of the terminal UI that follow
opencode stay under opencode's MIT license; LICENSE has its notice.
hermes-agent is the work of Nous Research, physics-intern of HuggingFace and
opencode of SST.
