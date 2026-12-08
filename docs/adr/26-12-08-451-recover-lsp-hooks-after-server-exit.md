# 26-12-08-451 — Recover LSP hooks after server exit

- **Status**: Accepted
- **Date**: 2026-12-08
- Accepted with #33

## Context

A language server can exit after initialization while the daemon still holds
its client and diagnostics. Issue #11 tracks recovery and the false success
that `check` can report against a stopped server. Issue #2 established that
an initial startup failure settles and can be retried with an explicit run.

## Decision

Observe loss of the stdio session. Discard the exited server's diagnostics
and keep the hook pending while attempting up to five replacements, with
delays of 1, 2, 4, 8 and 16 seconds. A server that stays initialized for at
least one minute resets the retry budget. Replacement initialization has a ten-second
deadline per attempt. Failed replacement initialization consumes an attempt.
First startup remains cancellable without a fixed initialization deadline, so
slow servers can initialize on first use.
An initial startup failure and exhausted recovery both settle as lifecycle
failures. An explicit run after either starts a new cycle.

Reopen previously tracked documents from disk and apply changes received during
recovery before releasing the startup pending marker. Then use the ordinary
diagnostics grace period. A caller's check timeout can end its wait while
recovery continues. Audit stream events show exits, scheduled retries and
terminal failures.

## Alternatives rejected

- Wait for the next file notification to discover an exit. Quiet worktrees
  could continue reporting success indefinitely.
- Retry indefinitely or reset the budget on every successful initialization.
  A server that repeatedly crashes after initializing would never let checks
  settle.
- Report failure as settled between retries. This makes the outcome depend on
  when a caller checks relative to the retry timer.

## Consequences

One crash may delay checks while a replacement starts. Recovery uses the
existing diagnostic and status storage without a schema change.

## Deferred

Additional workspace notifications will be considered when a specific
language server needs a documented protocol capability.
