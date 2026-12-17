# agentsweep

Find and kill processes left behind by AI coding agents on macOS (dev servers, watchers, etc. that outlive the agent).

A process is a candidate only if it is **orphaned (PPID 1)**, **listens on a TCP port or uses CPU**, and is **linked to an agent**. The link comes from agent env markers (e.g. `CLAUDECODE`) or from a snapshot file, never by guesswork. Default is a dry run.

## Build

    go build -o agentsweep .

## Usage

    agentsweep [snapshot] [flags]

    agentsweep              # dry run: list candidates
    agentsweep --kill       # SIGTERM, then SIGKILL after 3s: candidates, descendants, process group
    agentsweep snapshot     # record live agent-descended processes (run from cron/launchd while agents run)

Flags: `--kill`, `--cpu <pct>` (default 1.0, averaged over 2s), `--snapshot-file <path>` (default `~/.local/state/agentsweep/snapshot.json`), `--agent <name>` (extra agent executable, repeatable).

Built-in agent names: claude, codex, opencode, gemini, aider, cursor-agent.

## Limits

- `ps eww` cannot read the environment of SIP-protected binaries (`/bin/sh`, `/bin/sleep`), so those are only caught via the snapshot.
- Only the `claude` env markers were observed on a real process. The codex and opencode markers are unverified, and gemini, aider and cursor-agent have none (matched by command name or snapshot only).

## Test

    go build -o agentsweep . && ./test.sh

End-to-end with real processes, no mocks.
