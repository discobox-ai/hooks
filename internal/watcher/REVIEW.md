# Watcher Review Notes

- Mark a skipped path as reported only once its error was actually delivered on
  `Errors`. `sendError` drops an error when the buffer is full, and `New` queues
  every startup failure before anyone reads the channel; a path marked first and
  dropped after is never reported while it keeps failing.
- Keep per-path walk failures below the root non-fatal, and carry the skipped
  subtree's previous entries forward. Returning a walk error drops the whole
  rescan (no change is seen anywhere), and dropping the entries reports every
  file under an unreadable directory as deleted.
- Ignore directory size and mtime when diffing snapshots. Directory metadata
  can change independently of the watched files, causing false modifications
  when comparing against a persisted checkpoint.
- Scan the tree in `New` even when `InitialSnapshot` is set. When the first scan
  waited for the periodic resync, a hook file that was missing during discovery
  and restored before that resync matched the checkpoint, so the daemon never
  loaded it (#36).
- Wait for the expected path and change kind in permission-transition tests.
  A rescan can report the directory's mode change in a separate batch from
  a file creation or edit.
