# Benchmark: `isess` vs grep for agent retrieval

This page describes how the comparison in the README was run, so you can judge it, or run the same test on your own sessions.

## The question

When a coding agent needs something from a past session ("what did we change the health check to?"), is it faster and as accurate to use `isess` as to grep the raw session files?

## Setup

- **Corpus:** one person's real sessions on one Mac, from Claude Code (two accounts), Codex, Cursor and Antigravity.
- **Questions:** 99, written by agents from sessions sampled across all four harnesses. Each writer agent got a batch of about 12 random candidate sessions, skipped trivial, automated, or too-thin ones (and any about isess itself), and wrote one question per session it kept. The rules, from the writer brief:
  - Written in the user's voice, as someone vaguely remembering the session later ("Around June 2026 I was working on ... What was ...?").
  - The answer must come from the middle or end of the session (a root cause, a decision, a number, a file name, a command, a commit), never from the first message.
  - Don't copy distinctive phrases from the answer into the question. Give the rough month. Name the harness or account in only about half the questions.
  - Exactly two concrete, checkable answer facts.

  The set has 37 Codex, 28 Cursor, 26 Claude Code and 8 Antigravity questions. The questions aren't published because they describe private projects. Here is an illustrative example in the same style (not from the set): *"Around July I was fixing a local docker compose stack that wouldn't start. What was actually blocking startup, and what did the agent change the probe to?"*, with two expected facts such as *"the health check used curl, which isn't in the image"* and *"replaced it with `mc ready`"*.
- **Two conditions per question**, each answered by a fresh agent (Claude Sonnet 5.5) with no other context:
  - **isess:** "Find the answer to a question about one of my past coding-agent sessions. Use only the session search CLI at `<isess>` (read its instructions first: `<SKILL.md>`). Do not read raw session files or other databases."
  - **grep:** "Find the answer ... The sessions are stored as raw files on this Mac: Claude Code in `~/.claude/projects` (work account) and `~/.claude.personal/projects` (personal account), Codex in `~/.codex/sessions`, Cursor in `~/Library/Application Support/Cursor/User/globalStorage/state.vscdb` (and workspaceStorage), Antigravity in `~/.gemini/antigravity-cli`. Use shell tools (grep, rg, find, jq, sqlite3, zstd, …); inspect the formats yourself. Don't use the `isess` tool."

  The grep agent was told where every store is and how they're laid out, which is more than an agent usually knows. Both agents wrote their answer and the session they used to a file.
- **isess build:** the agent-search changes that shipped in v0.4.0 (session-level matching, context around matches, stemming), with the bundled `SKILL.md`.
- **Grading:** a separate agent scored each answer against the two expected facts: one point per fact clearly stated, 0 for a wrong, contradicting or hedged value. It also checked whether the cited session was the right one. Answers were shown as `I` and `G` without saying which tool produced which.
- **Metrics,** taken from each agent's transcript:
  - **Tool calls:** the calls made to find the answer, not counting the final hand-back.
  - **Time:** from the agent's first message to the message where it hands back its answer.

## Results

| | Correct (2/2 facts) | Points | Right session | Tool calls (median) | Time (median) | Time (p90) | Time (max) | Total time |
|---|---|---|---|---|---|---|---|---|
| `isess` | 96/99 | 194/198 | 97/99 | 4 | 13s | 20s | 2m44s | 27 min |
| grep | 99/99 | 198/198 | 98/99 | 8 | 40s | 2m9s | 4m42s | 101 min |

`isess` was faster on 95 of the 99 questions. Grep scored more points on 3 questions, and `isess` on none.

By harness (median time and tool calls, `isess` / grep; points out of the maximum):

| Harness | Questions | Time | Tool calls | Points |
|---|---|---|---|---|
| Codex | 37 | 13s / 67s | 4 / 13 | 72 / 74 of 74 |
| Cursor | 28 | 13s / 28s | 4 / 6 | 54 / 56 of 56 |
| Claude Code | 26 | 13s / 41s | 4 / 8 | 52 / 52 of 52 |
| Antigravity | 8 | 14s / 22s | 4 / 5.5 | 16 / 16 of 16 |

Grep was slowest on Codex, where one session's rollout is often split across several subagent files, and fastest on Antigravity.

## Where `isess` lost

- **One Codex question:** the agent settled on a related but wrong session and answered from it (0 points).
- **Two Cursor questions:** the agent found the right session but got only one fact of two (1 point each). In one, the answer named the right value but hedged between it and another value mentioned in the session. In the other, it gave the right cause but missed the condition that triggered it.

Grep's agent got both facts on all three.

## Limitations

- One person's sessions on one machine. A different corpus or harness mix will give different numbers.
- Agents wrote the questions and graded the answers. The grader worked only from the expected facts, but its judgement of "clearly states" is still a judgement.
- Grep's agent was told the layout of every store. Without that, it would have spent longer finding the formats first.
- Each question ran once per condition, so individual times are noisy. The medians and the 95/99 paired comparison are the more reliable signal.

## Running it on your own sessions

You need `isess` indexing your sessions and an agent harness that can start fresh subagents. Then:

1. Write questions with the rules above, from sessions you pick at random, and keep the expected facts separate.
2. For each question, run one fresh agent with the isess brief and one with the grep brief (adjust the store paths to your machine). Have each write `{"session", "answer", "confidence"}` to a file.
3. Grade both answers against the expected facts with a third agent that doesn't know which tool produced which, and compute the metrics from the transcripts.
