# Hooks Review Notes

- Keep `pkg/` free of `internal/` imports, so nothing exported there names an
  internal type that programs outside this module cannot use.
  `TestPublicPackagesImportNothingInternal` guards it. It was broken once by
  `pkg/api/model` exposing `internal/models.Status` when the packages moved
  into `pkg/` and `internal/` (#4).
- Keep hook pattern semantics in `pkg/hooks` (`MatchPattern`,
  `Hook.MatchesPath`) and have `internal/matcher` call them. Programs outside
  the module check their hooks' patterns through them, and a second copy would
  let those checks drift from what the daemon runs.
- Keep this module standalone. Do not import server internals, control-plane DTOs,
  or Discobot `harness-go` packages.
- Preserve session scoping: one daemon/socket/database namespace per session.
- Keep daemon-owned DB writes authoritative. CLI commands should use the Unix
  socket API for mutations.
- Use `gormdb` for DB opening and keep migrations/models compatible with SQLite
  first.
- Enforce the daemon's parallelism limit when launching queued hooks. Block new
  queue launches after a queued hook fails. Hooks already in flight may finish.
- Run Git pre-commit gates (`trigger: pre-commit`) serially outside the queue.
  A gate can start at capacity and counts toward the limit while running.
  Keep gate runs out of `FinishRun` so they cannot block, unblock, consume or
  requeue work that runs against the working tree.
- Treat `.discobox/hooks` as repository-root relative. Resolve and validate the
  Git root before discovery or watching.
- Respect Git ignored files before matching hooks.
- Keep native AI execution out of the initial implementation. AI behavior should
  be represented as script hooks calling external tools.
- Avoid shell-side database mutation for generated Git hooks; route through the
  CLI/daemon.
- Keep audit event docs current. `api.KnownEventTypes` is the user-facing event
  catalog for `discobox-hooks events --list-types`; add every new production
  `recordEvent`/`hook_events` type there with a description. The
  `TestKnownEventTypesDocumentProductionEvents` CLI test guards daemon/store
  event literals.
- Update `DESIGN.md` for architecture or data model changes. It describes
  current behaviour only; plans and open questions belong in issues.
- Resolve only the Git root for pre-commit hook installation and removal.
  Socket validation during the #27 rebase blocked both operations when the
  runtime path was too long.
- Give a hook no unbounded value in one environment variable or argument. Linux
  refuses to start a process with an entry over 131,071 bytes, and the failed
  run's files go back to the queue, so the session stays stuck (#34).
