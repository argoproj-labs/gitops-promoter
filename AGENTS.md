# Instructions for AI agents

- Project conventions, build and test commands: `.github/copilot-instructions.md`.
- `INVARIANTS.md` lists the properties the promotion controllers must keep and which are currently
  violated. Read it before changing `internal/controller/`, `internal/git/` or `internal/scms/`.
  A change that touches an invariant needs a spec that fails when the invariant is broken, and the
  status tables in `INVARIANTS.md` are updated in the same pull request.
