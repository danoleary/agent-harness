# ADR-0086: A resolution that touches a lockfile is installed with post_create before it is gated

- Status: Accepted
- Date: 2026-12-24

## Context

A dependency-upgrade PR that is merged against a `main` that also changed
dependencies usually conflicts in the package manager's lockfile. The
conflict-resolution session (RebaseFix) runs where it cannot reach the package
registry, and its prompt says so. A lockfile-only install and a frozen offline
install both failed there on missing registry metadata. So in #514 the session
wrote a throwaway YAML merge script, spliced entries from both sides, rewrote
peer-suffixed keys, and committed a lockfile that no tool had verified.

The offline install also left `node_modules` half-updated. The worktree had been
provisioned at the PR's head, and nothing ran `post_create` again after the
resolution, so the host re-gate ran on a dependency tree that did not match the
committed lockfile. That happened on every path that re-gates a resolution: the
session's, the host-side replay (#403), the replay of a saved resolution (#479)
and the re-gate of a saved resolution at the same head (#252).

ADR-0002's 2026-11-07 amendment says the sandbox can reach the registry, as
`post_create` does. That holds for the container `post_create` runs in, but not
for the session in this incident.

## Decision

**The harness runs `post_create` again over a resolution before any Gate when a
conflicted path is a lockfile, or when the resolution changed one since the tip
the worktree was provisioned at. If that install fails, or leaves the tree
dirty, nothing is pushed. The session is told to take one side of a conflicted
lockfile whole and leave the install to the harness, not to hand-merge it.**

- **What counts as a lockfile.** A path whose base name is one a package manager
  generates: `pnpm-lock.yaml`, `package-lock.json`, `yarn.lock`, `go.sum`,
  `Cargo.lock`, `uv.lock` and the others `depcheck.Lockfiles` lists, at any
  depth.
- **Where.** `fix.Env.Reinstall`, called by the re-gate every resolution goes
  through and by the PR loop's re-gate of a saved resolution. The run is
  labelled `prep-resolution`.
- **The verdict.** A Consumer's `post_create` should be lockfile-frozen
  (`pnpm install --frozen-lockfile`, `uv sync --frozen`), and `init` scaffolds
  it that way. A frozen install refuses a lockfile its manifests do not match,
  so its exit code is the check that a hand-merged lockfile never got. An
  install that regenerates instead rewrites the lockfile, and the dirty tree
  fails the run. In both cases the resolution is not saved as one, so the next
  run resolves again rather than re-gate the same lockfile.
- **The prompt.** When a conflicted path is a lockfile, both RebaseFix variants
  say to resolve the manifests by hand, then take origin/main's side or the
  branch's whole (`git checkout origin/main -- <lockfile>`, or `_premerge` in a
  replay and `HEAD` in a merge), not run an install, and name the side in the
  commit message. The prompt names the `post_create` the harness runs. With no
  `post_create`, it says that CI is the first tool to read the lockfile.

## Consequences

- The Gates over a resolution run on the dependencies its committed lockfile
  locks, not on what the PR's head or an offline install left.
- A lockfile no tool verified no longer ships. A dependency PR whose lockfile
  must be regenerated against both sides now stops with nothing pushed and a
  run-log line that says a human must regenerate it with a registry. Before,
  it shipped a hand-spliced lockfile.
- The harness does not regenerate a lockfile itself. `post_create` is the only
  install command it knows, and committing what it writes would ship a file no
  session or review read. Giving the resolution session registry egress, or a
  separate regeneration command, is a later decision.
- A `post_create` that fails for another reason, such as a registry outage, now
  holds back a resolution that touches a lockfile. Elsewhere it is still only a
  warning.
- In the PR loop, a lockfile that `post_create` rewrote is left uncommitted in
  the worktree. It is saved as the recovery checkpoint the next attempt starts
  from, unverified, as any session's uncommitted work is (#246).
