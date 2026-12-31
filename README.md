# hooks

`hooks` is the standalone Discobox hook runner module.

It discovers hook definitions from `.discobox/hooks` at the Git repository root,
starts a session-scoped daemon on demand, watches file changes, runs matching
hooks with bounded parallelism, and persists hook status and run history through
the shared GORM DB path.

## Reading the changed files in a hook

`DISCOBOX_CHANGED_FILES_FILE` names a file with one changed path per line, and
`DISCOBOX_CHANGED_FILES_JSON_FILE` names a file with the same paths as a JSON
array. Read one of these files. Both are deleted when the hook ends.

```sh
while IFS= read -r path; do
  echo "checking $path"
done < "$DISCOBOX_CHANGED_FILES_FILE"
```

`DISCOBOX_CHANGED_FILES` and `DISCOBOX_CHANGED_FILES_JSON` also hold the list,
but only while it fits in the environment. A list of a few thousand files does
not fit on Linux or macOS. Both variables are then unset and
`DISCOBOX_CHANGED_FILES_OMITTED` is `1`.

A hook that reads the files, or that never reads the list, declares it in its
front matter:

```sh
# changed_files: file
```

Without this line, `discobox-hooks check` warns about a file hook that passed
while the variables were unset, and a pre-commit hook is not started.

## Using the module

The `discobox-hooks` CLI is in [`cmd/discobox-hooks`](cmd/discobox-hooks).
Programs that drive the daemon import [`pkg/client`](pkg/client) and
[`pkg/api`](pkg/api); [`pkg/hooks`](pkg/hooks) holds the hook model they share.
Programs that read a repository's hooks without the daemon, such as a check
that every hook's pattern still matches a file, use [`pkg/parser`](pkg/parser)
and `pkg/hooks`' pattern matching.

Design notes live in [`DESIGN.md`](DESIGN.md).
