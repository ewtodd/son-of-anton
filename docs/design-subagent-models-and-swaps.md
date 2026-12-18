# Subagent models, on-demand swaps, and prefix persistence

Design note, 2026-12-18. Three threads that came up together because they touch the same
seams: which model a subagent runs on, maitred loading a model on request, and unholy's
prefix snapshots. Nothing here is implemented; this records what was verified, what was
decided, and what is still open.

Repos: `son-of-anton` (this one), `ewtodd/maitred`, `ewtodd/unholy`, and `/etc/nixos`.

---

## 1. Subagents on a smaller model without being told

**The ask.** Running a session on a strong, slow model, the owner should not have to say
"use a small model for subagents." The harness should just do it.

### What already exists

Half the feature is already in. `[delegation] model` (`internal/config/config.go:139`)
reroutes every *unpinned* child to one model, with no instruction from the session. The
resolution is in `makeChild` (`internal/server/task.go:229`):

```go
model := strings.TrimSpace(req.Model)                        // 1. the call's pin
if model == "" {
    model = strings.TrimSpace(s.cfg.Delegation.Model)        // 2. the instance's pick
}
if model == "" {
    model = rec.Model                                        // 3. inherit the parent
}
```

A child whose model differs from the parent's also gets its reasoning effort recomputed
from the new model's endpoint (`task.go:241`), so a downgrade already carries the right
effort. `Config.Endpoint` clamps effort to the route's `reasoning_efforts`.

### The three gaps

1. **A pin bypasses the policy.** `req.Model` wins over `delegation.model`, and the Task
   schema actively invites it — `internal/subagent/subagent.go:157` describes `model` as
   "pinned for this task". There is no ceiling today.
2. **The parent is never told a ceiling exists.** It cannot choose well, so it either
   omits the field or pins what it is already on.
3. **`delegation.model` is one fixed model**, applied unconditionally — even when the
   parent is already small, and with no way to offer a choice.

### Design (decided)

Add an allow list plus strength-aware selection.

