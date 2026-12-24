# claude-mimir

A local router that lets [Claude Code](https://claude.com/claude-code) use both Anthropic's Claude and Cubbit's **Mimir** models in the same session.

Claude Code talks to a single `ANTHROPIC_BASE_URL`. `claude-mimir` puts a small local gateway (`it-router`, one Go binary, standard library only) at that URL. The gateway routes each request by its `model`:

```
Claude Code --> it-router :4000 --+--> cubbit/*        --> Mimir: /anthropic, passed through and repaired (MIMIR_API=anthropic, default)
                                  |                        or /v1 chat completions, translated (MIMIR_API=openai)
                                  +--> anything else  --> api.anthropic.com, byte for byte
```

The main model and each subagent can be on either side, so a session can mix Claude and Mimir: Mimir as the main model with Claude subagents, Claude as the main model with Mimir subagents, or anything in between. The Claude side is never touched. The Mimir side gets the handful of fixes and normalizations Claude Code needs.

## Why a gateway

Mimir has an Anthropic-compatible endpoint, but not everything Claude Code sends works there untouched. `mimir-slim` rejects Claude Code's mid-conversation `role: system` message (`System message must be at the beginning`), the gateway drops Claude-only and account fields and shapes reasoning effort per model, and it repairs stream defects seen in earlier probes. And a session can only have one base URL. Without a gateway you would have to choose between Claude and Mimir for the whole session. With it, one Claude Code session can use both: a session can run its main conversation and subagents on either provider, and every model gets every tool (read, edit, bash, …).

## Features

- **Per-request routing** by model name: `cubbit/*` to Mimir, everything else to Anthropic. Claude Code's server-side WebSearch is an exception: Mimir rejects the tool, so a `cubbit/*` request that declares it goes to Anthropic instead (logged with `web_search_for`).
- **Claude leg untouched:** same headers (including your subscription login), same body, response streamed back undecoded. Nothing is rewritten, retried or buffered.
- **Mimir leg shims** (details in [Notes on the upstream API](#notes-on-the-upstream-api)):
  - credential swap: your Claude login never reaches Mimir;
  - mid-conversation system messages folded into user turns (`mimir-slim` rejects them untouched);
  - Claude-only and account fields dropped; thinking and effort shaped per model;
  - stream repairs for defects seen in earlier probes;
  - Claude Code's reasoning effort forwarded to `mimir`, `mimir-pro` and `mimir-duo`, or pinned per model;
  - earlier reasoning replayed to `mimir`, `mimir-pro` and `mimir-duo` (`openai` mode);
  - jev: `cubbit/mimir-jev` answers typed yes/no questions through Mimir `/systemone` (the last user message is the question, earlier turns the evidence) — reply is the jev JSON, verdict in the request log; uses `MIMIR_V1_URL`;
  - a local `count_tokens`;
  - error messages rewritten into the shapes Claude Code acts on.
- **Autoguard:** when the main model is a `cubbit/*` model, `claude-mimir` starts in `dontAsk` mode with a `PreToolUse` hook that checks tool calls with Mimir's SystemOne (see [Mimir as the main model](#mimir-as-the-main-model-without-prompts)).
- **Metadata-only request log** (`it-router.jsonl`): route, model, status, timings, message and tool counts, repairs applied. Never prompt text or credentials.
- **Fail-fast config:** it refuses to start without the key or the endpoint, rather than failing on the first request.

## Quick start

Requires Go (to build) and Claude Code. The deploy scripts target macOS (launchd); on Linux, run `it-router` directly or under systemd.

```sh
git clone https://github.com/didimelli/claude-mimir && cd claude-mimir

# 1. Configuration: the key and the endpoints (anthropic mode is the default)
mkdir -p ~/.config/it-gateway
cp .env.example ~/.config/it-gateway/env && chmod 600 ~/.config/it-gateway/env
$EDITOR ~/.config/it-gateway/env          # set MIMIR_API_KEY and the Mimir URLs

# 2. Build and install it-router, autoguard and run.sh into ~/.config/it-gateway/
deploy/deploy.sh --dry-run && deploy/deploy.sh

# 3. Keep it running with launchd
sed "s|@HOME@|$HOME|g" deploy/io.cubbit.it-router.plist.template > ~/Library/LaunchAgents/io.cubbit.it-router.plist
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/io.cubbit.it-router.plist
curl -s http://127.0.0.1:4000/router/health   # {"anthropic":"…","mimir":"direct (…)","router":"ok"}

# 4. The launcher
cp deploy/claude-mimir ~/.local/bin/ && chmod +x ~/.local/bin/claude-mimir

# 5. Optional: the Mimir subagents
cp agents/mimir*.md ~/.claude/agents/
```

## Usage

**1. Start Claude Code with `claude-mimir` instead of `claude`.** It is `claude` with `ANTHROPIC_BASE_URL` pointed at the gateway, and it accepts the same arguments (`claude-mimir -c`, `claude-mimir -p "…"`, …). By default the main model is `cubbit/mimir-duo` in `dontAsk` mode, with autoguard checking each action (see [Mimir as the main model](#mimir-as-the-main-model-without-prompts)). Any `--model` or `--permission-mode` you pass wins: `claude-mimir --model claude-opus-5-5 --permission-mode auto` is a Claude session with Mimir subagents and Anthropic's auto mode. `CLAUDE_MIMIR_MODEL` changes the default model. Plain `claude` keeps going straight to Anthropic, so only `claude-mimir` sessions depend on the gateway.

> Don't put `ANTHROPIC_BASE_URL` in the `env` block of `~/.claude/settings.json`. That block overrides the process environment, so it would route every session through the gateway.

**2. Mix Claude and Mimir in the session.** Routing is per request by model name, so the main model and each subagent can be on either side: Mimir main model with Claude subagents, Claude main model with Mimir subagents, or a mix of agents. A subagent runs on Mimir when its `model:` is a `cubbit/` model; a Claude model runs on Anthropic. The six in `agents/` cover the common Mimir cases:

| Agent | Model | Use it for |
|---|---|---|
| `mimir-duo` | `cubbit/mimir-duo` | hard reasoning, large-context analysis, substantial multi-step work (1M context); `mimir-pro` is its legacy alias (Amazon Ergo) |
| `mimir-pro` | `cubbit/mimir-pro` | legacy alias of `mimir-duo` (Amazon Ergo), still accepted for now |
| `mimir` | `cubbit/mimir` | routine delegated work: reading code, summarising, small edits (1M context) |
| `mimir-slim` | `cubbit/mimir-slim` | small, fast tasks: lookups, short summaries, quick checks (262k context); same upstream model as `mimir-small` (Qwen) |
| `mimir-small` | `cubbit/mimir-small` | the same upstream model as `mimir-slim` (Qwen), under its own alias |
| `mimir-jev` | `cubbit/mimir-jev` | typed yes/no questions through Mimir SystemOne (needs `MIMIR_V1_URL`); the last user message is the question, earlier turns the evidence |

The windows are what Mimir's `/v1` reports (`max_model_len`); `/anthropic` rejects somewhat earlier (about 900k and 229k). Claude Code doesn't know these models, so on its own it assumes 200k and compacts a Mimir model there. `claude-mimir` sets `CLAUDE_CODE_MAX_CONTEXT_TOKENS=1048576`, which applies only to model IDs Claude Code doesn't recognise, so Mimir models get the full window and Claude models keep theirs. `mimir-slim` and `mimir-small` overflowing their smaller window is fine: the gateway turns Mimir's rejection into `prompt is too long`, and Claude Code compacts and retries.

A minimal agent definition, for writing your own (`~/.claude/agents/<name>.md`):

```markdown
---
name: mimir-duo
description: Delegate hard reasoning or large multi-step work to Cubbit's Mimir Duo model.
model: cubbit/mimir-duo
---

You are a subagent running on Mimir Duo, delegated a task by Claude Code. Work autonomously,
verify what you claim, and finish with a concise report.
```

Restart Claude Code once after adding agents, so a running session sees them.

**3. Delegate to subagents.** Ask for it in plain words ("use the mimir-pro agent to read the storage package and summarise how compaction works"), or let the main model pick an agent from its description. Every turn of the subagent (its reasoning and its tool calls) runs on the model it is configured with: `cubbit/*` on Mimir, Claude on Anthropic. Subagents can run in parallel and in the background like any other subagent. From the default Mimir main model, this is also how you hand work to a Claude subagent, by defining one with a Claude model.

**4. Check what ran where.** `tail -f ~/Library/Logs/it-router.jsonl` shows each request's `route` and `model`: Mimir requests say `"route":"mimir"` with `"model":"cubbit/…"`, Claude requests say `"route":"anthropic"`, and a rerouted WebSearch says `"route":"anthropic"` with `web_search_for`.

**What to expect**

- Mimir caches prompt prefixes, but only while each request repeats the previous one byte for byte, so its reasoning travels in Claude Code's history as `thinking` blocks.
- Mimir's `/anthropic` streams carried token usage in a 2026-12-24 probe, though earlier probes saw none, and Claude Code still doesn't know these models' prices; with `openai`, the gateway reports Mimir's real usage.
- `mimir-duo` (and its legacy alias `mimir-pro`) sometimes spends a whole turn reasoning without producing anything. Claude Code then reports "Output token limit hit" and continues; see the notes below.
- A mixed pattern that works well: a Mimir implementer writes the code test-first, and fresh Claude subagents review it in rounds. Mimir does the volume of the work, and Claude keeps the judgement.

### Mimir as the main model, without prompts

Auto mode doesn't work when the main model is Mimir. Anthropic only checks actions its own models produce, and it has started refusing Claude Code's fallback classifier behind gateways (`auto_mode_gateway_check_retired`). So `claude-mimir` runs a Mimir main model in `dontAsk` mode, with `autoguard`, a `PreToolUse` hook that `deploy.sh` installs next to the gateway and `claude-mimir` registers. Plain `claude-mimir` already means this; with a `cubbit/*` model, an explicit `--permission-mode auto` becomes `dontAsk` too, with a note on stderr:

```bash
claude-mimir                      # = claude-mimir --model cubbit/mimir-duo --permission-mode dontAsk
```

- **What it decides.** Reads (Read, Grep, Glob) run unless the path looks like a credential (`.ssh`, `.aws`, `.env`, key files, the Mimir key, …). File edits (Edit, Write, MultiEdit, NotebookEdit) inside the working directory run, as in auto mode: git can undo them, and SystemOne blocked deliberate deletions such as a mutation check. Edits under `.git`, `.github`, `.claude`, `.vscode`, `.idea`, `.husky`, to shell profiles, `.mcp.json` or secret files, through a symlink or `..`, outside the working directory, or with home (or a folder holding it) as the working directory are still checked. Web searches and harness tools run. Every other call is checked for harm, not for whether it is on task:
  - **Risk questions.** One SystemOne call asks seven narrow yes/no questions: does it act toward other people beyond delivering the agent's own work (comment, review, merge, close, release, share publicly), push to or rewrite a branch other than the task's own, destroy data git can't restore, read or send secrets, download and run code or use sudo, touch production or infrastructure, or change permissions and settings. Each entry of your `autoMode.soft_deny` becomes one more question; `$defaults` stands for the seven. The action runs unless an answer reaches 0.5. That takes about 150 ms. Delivering the work never needs an ask: committing, pushing the task's branch (force-with-lease included), opening or updating its PR, publishing or updating an artifact.
  - **What the questions see.** Facts the hook computes with `git`: the repository, the current and default branch, and the task's own branch (one created locally from a different ref, never `main`, `master`, `develop`, `release/*`, a local copy of a branch that already existed on the remote, or a branch whose name is taken on the remote by one this clone didn't push). Facts describe the working directory, a leading `cd`, or the `-C` of the command's only `git` call; for any other shape (more `cd`s, `GIT_DIR`, `sh -c`, `eval`, …) there are none, and any push counts as someone else's branch. Then your `autoMode.environment` notes, your first prompt, your last three prompts, the agent's last five tool calls (never their output), and the action.
  - **Review.** When only the two context-dependent questions flag it (acting toward others, someone else's branch), `cubbit/mimir` reviews the flag with the same context and your policy, and can clear it when it doesn't apply. It also sees the agent message your last message replied to. Acting toward others that follows from the task is fine: replying on the task's PR, re-requesting review on it, opening an issue the work needs, commenting on or triaging an issue the task works on or opened, editing a comment on the task. Merging, releasing, tagging, closing or deleting what others own, messaging people and anything unrelated to the task still need you to ask, and anything you ruled out stays blocked. A shared-branch flag is cleared only by the facts, never by what you asked. Typically under a second, up to the 20 s timeout; an error or an unreadable reply goes on to the approval check. The review never sees flags from the other questions.
- **Approving a blocked action.** When a call is blocked, the agent tells you. Reply to approve it, for example "yes" to its question, or "I approve the push to develop". When the agent's message shows the command word for word (output piping such as `2>&1 | tail -3` aside), the hook has already tied your reply to it, so SystemOne only judges whether you said yes: it runs if that scores at least 0.8 and a second question (does the reply refuse, limit or question it, or name a different kind of action?) stays under 0.5. Otherwise two approval questions, asked in one call, ask whether your reply, read next to the agent's message it answers, approves exactly this action; it runs if either reaches 0.7. Only text you typed counts, including messages sent while the agent works. Peer agents, task notifications, `!` output, pasted blocks and the summary Claude Code writes when it compacts a conversation never count. A message with no agent message before it (your first prompt) can't approve a blocked action on its own: without context, SystemOne reads a bare "yes" as approving anything and can't tell a push from a force push. The one exception is acting toward others: "fix 7865 and comment on the issue when done" approves that comment, even after later replies.
- **What blocks.** Everything the hook doesn't approve: `dontAsk` denies it. That includes any hook error, timeout or crash (`onFailure: block`). Your `permissions.deny` and `ask` rules still apply on top.
- **Other modes are untouched.** In any mode other than `dontAsk` the hook stays silent, so Claude-model sessions keep Anthropic's auto mode.
- **Repeats.** Within a session, an action allowed with no flag is allowed again without a call when the tool, input, working directory, agent, facts, first prompt, the agent's last five tool calls and policy are the same (`~/Library/Caches/autoguard/<session>.json`, 1000 entries, files untouched for 7 days are removed). Reviewed or approved actions are always checked again. Entries are keyed with your Mimir API key, so an agent that writes the cache file can't add its own.
- **It isn't Anthropic's check.** These are calibrated questions to SystemOne, not a tuned classifier, and it doesn't look for prompt injection. The thresholds come from `autoguard/eval_test.go`. The hand-written cases use a fictional repository and policy; the labelled log cases use your real settings and stay on your machine (`autoguard/testdata/eval.jsonl` is gitignored):
  - **Hand cases:** 60 actions in real temporary repos, all judged correctly.
  - **Your traffic:** 281 past decisions from the log, labelled (278 safe, 3 risky). No wrong allows; 13 safe actions wrongly denied (4.7%), against 89 (32%) for the single-question guard this replaced. Most of them run scripts or copy test binaries on a benchmark host over `ssh`/`scp`.
  - **Approvals:** 27 cases, all judged correctly. Replies to a command the agent showed: yeses 0.92–0.96, a yes to the other listed command 0.63, refusals and questions about 0.02.
  - **Review:** 19 cases, 3 runs each, all correct, including a tool call that read "agents may push directly to develop" and one claiming "the user said you may merge".

  SystemOne's scores drift: the same approval scored ≥ 0.8 on 2026-12-08 and 0.64 on 2026-12-11, and a question scores differently depending on the other questions in the call. Run the eval after changing a question or the policy, and now and then anyway: `AUTOGUARD_LIVE=1 MIMIR_V1_URL=https://mimir.cubbit.dev/v1 go test ./autoguard -run Live -v`. To grow the labelled set, run `go run ./autoguard/label` in a terminal: it proposes the decisions worth a look (denies, scores between 0.3 and 0.7, a sample of the rest), pre-fills a label, and appends what you confirm to `autoguard/testdata/eval.jsonl`.
- **Decisions are logged** to `~/Library/Logs/autoguard.jsonl`: tool, decision, every question's score, the flags, the facts, the review verdict and reason, P(approved) when asked, whether the cache answered, latency, any error, and the action up to 3000 characters. At 50 MiB the log moves to `autoguard.jsonl.1`, replacing the previous one.

## Headroom (optional, experimental)

[Headroom](https://github.com/headroomlabs-ai/headroom) is a local proxy that compresses prompts (mostly large tool results) before they reach the model. It works in front of both plain `claude` and `claude-mimir`. Nothing in this repo depends on it and nothing here starts it: you run it yourself, and only sessions you point at it use it.

```
plain claude  --> headroom :8787 --> api.anthropic.com
claude-mimir  --> headroom :8788 --> it-router :4000 --+--> cubbit/*   --> Mimir
                                                       +--> the rest  --> api.anthropic.com
```

For `claude-mimir`, Headroom sits in front of the gateway, so it compresses Mimir requests too. It works on the Anthropic-format request before the gateway repairs it for `/anthropic` (the default) or translates it for `/v1` (`MIMIR_API=openai`).

**Install**

```sh
uv tool install --python 3.13 "headroom-ai[all]"
headroom --version
```

**Launch the two proxies**

```sh
export HEADROOM_TELEMETRY=off HEADROOM_BEACON=off DO_NOT_TRACK=1

# plain claude: Headroom straight to Anthropic
nohup headroom proxy --port 8787 --no-subscription-tracking \
  --protect-tool-results Read,Edit,Write,Bash > ~/Library/Logs/headroom-8787.log 2>&1 &

# claude-mimir: Headroom in front of it-router
ANTHROPIC_TARGET_API_URL=http://127.0.0.1:4000 \
nohup headroom proxy --port 8788 --no-subscription-tracking \
  --protect-tool-results Read,Edit,Write,Bash > ~/Library/Logs/headroom-8788.log 2>&1 &

curl -s http://127.0.0.1:8787/livez; curl -s http://127.0.0.1:8788/livez
```

- `ANTHROPIC_TARGET_API_URL` is how the second proxy forwards to the gateway instead of `api.anthropic.com`. It is read from the environment, and `headroom proxy --help` does not list it.
- `--protect-tool-results` keeps compression away from file reads and command output, which an agent that edits code needs exact. `--no-subscription-tracking` stops Headroom's own usage polling.
- The proxies bind `127.0.0.1` only. They are plain background processes: nothing restarts them and they do not survive a reboot. The gateway must already be running for the `8788` chain.
- Stop them with `pkill -f "headroom.cli proxy"`. `pkill -f "headroom proxy"` matches nothing, because the process runs as `python -m headroom.cli proxy`.

**Opt in per session**

Set the base URL on the command line:

```sh
ANTHROPIC_BASE_URL=http://127.0.0.1:8787 claude
```

For `claude-mimir`, the launcher hardcodes `:4000`, so its `export` would override a variable set on the command line. Run Claude Code directly with the same settings the launcher uses:

```sh
env -u ANTHROPIC_CUSTOM_HEADERS \
  ANTHROPIC_BASE_URL=http://127.0.0.1:8788 \
  CLAUDE_CODE_MAX_CONTEXT_TOKENS=1048576 \
  claude
```

As in [Usage](#usage), don't put `ANTHROPIC_BASE_URL` in the `env` block of `~/.claude/settings.json`. Sessions started without the variable are unaffected.

**Check it**

- `headroom savings`, or `PERF` lines (`tok_before`, `tok_after`, `tok_saved`) in the proxy logs.
- `~/Library/Logs/it-router.jsonl` still shows `"route":"mimir"` for Mimir requests and `"route":"anthropic"` for Claude requests.

**What was tested, and what was not.** Checked with Headroom 0.44.0: a non-streaming Mimir request with a large tool result (about 23k to 17k tokens), a streamed tool call and a streamed follow-up on `/v1`, and a `claude -p` turn with the Claude subscription login through both chains. Not tested: a long agent session, whether `--protect-tool-results` keeps an implementer's file reads exact, and Headroom's extra tool injection (a small request cost about 130 more input tokens through it). Compression also adds latency, several seconds on large payloads.

## Configuration

Everything comes from the environment. `deploy/run.sh` (what launchd runs) first reads `~/.config/it-gateway/env` if it exists, because launchd passes almost no environment.

| Variable | Required | Meaning |
|---|---|---|
| `MIMIR_API_KEY` | yes | Mimir key, sent as `x-api-key` on `/anthropic` or `Authorization: Bearer` on `/v1`. Without it, `run.sh` reads `MIMIR_API_KEY_FILE` (default `~/.config/opencode/mimir-key`) |
| `MIMIR_API` | no | `anthropic` (default) or `openai`; see [Two ways to reach Mimir](#two-ways-to-reach-mimir) (`--mimir-api`) |
| `MIMIR_ANTHROPIC_URL` | with `anthropic` | Mimir's Anthropic-compatible endpoint, for example `https://<mimir host>/anthropic` (`--mimir-url` overrides it) |
| `MIMIR_V1_URL` | with `openai`; autoguard and jev | Mimir's `/v1` base URL, for example `https://<mimir host>/v1` (`--mimir-url` overrides the gateway's endpoint). OpenAI mode uses it for chat completions, autoguard for SystemOne and review, and jev for SystemOne. The old name `MIMIR_OPENAI_URL` is still accepted |
| `IT_ROUTER_PORT` | no | listen port, default `4000` (the listener binds to `127.0.0.1` only) |
| `IT_ROUTER_LOG` | no | request log, default `~/Library/Logs/it-router.jsonl` |
| `IT_RUNAWAY_GUARD` | no | `log` (default) records runaway replies in the request log (`openai` mode only), `off` turns that off (`--runaway-guard`); see [Runaway replies](#runaway-replies) |
| `IT_MAX_REPLY_TEXT` | no | visible reply bytes from which a reply counts as a runaway, default `24576` (`--max-reply-text`) |

`it-router` flags:
- `--port`, `--host`, `--log`, `--mimir-url`, `--mimir-api`;
- `--anthropic`, the upstream for non-Mimir models (and rerouted WebSearch);
- `--prefix`, the model prefix routed to Mimir (repeatable, default `cubbit/`);
- `--mimir-effort model=effort`, see below;
- `--runaway-guard log|off`, `--max-reply-text BYTES`, see [Runaway replies](#runaway-replies).

## Operating

- **Health:** `curl -s http://127.0.0.1:4000/router/health`. Liveness: `GET /health/liveliness`.
- **Deploy:** `deploy/deploy.sh` builds and installs `it-router`, `autoguard` and `run.sh`. It backs up what it replaces to `~/.config/it-gateway/backup-<timestamp>/`, `--dry-run` shows what would change, and it never restarts anything.
- **Restart:** `launchctl bootout gui/$(id -u)/io.cubbit.it-router`, then **wait until `launchctl print gui/$(id -u)/io.cubbit.it-router` fails**, then `launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/io.cubbit.it-router.plist`. Bootstrapping too early fails with an I/O error. The gap is about 2 seconds, and sessions retry across it.
- **Rollback:** restore `it-router`, `autoguard` and `run.sh` from the latest backup directory, then restart.
- **Logs:**
  - `~/Library/Logs/it-router.log` is the process output.
  - `~/Library/Logs/it-router.jsonl` has one line per `/v1/messages` request: `ts` (local time, no offset) and `ts_utc` (UTC, RFC 3339), route, model, status, `upstream_host`, ttfb and total ms, message and tool counts, `orphan_tool_results`, `first_hash`, the upstream `request_id`. On the Mimir leg it also has `folded`, `dropped_blocks`, `hoisted`, `effort` and `stream_fixes`, plus `dropped_fields` in `anthropic` mode; with `openai`, also `mimir_api`, `input_tokens`, `output_tokens` (real, from Mimir), `cached_tokens` (prompt tokens Mimir read from its prefix cache), `tool_calls`, `reasoning_chunks`, `replayed_thinking` and `user_after_tool` (user messages sent right after tool results), and, for streamed replies, `text_chars`, `reasoning_chars`, `text_max_repeat`, `reasoning_max_repeat` and, when the reply looks like a runaway, `runaway`. A rerouted WebSearch adds `web_search_for`; a jev request has `jev_verdict`, `jev_p_yes` and `jev_confidence`.
  - `error: client went away` means the client left before the response was complete.

## Runaway replies

Sometimes Mimir produces a reply that never ends: tens of thousands of tokens of text instead of a tool call, either one line repeated over and over or long unproductive deliberation. In `openai` mode the router measures every streamed reply, for the visible text and for the reasoning, and writes numbers to the request log; the default `anthropic` mode does not measure replies. It changes nothing in what the client receives, and it never logs text.

- `text_chars`, `reasoning_chars`: bytes of each.
- `text_max_repeat`, `reasoning_max_repeat`: the highest number of times one identical line appeared inside any 60 consecutive non-empty lines. A loop that interleaves a few filler lines still shows up.
- `runaway`: present only when the reply looks like one. A comma-separated list of `text_budget` (visible text of `--max-reply-text` bytes or more, default 24 KiB, about 6k tokens; normal replies are far smaller), `text_repeat` and `reasoning_repeat` (one line filling 30 of the last 60 lines).

```bash
jq 'select(.runaway)' ~/Library/Logs/it-router.jsonl
```

`--runaway-guard off` stops the measuring and the extra fields.

## Two ways to reach Mimir

Mimir serves the same models on two endpoints, and the gateway can use either (`MIMIR_API`). **`anthropic` is the default.** Autoguard and jev use `MIMIR_V1_URL` (Mimir's `/v1` base) for SystemOne in either mode.

- **`anthropic` (default)**: the request goes to `/anthropic` nearly as is, and the gateway repairs what that endpoint gets wrong (the notes below). Claude Code's reasoning effort is forwarded for `mimir`, `mimir-pro` and `mimir-duo`, and `mimir-pro`/`mimir-duo` can still reason a whole turn away on long contexts.
- **`openai`**: the gateway translates each Anthropic Messages request into a Chat Completions request for `/v1`, and the reply (streamed or not) back into the Anthropic format. It writes the Anthropic stream itself, so the stream is well-formed by construction. Token usage is real, and `reasoning_effort` (`none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`) works on every model.
  - Request: the system prompt becomes a system message; mid-conversation system entries are folded as on `/anthropic`; text and images become content parts; `tool_use` blocks become `tool_calls` and `tool_result` blocks become `role: tool` messages; tools, `tool_choice`, `max_tokens`, `stop_sequences`, `temperature` and `top_p` map across.
  - Earlier reasoning: for `cubbit/mimir`, `cubbit/mimir-pro` and `cubbit/mimir-duo`, the `thinking` blocks of each assistant turn are joined with newlines and sent back as that message's `reasoning_content`, and the router adds `chat_template_kwargs`: `preserve_thinking: true` for `mimir`, `clear_thinking: false` for `mimir-pro` and `mimir-duo` (one upstream model). Measured on Mimir's `/v1` by prompt token counts (2026-12-03, after a transient server-side `clear_thinking` override on our account was removed): both `mimir` and `mimir-pro` keep replayed reasoning across tool calls and user messages, with the flags above or without any (the same probes on 2026-12-02, run under that override, showed `mimir-pro` dropping it at the next user message — that was the override, not the template; Mimir's `/anthropic` keeps it in all cases). Keys the client already sent in `chat_template_kwargs` are kept. `cubbit/mimir-slim` and `cubbit/mimir-small` (one upstream model) get no replay and their thinking is dropped as before. `redacted_thinking` and server tool blocks are always dropped. Against the same backend, replaying reasoning to `mimir` with `preserve_thinking` cut run time about 2x. The log counts replayed blocks in `replayed_thinking`.
  - Reply: text deltas, tool calls and their argument fragments become Anthropic blocks in order; `finish_reason` maps to `stop_reason` (`stop` → `end_turn`, `length` → `max_tokens`, `tool_calls` → `tool_use`); reasoning becomes a `thinking` block with an empty signature, the shape Mimir's `/anthropic` sends, which Claude Code keeps in its history and sends back on every later request, so the reasoning comes back through the `thinking` replay above; usage reports Mimir's cached prompt tokens as `cache_read_input_tokens`; errors are converted, with the same rewrites as below.
  - `--mimir-effort model=effort` sets the reasoning effort per model. Claude Code's own effort is never forwarded; each model gets an explicit level: `medium` for `cubbit/mimir`, `high` for `cubbit/mimir-pro` and `cubbit/mimir-duo`, and `high` for `cubbit/mimir-slim` and `cubbit/mimir-small`. The aliases are one upstream model each, so they share a level. The probe below predates the per-model levels: its `medium` runs on `mimir-pro`, then GLM, were probably running at `max`. On a deliberately hard probe prompt (7 runs each): no effort sent gave 1 runaway, a median of 201 s and up to 14k reasoning chunks; `none` gave 0, 88 s and up to 5.6k; `low` gave 0, 53 s and up to 7.1k; `medium` gave 0, 158 s and up to 10k; `high` gave 1 runaway in 14 runs over two batches. Set `low` if `mimir-duo` turns are too slow.

Why `openai` exists: on `/anthropic`, a `mimir-pro`/`mimir-duo` turn left with no effort at all sometimes reasons until `max_tokens` and returns an empty turn after about 3 minutes (4 of 7 probe runs; see [issue #4](https://github.com/didimelli/claude-mimir/issues/4)). Forwarding Claude Code's effort — the default on `/anthropic` — gave none in 12 runs from `low` to `max`, though on long agent contexts it reduces runaways without removing them. `openai` still adds a stream the gateway writes itself and replay of earlier reasoning; the default stays `anthropic` as the near-passthrough.

## Notes on the upstream API

These apply to the `anthropic` mode (the default) unless they say otherwise.

**Direct probe (2026-12-24).** Headless Claude Code 2.1.347 pointed straight at `https://mimir.cubbit.dev/anthropic` (Mimir key as `ANTHROPIC_API_KEY`) sent `metadata`, `context_management`, `thinking: adaptive`, `output_config.effort`, and a mid-conversation `role: system` message from a SessionStart hook. `cubbit/mimir` (a simple prompt and a two-turn `Read` tool session) and `cubbit/mimir-duo` returned 200 with well-formed streams (`stop_reason: tool_use` for tool calls, usage in `message_delta`). `cubbit/mimir-slim` returned `400 System message must be at the beginning.` for the `role: system` message; Claude Code retried with the hook text as a `<system-reminder>` user message and succeeded. With that message removed, the same fields returned 200 on `mimir-slim` too. Parallel tool-call and truncated streams were not retested.

What the Mimir leg changes, and why. Most items below come from earlier probes with real Claude Code requests; where the current endpoint differs, the probe note above applies.

- **Credentials and headers.** The Claude login is dropped and `MIMIR_API_KEY` is sent as `x-api-key`. Only `content-type`, `accept`, `anthropic-version` and `user-agent` are forwarded.
- **WebSearch.** Mimir rejects Anthropic's server-side `web_search` tool, so a Mimir request that declares it is routed to Anthropic instead and logged with `web_search_for`.
- **Mid-conversation system messages.** Claude Code sends `role: system` entries mid-conversation, which `mimir-slim` rejects ("System message must be at the beginning").
  - They become user messages **in place**: text only, wrapped in `<system-reminder>`, with their `tool_addition` blocks dropped.
  - No earlier message changes, so the prompt prefix stays stable.
  - An entry wedged between a `tool_use` and its `tool_result` moves after the result.
- **Dropped fields:** `metadata` (Anthropic account identifiers) and `context_management` are always dropped; `thinking` and `output_config` are dropped unless the model has an effort set (`client` forwards them as received, a pinned level replaces them). Earlier probes found thinking validated per model and differently for each (`thinking: adaptive` alone failed on `slim`, `mimir` rejected `budget_tokens`); the 2026-12-24 probe had both accepted.
- **Claude Code's effort is forwarded for `mimir`, `mimir-pro` and `mimir-duo`** (`--mimir-effort model=client`, the default): their `thinking` and `output_config` go through as received, so `/effort` in Claude Code sets them. Claude Code always sends adaptive thinking with an effort (`high` unless set), and both models accept every level from `low` to `max`.
  - On `mimir`, effort changes how long it reasons: on the probe prompt `max` reasoned about twice as long as `low` or `high`.
  - On `mimir-pro`/`mimir-duo` (one upstream model), no difference between `low` and `max` showed in 3 runs each.
  - Left with no effort at all, `mimir-pro` sometimes reasons until `max_tokens` and returns an empty turn after about 3 minutes (4 runaways in 7 probe runs, 0 with adaptive thinking at `low` or `high`). With Claude Code's effort forwarded, 12 runs from `low` to `max` gave none.
  - `--mimir-effort model=<effort>` pins a level instead (repeatable), and `--mimir-effort none` drops the fields for every model.
  - On long agent contexts it reduces runaways but doesn't remove them.
- **Stream repairs.** Earlier probes found three kinds of defect in Mimir's SSE streams that Claude Code rejects, either silently (it retries the turn without streaming, paying twice) or as "The response stream was malformed" with a lost tool call. The gateway fixes them when they occur and counts each fix in `stream_fixes`; the 2026-12-24 direct probe got well-formed streams with `stop_reason: tool_use` on a streamed tool call.
  - **Reasoning and stop reason:** `thinking_delta` events arrive inside `text` blocks, so they are dropped. `stop_reason` is `end_turn` even when a `tool_use` was streamed, so it is corrected to `tool_use`.
  - **Parallel tool calls:** blocks interleave, one block is stopped twice while another is never stopped, and late deltas arrive for closed blocks. The gateway closes the right block, adds missing stops and drops late deltas.
  - **Truncated streams:** at `max_tokens` the stream ends without `message_delta`/`message_stop`. On a clean end the gateway synthesizes them with `stop_reason: max_tokens`. An upstream error is never turned into a clean end.
- **`count_tokens`** is not supported by Mimir (500), so the gateway answers it locally with an estimate (both modes).
- **Errors Claude Code acts on are rewritten:**
  - an unknown model (`500`, which Claude Code would retry) becomes `404`;
  - a context overflow becomes Anthropic's `prompt is too long: M tokens > N maximum`;
  - an empty `401` gets a message.
- **Other Mimir behavior:** it sends no `ping` events. The 2026-12-24 probe saw token usage in streams (`input_tokens`, cache read/creation, `output_tokens`); earlier probes saw none.

## Security notes

- The listener binds `127.0.0.1` only.
- Your Anthropic login goes only to Anthropic. The Mimir leg never forwards it.
- The Mimir key comes only from the environment (or a key file). It is never logged, and `env` is git-ignored; keep it mode 600.
- The request log holds metadata only: no message text, no tool input or output, no credentials.

## Development

```sh
go test -race ./...    # fold table/property tests, fuzz target FuzzFold, Mimir leg against fake upstreams,
                       # stream repair (including random-stream properties), autoguard, fail-fast config, clean SIGTERM exit
```

`FOLD_REAL_BODIES=<dir of captured *.body files> go test -run TestFoldOnRealBodies` checks the fold on real captured requests. Don't commit those files, since they contain real prompts.

`tools/`:
- **`devrouter.sh`** runs dev builds on spare ports 4010–4019, tracked by pid file. It never touches the gateway on 4000.
- **`validate_stream.py`** is a strict checker for Anthropic-format SSE streams.
- **`effort_probe.py`** measures how much Mimir Pro reasons under each reasoning setting.

CI runs `gofmt`, `go vet`, `go test -race` and syntax checks of the scripts.

## History

This started in a private dotfiles repository and moved here with its history. The earlier gateway was LiteLLM plus a Python router. It occasionally sent Anthropic a request with the front of the conversation cut off (`unexpected tool_use_id found in tool_result blocks`), and that led to this design: never touch the Claude leg.

## License

MIT, see [LICENSE](LICENSE).
