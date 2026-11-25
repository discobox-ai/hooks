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
| [26-11-24-740](26-11-24-740-a-sessions-runtime-files-live-in-one-short-directory-keyed-by-a-digest.md) | A session's runtime files live in one short directory keyed by a digest | Proposed |
| [26-11-25-832](26-11-25-832-on-windows-the-daemon-reads-a-hooks-shebang-and-starts-its-interpreter.md) | On Windows, the daemon reads a hook's shebang and starts its interpreter | Proposed |
<!-- /repostd:adr-index -->