- **Config.** `[delegation] models = [...]`: the models a subagent may run on. Empty means
  no ceiling (today's behaviour). The existing `[delegation] model` stays as an explicit
  override. No Nix option is needed — `settings` is a freeform attrset merged key by key
  (`nix/options.nix` `settingsType`, rendered by `nix/state.nix`), and no `delegation` key
  appears in `nix/` today.
- **Selection, when a call pins none:** candidates = the allow list (or every route when it
  is unset), *intersected with the models serving now*; then pick the strongest candidate
  whose `tier` is strictly below the parent's. If nothing is weaker, inherit the parent.
- **A pin outside the allow list:** downgrade to that pick **and say so in the tool result**
  (decided — not a silent clamp, and not a failed call). The parent otherwise believes it
  pinned X and got Y, which is bad for a harness that reports what it did.
- **The Task schema** lists the allowed names in the `model` property's description, so the
  parent can choose inside the ceiling. Safe with respect to prompt caching: config is read
  once at start (`internal/server/server.go:199`, no reload or SIGHUP anywhere), so the
  schema is fixed for the daemon's life and never changes mid-conversation. It must come
  from config, *not* from the live `/models` catalog, which moves.

### The constraint that matters most

**A subagent may only ever run on a model that is already serving. Never one that needs a
swap.**

This is what makes the feature safe, and it is the one thing worth carrying forward from
thread 2. Two reasons:

- Modes on `son-of-anton` exclude each other — the host "serves one `llm-mode` at a time"
  (`/etc/nixos/README.md:48`). Evicting the parent's mode to serve a child would destroy
  the parent mid-session.
- Once auto-swap exists, *naming* a model becomes a global side effect. Subagents name
  models casually and in parallel; a `Task` call must not be able to reconfigure the GPU
  box. Cheap to honour now, expensive to retrofit.

The good news is that a safe target already exists and needs no swap: fiona's eklow
(Arc A770M) is described in `/etc/nixos/README.md:155` as "maitred's lowest tier, so 'auto'
lands there when son-of-anton is off or full" — a different host, so no contention with
son-of-anton's GPUs.

### Tier source (decided)

Publish `tier` in `/v1/models`. maitred already computes it and already exposes it under
`/status` (`src/proxy.rs:373`), but `model_entry()` (`src/proxy.rs:210`) does **not** — it
publishes id, name, context length, efforts, aliases, status and any `extra` fields, and
nothing about strength. Publishing it is a few lines.

soa-d ignores all of it today: `provider.ModelInfo` (`internal/provider/provider.go:588`)
parses only `id`, the context-length keys, `reasoning_efforts` and `status`. Reading `tier`
is a small addition there.

The alternative — an `extra` field carrying the flag, merged by
`for (k, v) in &m.extra` — needs no Rust at all, but hand-duplicating tier into `extra`
invites drift between the two. Generating it is better.

### Tests

The delegation path has **no test coverage at all**: nothing in the tree references
`delegation`, `Delegation`, `makeChild` or its `no such model` error. `internal/server/
task_server_test.go` covers the Task tool's behaviour but never a model pin. So the first
tests written here establish the baseline, and need two configured routes plus the fakellm
harness.

### Docs to touch

`README.md:147`, `daemon/SPEC.md:399`, and the note in `daemon/phases/04a-subagents.md`.
Model ids recur across config (gateway/cron/delegation/physics/auxiliary), so a rename or
new key wants a grep over every bare reference.

---

## 2. maitred: load a model on request

**The idea.** A client asks for a model that is not served — resuming a session pinned to
`hy4-flash` while the box runs `qwen4`. If nothing is using the loaded mode, maitred could
swap instead of returning "ask the admin to switch".

### The machinery already exists

This is much smaller than "build a model loader":

- **`llm-mode@MODE.service`** is a oneshot unit that stops the other mode's units, starts
  this one's with `--no-block`, and records the choice for the next boot
  (`/etc/nixos/modules/services/llm-mode/default.nix`). Switching is one `systemctl start`.
- **Privilege is already delegated.** `services.llmMode.managers` grants polkit
  `org.freedesktop.systemd1.manage-units` for `llm-mode@*.service` without sudo. On
  son-of-anton that is `managers = [ "son-of-anton" ]`.
- **Load times are already quantified** in the same module: unholy ~1-2 min,
  radiance/gufo ~2-5 min, eklow ~15-30 s — exactly the numbers a "is a swap worth it"
  decision needs.
- maitred already holds most decision inputs: `in_flight` per upstream, per-upstream `slots`
  and probe results, per-model `tier` and `context_length`, and a conversation-cache map.
  It even collects classifier training data — `decision_log` with `log_prompts`, commented
  "examples for a classifier" — beside the router's own admission that "There is no
  classifier yet to say that a weaker model will do."

### The seam

`status.rs::explain()` is precisely the code that produces today's "ask the admin to switch
son-of-anton to {mode}" with `retry_after` 60/120. The feature is: before `explain()` gives
up, ask whether the wanted mode is loadable and the loaded mode is idle — and if so trigger
the unit instead of erroring.

This bends a documented invariant. maitred's README: *"It is not a fallback: a request that
names a model still gets that model or the not-loaded error."* Swapping preserves "you get
that model" but adds "eventually, if it is safe".

### The one real gap

**maitred runs on mu; the GPUs are on son-of-anton** (`/etc/nixos/hosts/mu/
configuration.nix:43`). polkit's `managers` is host-local, so it does not reach across
machines. The cheap path is an ssh key from mu to the account already in `managers`, which
needs no nix change; a small agent on son-of-anton is the cleaner but bigger version.

### The safety check has a hole

For "is nobody using qwen4" there are two signals and only one works:

- `in_flight` per upstream covers all traffic maitred relays. Good, but only traffic
  *through* maitred — direct upstream calls are invisible.
- The conversation-cache map is recorded at `src/router.rs:437` as
  `activity.record(route.id, ...)`, i.e. **routed ids only**. An explicitly named model is
  never recorded.

So maitred cannot see a session that asked for a model and is now idle between tool calls.
`in_flight` reads 0 and the mode looks unused. Extending the cache map to explicit requests
is the first thing to fix.

### Two side effects to decide

- **A swap rewrites the boot default.** The switch script writes the mode to the state file
  unconditionally and `llm-mode-boot` reads it at startup, so an auto-swap silently changes
  what the box comes up as after a reboot. Probably wants a switch-without-persisting mode.
- **Hold open, or hand back `Retry-After`?** soa-d's client uses a 10-minute *idle* timeout
  (`internal/provider/provider.go:179`), and a load emits no bytes. unholy and radiance/gufo
  both fit, with no margin, and a non-streaming request emits nothing until done. The
  `Retry-After` path already exists and clients handle it, so swap-then-retry is the safer
  shape.

Telling the user fits naturally there: the message becomes "son-of-anton was serving the
Qwen models; switched it to hy4 for you — try again shortly", composed the way `explain()`
already composes hints, with `x-maitred-model` and soa-d's ModelNote confirming what
actually served afterwards.

### Cache cost: not a regression

Verified in thread 3 below — a mode switch *already* wipes unholy's prefix snapshots, so
auto-swap does not make the cache situation worse than the manual switch done today.

---

## 3. unholy: prefix snapshots do not survive a restart

**The premise that prompted this check:** a resumed `hy4-flash` session should find its
prefix on disk. **It does not.**

### What is true

hy4 is well configured for the disk tier — `diskSnapshots = 256`, `snapshotDir =
/work/unholy-snapshots` on the SATA RAID, `prefixSnapshots = 64` in RAM
(`/etc/nixos/hosts/son-of-anton/configuration.nix:51`). The "unholy has no disk tier for its
snapshots yet" comment nearby is about **nemochonk**, not hy4.

But the tier is an **in-run RAM spill, not persistence**:

- `Engine::init_disk()` (`src/engine/engine.cpp:1022`) opens
  `<snapshot_dir>/snapshots.bin` with `O_RDWR | O_CREAT | O_TRUNC`, preallocates it, and
  pushes every slot onto `free_disk_` — an empty tier, every start. There is no
  load-at-start path.
- The header comment says it outright: *"Disk entries do not outlive the engine (their pages
  live in VRAM)."*
