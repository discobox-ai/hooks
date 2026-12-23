# Architecture Decision Records

Nygard-style ADRs: the decision, its context, and the alternatives rejected,
following the discobox-ai/repostd standard. An ADR's ID is `YY-MM-DD-RRR`: the
date it was written plus three random digits.

- Write one only when a plausible alternative was rejected for a non-obvious
  reason, or something was deferred with a condition for revisiting it.
- Land it as `Proposed` before implementation; flipping it to `Accepted` is
  the decision gate.
- Amend while nothing has shipped against it; supersede after.
- ADRs are history. `DESIGN.md` is current state.

## Index

<!-- repostd:adr-index -->
| ADR | Title | Status |
|---|---|---|
| [26-11-24-740](26-11-24-740-a-sessions-runtime-files-live-in-one-short-directory-keyed-by-a-digest.md) | A session's runtime files live in one short directory keyed by a digest | Accepted |
| [26-11-24-767](26-11-24-767-run-git-pre-commit-hooks-through-the-resolved-session-daemon.md) | Run Git pre-commit hooks through the committer's resolved session daemon, as a synchronous gate outside the file-hook queue | Accepted |
| [26-11-25-832](26-11-25-832-on-windows-hooks-are-powershell-scripts-and-each-platform-ignores-the-others.md) | On Windows, hooks are PowerShell scripts, and each platform ignores the other's | Accepted |
| [26-12-08-451](26-12-08-451-recover-lsp-hooks-after-server-exit.md) | Recover LSP hooks after server exit | Accepted |
| [26-12-22-318](26-12-22-318-hooks-read-the-changed-file-list-from-a-file.md) | Hooks read the changed file list from a file, and lists too large for the environment are left out of it | Accepted |
<!-- /repostd:adr-index -->
