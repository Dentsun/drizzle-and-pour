---
status: accepted
---

# Agent loop speed: Docker once per stream, no minor-only fix cycles, no per-task briefs

Supersedes ADR 0053 in part: a task brief is no longer written for every task (point 4 below). The rest of 0053 stands: agents still load only the brief and the code they touch, and the output rules stay in AGENTS.md. The same decision applies to shop3 and allowance; their own records are shop3 ADR 0035 and allowance ADR 0039.

Decided by Denton, 2026-12-06 ("implement all of them"), after an audit of the two sprint runs of 2026-12-05 and 2026-12-06 (about 550 subagents, 38 tasks, three repositories). Applies to every agent loop in this workspace; the sibling repositories take the same Makefile change.

## Context

The audit summed about 2,300 agent-minutes. About 60% was model turns and about 25% (585 minutes, 1,823 calls) was Docker-based tests; Docker image builds were 5 minutes. What the audit found avoidable:

- The sprint prompts said "no Compose stacks, no full suites outside the end-of-stream pass", but gates and fix agents ran `make test-int`, `make test-e2e` and `go test -tags integration ./...` anyway (about 330 minutes), and coders ran `make test-e2e` 69 times. A prompt did not hold.
- Only 6 of 38 tasks passed the first gate. 28 of 49 fix cycles were started by Minor or Nit findings alone (reviews produced about 680 Minor or Nit findings and about 50 Major or Blocker). Each cycle costs a fix agent, a gate and a test run, on the critical path.
- Six test calls hit the 601-second cap. Go's default test timeout (10 minutes) equals the agent shell's cap, so the run was backgrounded before Go could print where it hung.
- The Drizzle stream ran 404 serial agent-minutes against 213 for Allowance; tasks ran in list order even when independent.
- `guard.sh` took about 0.4 s on each of about 8,100 shell commands.
- Task briefs: the 19 tasks that had an Opus task brief took 15.9 coder-minutes, 14 requests before the first edit, 1.2 fix agents and 0.7 Major-or-worse findings; the 39 without took 15.6, 19, 1.5 and 0.9. The brief itself cost 9.9 minutes before the coder could start. Briefs went only to hard tasks, so the groups are not equal; the gain, if any, is about five exploration turns and 0.3 fix agents, against ten minutes.

## Options considered

- **Enforce the Docker rule:** a prompt rewrite (rejected: the rule was already in the prompt), a hook that denies the commands unless prefixed `DOCKER_PASS=1` (chosen; a guard against accidents, not against an agent that decides to override it), or removing the gate (rejected: it still catches unit and lint failures cheaply).
- **Minor and Nit findings:** keep fixing them (rejected), fix them only inside a cycle a Blocker or Major already started and list the rest as PR follow-ups (chosen), or drop them (rejected: some are real test-quality gaps).
- **Briefs:** keep all (rejected), drop the stream brief too (rejected: every agent reads it, and it names real helpers and paths; it costs one agent per repo per sprint), or keep a short stream brief and make the Opus task brief opt-in per task (chosen).
- **Stream shape:** keep a list order (rejected) or let tasks declare `needs` and run independent tasks in parallel lanes, two per stream by default (chosen). Heavy tasks and the Docker pass still run one at a time machine-wide.

## Decision

1. `scripts/hooks/guard.js` (local, ADR 0004) replaces `guard.sh`: one node process, same rules, plus a deny on `make up|test-int|test-e2e|test-chaos|load|smoke`, `docker compose up` and `go test -tags integration|e2e|load ./...` unless the command carries `DOCKER_PASS=1` (`make -n` is exempt). Agents run `go test -tags integration -timeout 5m -run <Name> ./<pkg>`.
2. `make test` and `make test-int` pass `-timeout $(TEST_TIMEOUT)`, default 5m, in all three repositories.
3. Only Blocker and Major findings start a fix cycle. Minor and Nit findings are fixed only when a cycle is already running, otherwise listed in the PR under "Follow-ups". Reviewers report at most five of them. The gate runs once, after the build; a fix agent runs its own checks and the ship step runs `make lint` and `make test` before it pushes.
4. The stream brief stays (at most 8 KB; it replaces 0053's ban on coders reading the stream file, which was about the old unbounded one). A task brief exists only when the task sets `brief: true`; otherwise the task's section of the plan is the requirement text.
5. `.sprint/workflows/sprint-loop.workflow.js` is the loop for the next sprint: tasks declare `needs`, independent tasks run in lanes, one Docker pass per stream with `DOCKER_PASS=1`, and effort is set per role (high for builders and quality review, medium for fixes, spec review, briefs and suites, low for gates and ship).
6. Claude.ai connectors are switched off for this project (`disableClaudeAiConnectors` in `.claude/settings.local.json`): every subagent no longer loads their tool list.

## Consequences

- A hand-run `make test-int` in a session needs `DOCKER_PASS=1` in front. The deny message says so.
- Skipping the gate after a fix trusts the fix agent's reported checks; the ship step's lint and unit run is the backstop, and the end-of-stream pass runs everything.
- Follow-ups accumulate in PR bodies; nobody is forced to read them. Review them before a release merge.
- Dropping task briefs makes hard tasks rely on the plan text and the stream brief. If hard tasks start failing review more often, set `brief: true` on them.
- `guard.js` keeps the old push pattern, which misses `git -C <dir> push` (decisions-pending item 4); this ADR does not change that.
- Skills: settings that hide skills apply when a session starts, not live. `.claude/sprint.settings.json` (`syncClaudeAiSkills: false` plus `skillOverrides` for skills unused in four weeks) cuts the list from 64 to 38 skills in the main session and in its subagents; nothing is deleted. Launch a sprint session with `claude --settings .claude/sprint.settings.json`, or copy the keys into `.claude/settings.local.json` for every session. Measured on fresh probe sessions: first-request context 41,967 to 37,347 tokens.