- Its stated purpose is memory pressure, not durability: "when fewer than a couple are free
  in RAM, the least recently used cached one is written to a slot of a preallocated file and
  its RAM slot freed."

So nothing survives a mode switch, a redeploy, or a crash. A resumed session re-prefills.

### Why it is still worth doing

Independent of swapping: it would make **every** restart cheap to resume — `llm-mode`
switches, nix redeploys, crashes. unholy already carries cross-start state (the
`--routing-log` feeds "half of the next start's placement of hot experts on the cards"), so
this is an established pattern in the engine, not a new idea.

### Plan

The write/read machinery exists (O_DIRECT file, single I/O thread, slot save/restore,
`save_wait_ms`). What is missing:

1. **Stop truncating.** Reuse an existing `snapshots.bin` instead of `O_TRUNC`.
2. **A validity key.** Name or header the file by model, quantisation and the flags that
   change the KV layout, so a stale or incompatible file is ignored rather than trusted.
   Without this a mismatched snapshot silently produces wrong output — and the engine's own
   guarantee is that disk snapshots give "outputs exactly as with RAM snapshots only".
3. **Load matching entries at start**, feeding the existing "deepest matching boundary"
   logic.

Risk to watch: the tier disables itself on any I/O error ("logs once and turns the tier
off"), which is the right failure mode and should be kept.

### Unverified

Radiance's `checkpoint-dir = /work/radiance-checkpoints/qwen4` (with `checkpoint-slots =
64`, a tmpfiles rule, service-user ownership and `RequiresMountsFor`) reads like a durable
checkpoint directory rather than a scratch file, so the mode being *evicted* in the resume
scenario may already persist. Radiance's source was not available locally; worth the same
check before building anything on that assumption.

---

## Ordering

1. **Subagent models** — small, mostly inside son-of-anton, needs only the few-line maitred
   change to publish `tier`. Unblocks the actual annoyance. Build it swap-agnostic so it
   survives thread 2.
2. **maitred auto-swap** — its own project: a remote control channel, drain and thrash
   policy, the explicit-request cache gap, and a notice path.
3. **unholy persistent snapshots** — independent of both; helps redeploys and crashes.

## Open questions

- Exact pick rule when tiers are unknown for some routes (a model with no tier should
  probably never be chosen as a subagent unless it is the only candidate).
- Whether `[delegation] models` should be an allow list or a deny list mirroring
  `[relay] hidden_models` — an allow list was asked for; a deny list names fewer entries
  when only a couple of models are expensive.
- Whether a resumed child (`task_id`) should be re-checked against the allow list. Today it
  is not: `spawnTask` only calls `makeChild` for a new child, so a resumed child keeps its
  stored model.
- Which modes may be auto-swapped at all, and whether fiona's or cron's traffic should be
  exempt from eviction.