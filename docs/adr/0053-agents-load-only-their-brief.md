---
status: accepted (task briefs superseded in part by ADR 0068)
---

# Agents load only their task brief

Decided by Denton, 2026-12-05 ("pickforme", then "implement"), for the sprint agents that code and review tasks.

## Context

In the M2 workflow run, each coder loaded about 20K tokens of shared files before writing code: the full stream file (every task in the stream), the shared rules, and the tail of a shared log that had grown to 125K characters. The task itself was about 4K. Reviewers produced the most tool output of any role. Measured across about 48 subagent transcripts, the shared-context, plan, decisions and spec reads together were about a quarter of all tool output.

## Options considered

- **Brief only:** a coder reads CLAUDE.md and its own brief. The brief carries the rules, facts and spec excerpts for that task. Chosen.
- **Trim the stream file:** keep the repo map and conventions, drop other tasks' sections. About 5 to 6K tokens per coder. Rejected: still loads context the task does not need.
- **Status quo:** about 20K tokens per coder. Rejected.
- **Spec by excerpt:** the writer copies the named spec headings into the brief with a script, so coders never open the full spec. Chosen. Rejected alternatives: keep the reading map and grep (relies on discipline), or split the spec into hand-kept section files (a second copy of the source of truth).
- **Reviewer inputs:** `git diff --stat`, the changed files and the brief's acceptance section. Chosen. Rejected: the full brief and diff, which is what reviewers had.
- **Output rules:** written into AGENTS.md, which is tracked and reaches every worktree. CLAUDE.md is git-ignored and does not. Chosen.
- **Plan injection after compaction (local hook only):** the hook keeps the first 4K characters and the last 8K, cut at line breaks, so the live run section at the end survives. Chosen over archiving finished runs, which alone does not bring the file under the cap, and over injecting by heading, which needs more code for the same result.

## Decision

Coders and reviewers work from their brief and the code they touch. The sprint log stays as the lead's record; the lead copies any fact another task needs into that task's brief before it starts. Output rules are in AGENTS.md under "Context and command output".

## Consequences

- A fact that appears mid-run reaches a coder only through a new brief. The lead checks the log for the coder's stream tag before writing each brief.
- Briefs get larger by the spec excerpts they need, about 2 to 4K tokens.
- The shared-context and brief files live outside the repositories and are not committed. They are changed by the lead only.
- To switch back, add the shared files to the coder's read list. No code depends on the change.
