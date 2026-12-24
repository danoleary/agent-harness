---
name: tdd
description: Implement a ticket test-first in this Go repo (red → green → refactor), ending in one commit that passes `make check`. Use when the harness implementation stage invokes /tdd.
---

# /tdd — implement a ticket test-first

You are implementing one ticket in the agent harness's own Go codebase. The
prompt around this skill tells you the ticket, the worktree and the branch.

## Before writing code

1. Read the ticket. Restate, in two or three sentences, the behaviour that will
   be different when you are done. If the ticket names an issue that already
   looks fixed on `main`, say so and stop: that is a legitimate outcome. Find
   the `origin/main` commit that fixes it, commit nothing, and write
   `/findings/resolved.json` as `{"commit": "<sha>", "reason": "<why>"}`. The
   harness checks that commit is on `origin/main` and hands the ticket to a
   human to close rather than failing the run (ADR-0052).
   If the ticket's premise is false or it needs a decision you cannot make,
   do not record that in an empty handoff commit: write
   `/findings/blocked.json` with a `reason` and `questions`, and the harness
   comments them on the ticket and labels it blocked. If the work needs a
   further ticket, such as a split's second half, list it in that file's
   `follow_ups` and still commit your handoff (ADR-0070).
   A ticket that came from a retrospective finding carries a line, just above
   its `_Surfaced during …_` footer, naming the build that observed it:
   `Observed by agent-harness <version> (<sha>)`. Run
   `git log <sha>..origin/main -- <the files that own the behaviour>` before
   tracing the reported behaviour: a later commit there may already have
   changed it, and then you can say plainly whether the bug is fixed rather than
   hedge about which binary the run used. A `dev` version or `unknown commit`
   means a from-source build; fall back to the finding's date.
   When the ticket names a file, function, prompt block or config key that a
   quick grep of the worktree cannot find, treat it as absent rather than
   searching further: the finding may have described a proposed mechanism as
   an existing one. Build the change on what does exist, and say in your
   summary which named mechanism you could not find (#553).
2. Read `CONTEXT.md` and use its terms (Stage, Gate, Lease, Landing,
   Disposition, …) in names, comments and commit messages.
3. Find the module that owns the behaviour and its `_test.go`. Follow the
   existing test style there — table tests, fakes over mocks, the port
   interfaces in `internal/hostio` and friends — rather than inventing a new one.
   Build a test's run log with `runlogtest.New` (or `runlogtest.Quiet` on one
   you opened), never a bare `runlog.New`: a bare one narrates to the test
   binary's stdout, and a red package then prints every passing test's canned
   `--- FAIL:` gate tails beside the real failure (#460).
4. If the ticket describes a concrete incident or reproducing scenario (specific
   events, timestamps, IDs, inputs), plan a test that replays that scenario's
   actual data — not a tidied-up fixture — and asserts the incident no longer
   happens. It is in addition to any test the ticket names, and it is your first
   Red test. If the ticket lists several candidate fixes, check the one you chose
   against that replayed scenario before you commit: a fix that passes the
   requested test can still leave one of the incident's own data points on the
   wrong side of the boundary it relies on. Arguing in your summary that the fix
   covers the scenario is not a substitute for the test.
5. Read the repo guards below. `make check` rejects code that breaks them, and
   finding that out after the code is written costs a rewrite and a full re-run.

## Repo guards `make check` enforces

- **No raw `exec.Command` for docker, `gh` or a git remote op** (`fetch`, `push`,
  `clone`, `ls-remote`, `pull`) outside `internal/proc` — `check-exec`
  (`scripts/check-exec-command.sh`). Call `proc.Run`, `proc.Output`,
  `proc.CombinedOutput` and their `InDir`/`WithInput` variants with a timeout, so a
  hung daemon or remote fails fast instead of wedging the run (BEH-386). If the
  variant you need (stdin, dir, env, …) is missing, add it to `internal/proc` with
  a test rather than bypassing it. A deliberately unbounded call carries an
  inline `// allow-unbounded-exec: <reason>` on the call line.
- **Every bash-shebang script (`scripts/*.sh` and any other) must run under
  macOS bash 3.2** — `check-bash3` (`scripts/check-bash3-compat.sh`): no
  `declare -A`, namerefs (`declare -n`), `${var,,}`/`${var^^}` or
  `mapfile`/`readarray`.
- **awk in `scripts/*.sh` and `install.sh` must run under mawk (the sandbox),
  BWK awk (macOS) and gawk (CI)** — `check-awk` (`scripts/check-awk-portability.sh`):
  no regex interval expressions (`{n}`, `{n,m}`; mawk silently never matches them,
  so repeat the atom or use `?`) and no `gensub`, `asort`/`asorti` or `strftime`.
- **A `scripts/test-*.sh` that runs `git init` or `git clone` must source
  `scripts/lib/scratch-git.sh`** (and build the repo with `scratch_git_repo`) —
  `check-script-git` (`scripts/check-script-test-git-config.sh`). The helper
  cuts git off from the operator's global config, which may sign commits; the
  sandbox has none, so nothing else sees the difference (#166).
- **Every `go build`/`test`/`run`/`install` in a Makefile keeps
  `-buildvcs=false`**, on one line — `check-buildvcs` (`scripts/check-buildvcs.sh`).
  Without it go aborts inside a linked worktree.
- **Two ADRs can't share a number, and every `ADR-NNNN` reference (Go comment or
  Markdown) or `adr/NNNN-<slug>.md` link must name an existing file, and
  every ADR has a line in the index, `docs/adr/README.md`, in ascending
  order** — `check-adr` (`scripts/check-adr-numbers.sh`); see Finish.
  The scan covers comments in `_test.go` files too, against the real
  `docs/adr/`: a test fixture's made-up ADR number written as `ADR-` plus
  digits reds the gate, so write it without the hyphen (`ADR 0064`,
  `0064-x.md`). Go string literals are not scanned (#386).
- **Every relative link in a `.md` on `install.sh`'s `DOCS` list (the README,
  `docs/DESIGN.md`, …), resolved from that doc's own directory, must name a
  file on that list** (not a directory, not a path outside the bundle), and
  every doc on that list must exist — `check-bundle-links`
  (`scripts/check-bundle-links.sh`). The installed docs sit beside only each
  other; link anything else, an ADR included, by its `https://github.com/...`
  URL or add it to `DOCS`.
- **No pipe into `grep -q` in a script that sets pipefail** —
  `check-pipefail-grep` (`scripts/check-pipefail-grep.sh`). grep quits on its
  first match, the writer takes SIGPIPE, and the pipeline reads the match as a
  miss, intermittently (#177, #273). Match a here-string instead:
  `grep -q PATTERN <<< "$var"`.
- **CI runs `make check` itself, never its sub-targets one by one** — `check-ci`
  (`scripts/check-ci-runs-check.sh`); wire a new guard into `check:` only, and
  add a line for it to this list (`internal/docs` fails the gate otherwise).
- **Every flag the sandbox launcher passes to `claude` must be one the pinned
  CLI declares** (Dockerfile.base `CLAUDE_VERSION`). The check is
  `internal/sandbox/cli_flags_test.go`, which skips where `claude` isn't on PATH,
  so only the sandbox runs it (#261). When you change the Claude CLI argv or
  settings, look the flag up in `claude --help` in the sandbox first. For
  inline `--settings` JSON, run `claude --settings '<json>' --help`: it exits 1
  on a value it can't parse. The session hooks' exact `--settings` JSON is
  `internal/sandbox/testdata/session-settings.json`; after a hook change,
  refresh it with `-update` and run the CLI on it as
  `docs/how-to/sandbox-image.md` §Checking a hook change against the pinned CLI
  shows. Never write a scratch `_test.go` into a package to print it: the
  commit step is `git add -A` (#437). To read the CLI's own code, search the binary for
  a fixed string as `docs/how-to/sandbox-image.md` §Searching the bundled
  Claude CLI shows; a `.{N}literal` context regex on it runs for minutes (#310).
  The CLI also defines the stream-json events the harness parses
  (`internal/stream`). When a change makes the harness branch on a field's
  value (event type, status, error class, flag), search the binary the same
  way for where that field is set. List every value it can take and every
  companion field that changes its meaning, and add a negative test for each
  value that must not match. A ticket's sample line is one instance, not the
  schema: the same status can mean a different thing beside another flag
  (#413).
- A changed `scripts/<name>.sh` that has a sibling `scripts/test-<name>.sh` must
  change that test too (CI checks this), and `check-scripts` runs every
  `scripts/test-*.sh`.
- `example/.agent-harness/` is loaded by the test suite; keep it valid if you
  change the config schema, and update `docs/reference/config.md` alongside it.
- A new env setting goes in `internal/config/config.go`,
  `docs/reference/env.md` and `.env.example`. The scaffold copy,
  `internal/scaffold/templates/env.example`, is drift-checked against it.
- A new or changed operator-facing message (an error, a `⚠` warning, a run-log
  narration line) gets its row added or updated in `docs/reference/errors.md`:
  the stable message fragment, its cause and the fix. That file is the
  catalogue of what an operator meets, and review counts a missing row as a
  docs gap (#283). `internal/docs` fails the gate on a `"⚠ …"` literal under
  `internal/` whose fixed text is missing from that page (#300).

## The loop

Repeat per behaviour, smallest first:

1. **Red.** Write one test that states the behaviour through the module's public
   interface. Run `go test ./internal/<pkg>/ -run <TestName>` and see it fail
   for the reason you expect.
2. **Green.** Write the least code that passes it.
3. **Refactor.** Remove duplication you just created; keep the tests green.

Test behaviour, not implementation: a test that has to change when you rename a
private helper is testing the wrong thing.

## Finish

Commit before the full gate, not after it. A session that runs out of time
inside `make check` with nothing committed leaves no handoff commit, and the
harness has to spend a whole extra cycle recovering the diff (#224).

1. Update docs the change makes stale (README, `docs/DESIGN.md`, an ADR, and
   the `docs/reference/` page for a key, variable, command or message you
   added or changed: `config.md`, `env.md`, `cli.md`, `errors.md`), and any
   `docs/how-to/` page that describes the behaviour you changed. Grep
   `docs/how-to/` for the loop, stage or command name the diff touches, e.g.
   `pr-doctor`, `github_prs`, `conflict`: #439 changed pr-doctor's conflict
   strategy and left `fix-open-prs.md`'s table of strategies stale (#443).
   Before numbering a new ADR, check `origin/main`'s `docs/adr/`, not local
   main, and expect a sibling branch may take the same number. The harness
   fetched `origin/main` before the session started; the sandbox has no network
   and no credentials, so do not run `git fetch` (#364).
   A number the ticket gives a new ADR is a guess from when it was drafted: use
   the next free one anyway, and say in the commit body which number shipped.
   Append the new ADR's line to the end of `docs/adr/README.md`: a sibling that
   took the same number then conflicts with yours there (ADR-0034), and
   `make check` (`scripts/check-adr-numbers.sh`) fails on a collision as the
   backstop. `origin/main` is read-only: do not rebase or merge it into
   the branch, even if main has moved. The harness rebases it before push and
   resolves conflicts in its own session.
2. Check that each new call site's wiring has a test. A session that tests a
   new helper on its own and wires it in afterwards never sees a red test for
   the wiring, and the wiring is usually the change that closes the ticket.
   For each place the diff wires new code into an existing path (a call
   wrapped, a value passed through, a condition added), first copy the file
   aside with `cp <file> /tmp/<name>.bak`, then revert just that line, for
   example with a `sed -i` on the call site, and run the owning package's
   tests as their own Bash call. At least one must fail. A compile error
   (`[build failed]`, `declared and not used`, `imported and not used`) is
   not a failing test and proves nothing: no test ran. Revert the line in a
   way that still compiles. In Go, keep any variable or import the line used
   referenced: replace `v = new` with `v, _ = old, new` or add `_ = new`, and
   replace a condition term with `true`/`false` rather than deleting it. Then
   read the `--- FAIL: TestName` line, not the package's `FAIL`, as the red
   (#452). Then restore the line
   with `cp /tmp/<name>.bak <file>` and check `git diff` shows it back. Do not
   restore with `git checkout` or `git restore`: the file is not committed
   yet, so they would discard its whole uncommitted implementation, not just
   the reverted line, and the sandbox blocks `git checkout -p` (ADR-0059,
   #434). If none failed, write a test through that path's
   public interface, one that runs the wiring itself and not the helper, and
   see it go red with the line reverted. Review found this gap after the fact
   three times, each costing a second commit: the retry conditions in
   `verify.ReviewGateRetry` (#111), the hand-off of `cfg.ShmSize` to the argv
   builders (#313) and the Pipelines' `Run` wrapping Fix in the run lock (#416).
3. Run `go test` and `go vet` on the packages the diff touches, then
   `gofmt -l .`, each as its own Bash call with nothing appended. All must be
   clean.
4. Make ONE commit on the branch the prompt names. Subject: an imperative
   sentence describing the behaviour, ending with the ticket reference, e.g.
   `Give the ticket claim one owner: a per-run lease (#25)`. The body says why.
   There is no release-notes file; do not create a CHANGELOG.
   `.github/workflows/release.yml` publishes each release with
   `gh release create --generate-notes`, which lists the merged PRs by title,
   and the harness opens the PR (title from the ticket, body listing your
   commit subjects); the PR is squash-merged, which carries your commit body
   onto `main`. So a ticket's "Release notes:" item is met by a sentence in
   the commit body saying what changes for the operator.
5. Run `make check` as its own Bash call with nothing appended. Fold any fix it
   needs into that commit with `git commit --amend`, never a second commit.
6. If `make check` fails only in a package the diff didn't touch, re-run that
   package alone: `go test -count=1 ./internal/<pkg>/`. If it passes, note it
   in your summary as a suspected load flake and stop: do not re-run the full
   `make check`. It can take as long as the first run, and the harness re-gates
   host-side after the session anyway. If it fails alone too, treat it as real.
