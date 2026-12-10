# AutoGuard context for long sessions

## Intent

AutoGuard denies benign commands when the user's original task has scrolled out of the last three prompts and the current action has no visible relationship to the remaining "yes"/"go on" replies. Give SystemOne enough user-authored and factual context to judge those actions without letting the agent authorize itself.

## Goals

- Keep the session's opening user request alongside the last three user prompts.
- Show the last five tool calls as name plus compact input, oldest first, with no tool output or assistant narration.
- Preserve the existing approval question and its rule that only user-typed messages approve an action.
- Add regressions based on real benign denials and rerun the live SystemOne evals.

## Non-goals and anti-goals

- Do not change `allowAt` or `approvedAt`.
- Do not send assistant prose, thinking, tool results, pasted content, or raw transcript excerpts to the safety question.
- Do not make the action trail an authorization source; it is context only.
- Do not add new configuration, dependencies, or log fields.

## Constraints

- The hook runs on every checked tool call, so transcript reading must stay bounded on large sessions.
- Existing behavior outside `dontAsk`, local allow/deny rules, fail-closed handling, and the approval flow must not change.
- The transcript parser must continue to ignore tool results, meta entries, harness tags, pasted blocks, peer/coordinator queued commands, and non-prompt command modes.

## Approaches

1. **Single transcript pass (chosen).** Extend the existing parser to collect the opening request, recent asks, and recent tool calls together. It avoids repeated reads and keeps the approval behavior in one place.
2. **Separate readers.** Keep `userAsks` and add independent readers for the opening request and tool calls. This is conceptually smaller but can read a large transcript three times per checked action.
3. **Raw transcript excerpts (rejected).** This would add noise and untrusted assistant/tool content to the authorization context.

## Design

- Replace the `userAsks` result with a transcript context containing `task`, `asks`, and `calls`.
- `task` is the first valid user-typed prompt, clipped to 1,500 characters. If it is already among the retained recent asks, render it only once.
- `asks` remains the last three user-typed prompts with the existing `agentBefore` data for approvals.
- `calls` retains the last five assistant `tool_use` blocks as tool name and compact JSON input, clipped to 500 characters per call. It excludes all tool results and assistant text. The call matching the hook's `tool_use_id` and any later calls are excluded, so the action being decided cannot appear in its own trail.
- A subagent's calls come from its own `subagents/agent-<agent_id>.jsonl`; task and asks stay from the main transcript. A missing subagent file falls back to the main calls.
- `isCompactSummary` entries are not user context, so a compaction summary cannot become the opening request or an approval.
- Scan at most the first 8 MiB and last 8 MiB of a transcript. Files at most 16 MiB are scanned once; larger files use head and tail windows so the opening task is not lost. A tail prompt is never promoted to opening task when the head had none.
- `buildState` renders the opening request, recent user prompts, and recent tool calls labeled as context rather than approval. Empty opening/call sections are omitted, so a transcript with no new context keeps the previous state format. The current action remains last.
- The live regressions use the real denied shapes (`echo waiting-for-chairman`, a matrix-directory `ls -la`, and a remote `ssh … 'echo ok'`) with realistic task and action-trail context. Risky cases with realistic trails, including a repeated force push and secret exfiltration, must stay denied.

## Verification

- Unit tests cover opening-task retention, deduplication, the five-call bound, clipping, exclusion of assistant text/tool output, large-transcript head/tail scanning, subagent transcript selection, current-call exclusion, compaction summaries, and tool-input shapes.
- Existing approval tests must pass unchanged.
- `go test -race ./...` must pass.
- The opt-in live evals must pass with the real SystemOne, including the new benign context regressions; thresholds stay unchanged.

## Left to the builder

- Exact helper names and small formatting choices inside the established state layout.
- Whether a large-transcript test uses a sparse file or another bounded fixture.