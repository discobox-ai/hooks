# Parser Review Notes

- Keep this package focused on hook file discovery, parsing, normalization, and
  validation. Do not add daemon, runner, DB, or socket behavior here.
- Preserve Discobot-compatible front matter delimiter support: `---`, `#---`,
  and `//---`.
- Keep `.discobox/hooks` repository-root relative; parser APIs should accept an
  explicit root/path instead of discovering process-global state implicitly.
- Return precise validation errors that include the hook path and field when
  possible.
- Do not fail when the hooks directory is absent; return an empty hook list.
- Keep native AI execution out of the parser. Parse compatibility fields, but let
  execution packages decide how unsupported engines are handled.
- Preserve stable filename-derived IDs. Changing ID normalization is a data
  migration concern because status and run history reference hook IDs.
- On every `discobox-ai/x` bump, diff `frontmatter`'s `idExtensions` between
  the two revisions, and put each change in `DESIGN.md` (IDs) and in the
  `TestNormalizeID` contract list. The ID rule lives in that library, so a bump
  can rename hooks without a line of this package changing. The `.ps1` bump
  also brought `.cmd`, `.bat`, `.yaml` and `.yml` without anyone asking for them.
- Update `DESIGN.md` whenever the accepted hook file format changes.
