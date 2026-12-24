package git

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/danoleary/agent-harness/internal/proc"
)

// BaseRef is the base every ticket branch is cut from, measured against and
// replayed onto: the integration branch as the checkout last fetched it.
const BaseRef = "origin/main"

// Checkout is the Consumer's primary checkout on the host: the directory the
// harness clones nothing into and mutates nothing in, but reads history from,
// fetches origin/main into, pushes branches out of, and hangs every ticket's
// worktree off. It binds the two values that used to travel as the first two
// thirds of the (herdPath, branchPrefix, slug) triple, so nothing below has to
// thread them again.
//
// It carries the package's one seam (see [runners]). [Open] builds the
// production Checkout; a test builds one over fakes and gets every operation in
// the package — including the mutating remote ones — without a remote.
type Checkout struct {
	path         string
	branchPrefix string
	runners
}

// Open binds the Consumer's checkout and its configured branch prefix (ADR-0008)
// to the real git binary, the real clock and the real sleeper.
func Open(path, branchPrefix string) Checkout {
	return Checkout{path: path, branchPrefix: branchPrefix, runners: execRunners()}
}

// WithoutRemoteRetry is the Checkout with every remote op (fetch, push) tried
// once: a failure is returned at once instead of being retried under the
// multi-minute backoff budget. It is for a test's local origin, which has no
// transient failures to ride out, so a test can exercise a failed fetch or push
// outside this package without waiting out the real budget (#254). Production
// never calls it.
func (c Checkout) WithoutRemoteRetry() Checkout {
	c.once = true
	return c
}

// ShowOnBase is the content of path, relative to the repository root, as
// origin/main holds it: `git show origin/main:<path>`. It reads the ref the last
// fetch left; it does not fetch.
func (c Checkout) ShowOnBase(path string) ([]byte, error) {
	out, err := c.output("git", "-C", c.path, "show", BaseRef+":"+path)
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(bytes.TrimSpace(exit.Stderr)) > 0 {
			return nil, fmt.Errorf("%w: %s", err, bytes.TrimSpace(exit.Stderr))
		}
		return nil, err
	}
	return out, nil
}

// WithRepoHooks is the Checkout with host git reading the repository's hooks and
// core.fsmonitor as the repository configures them, without [HostArgs]. It is for
// a test that makes git fail through a hook (gittest's InTheWayOfReplay); a
// production Checkout never has it, since any hook in the Consumer checkout may be
// one a sandbox session wrote (#332).
func (c Checkout) WithRepoHooks() Checkout {
	raw := repoConfigRunners()
	c.run, c.output, c.combined, c.pipe = raw.run, raw.output, raw.combined, raw.pipe
	return c
}

// Worktree names the worktree the harness creates for one ticket slug. It is a
// pure naming operation — the worktree need not exist yet (that is [Worktree.Create])
// and none of git runs here.
func (c Checkout) Worktree(slug string) Worktree {
	return Worktree{
		repo:    c.path,
		branch:  c.branchPrefix + "/" + slug,
		path:    filepath.Join(c.path, ".claude", "worktrees", slug),
		runners: c.runners,
	}
}

// WorktreeOn names a worktree for a branch the harness did not name — an open PR's
// head branch, which the PR loop fixes in place (ADR-0019). The path is keyed by
// slug like every other worktree; only the branch differs from [Checkout.Worktree].
func (c Checkout) WorktreeOn(slug, branch string) Worktree {
	wt := c.Worktree(slug)
	wt.branch = branch
	return wt
}

// Worktree is one ticket's worktree and the canonical branch checked out in it:
// the harness's central noun. It holds the three strings every git operation in
// the harness needs — the Consumer checkout it hangs off, the branch
// `<branchPrefix>/<slug>`, and the worktree's host path — so a caller names the
// ticket once and never re-derives them.
//
// Which of the three an operation uses is a fact about git, not about the caller:
// reads of the branch ref and both pushes run against the shared `.git` from the
// main checkout (the sandbox commits into it through the bind mount, so the ref
// and its objects are visible there), while reads and mutations of the working
// tree run against the worktree path, whose absolute `.git` pointer resolves on
// the host via the real-path mount (ADR-0002). Both are now internal detail.
//
// A Worktree is a value: copying one is free and safe, and [Checkout.Worktree]
// mints them on demand.
type Worktree struct {
	repo   string // the Consumer's primary checkout
	branch string // <branchPrefix>/<slug>
	path   string // <repo>/.claude/worktrees/<slug>
	runners
}

// Path is the host path of the worktree. Callers that must hand the path to
// something outside this package — a bind mount, a container's working dir —
// read it here; nothing inside the package needs it any more.
func (w Worktree) Path() string { return w.path }

// Branch is the canonical feature branch the harness creates for this ticket:
// the Consumer's configured branch prefix joined to the slug (ADR-0008/BEH-636).
// The harness owns this branch host-side and keys verify/push/PR/dispatch-guards
// off it, so the prefix is no longer the hardcoded "feat" — a Consumer that sets
// branch_prefix = "fix" gets `fix/<slug>`.
func (w Worktree) Branch() string { return w.branch }

// Exists reports whether the worktree directory is on disk — the implementation
// stage's "already provisioned?" check and the review stage's precondition
// ("run `implementation <ticket>` first").
func (w Worktree) Exists() bool {
	_, err := os.Stat(w.path)
	return err == nil
}

// Create creates the feature worktree + canonical branch host-side
// (ADR-0008/BEH-636), retiring the old coupling where the sandbox agent ran the
// Consumer's `new-worktree.sh` and the host depended on its output. It adds a
// `git worktree add -b <branchPrefix>/<slug>` at the worktree path, based on the
// freshly-fetched origin/main (falling back to local `main` when the remote-
// tracking ref doesn't resolve). Toolchain provisioning inside the created
// worktree is the Consumer's `post_create` hook, run separately by the caller —
// this does pure git only, so it is language-agnostic.
func (w Worktree) Create() error {
	// Resumed-branch case (BEH-554): the branch already exists from a prior session
	// but its worktree dir was torn down. Re-attach a worktree to it (no `-b`, which
	// would fail "branch already exists") so the prior work is preserved. It still
	// refreshes origin/main: the session is told the host fetched it and not to
	// fetch it itself (#364).
	if w.run("git", "-C", w.repo, "rev-parse", "--verify", "-q", "refs/heads/"+w.branch) == nil {
		_ = w.freshBase()
		return w.run("git", "-C", w.repo, "worktree", "add", w.path, w.branch)
	}
	return w.run("git", "-C", w.repo, "worktree", "add", "-b", w.branch, w.path, w.freshBase())
}

// CreateFresh is [Worktree.Create] with no resume path: it cuts the branch from
// current origin/main even when a local branch of that name already exists, so a
// failed attempt's commits never come back (ADR-0040, decision 3). Like
// CheckoutRemote it drops a worktree a previous run left at the path, unforced —
// one still holding uncommitted work makes git refuse and the caller fail — and
// adds the new one with -B, which resets the old branch rather than reusing it.
func (w Worktree) CreateFresh() error {
	base := w.freshBase()
	if w.Exists() {
		if err := w.Remove(); err != nil {
			return fmt.Errorf("remove the previous worktree at %s: %w", w.path, err)
		}
	}
	return w.run("git", "-C", w.repo, "worktree", "add", "-B", w.branch, w.path, base)
}

// freshBase refreshes origin/main and names the ref a new branch is cut from:
// origin/main, or local `main` when the remote-tracking ref doesn't resolve. The
// refresh is best-effort — an offline/blipping remote just means we branch off
// whatever ref we already have.
func (w Worktree) freshBase() string {
	_ = w.run("git", "-C", w.repo, "fetch", "-q", "origin", "main")
	if w.run("git", "-C", w.repo, "rev-parse", "--verify", "-q", "refs/remotes/origin/main") == nil {
		return "refs/remotes/origin/main"
	}
	return "main"
}

// CheckoutRemote checks the worktree out on its branch's tip as origin has it — the
// PR loop's starting point, where the branch already exists on the remote and the
// local copy (if any) may be stale. It fetches the branch into its remote-tracking
// ref (retried against transient blips, like every remote op), drops a worktree a
// previous run left at the path, and adds the worktree with -B so a local branch of
// the same name is reset to the fetched tip rather than reused. Dropping the old
// worktree is not forced: one still holding uncommitted work makes git refuse, and
// the caller fails rather than discard it.
//
// The one local branch it reuses is a recovery checkpoint on origin's tip: a
// previous run's session left uncommitted work, and the run saved it with
// [Worktree.Checkpoint] (#246). The worktree is then added on the local branch as
// it stands, and the Resumed it returns names the checkpoint and origin's tip under
// it. A checkpoint origin's tip has moved past is cut from a head that is gone, so
// the branch is reset as usual.
//
// A refusal after the fetch — a worktree holding uncommitted work, a locked one,
// the branch held by another worktree — is the host's local state, not the
// remote's, and comes back as a [*LocalStateError] (#247).
func (w Worktree) CheckoutRemote() (Resumed, error) {
	tracking := "refs/remotes/origin/" + w.branch
	if err := w.withRetry(func() error {
		return w.run("git", "-C", w.repo, "fetch", "-q", "origin", "+refs/heads/"+w.branch+":"+tracking)
	}); err != nil {
		return Resumed{}, fmt.Errorf("fetch %s: %w", w.branch, err)
	}
	if w.Exists() {
		if err := w.Remove(); err != nil {
			return Resumed{}, &LocalStateError{Path: w.path, Op: "remove the previous worktree", Err: err}
		}
	}
	resumed := w.checkpointOn(tracking)
	args := []string{"-C", w.repo, "worktree", "add", "-B", w.branch, w.path, tracking}
	if resumed.Checkpoint != "" {
		args = []string{"-C", w.repo, "worktree", "add", w.path, w.branch}
	}
	if err := w.run("git", args...); err != nil {
		return Resumed{}, &LocalStateError{Path: w.path, Op: "add the worktree on " + w.branch, Err: err}
	}
	return resumed, nil
}

// Resumed is the recovery checkpoint [Worktree.CheckoutRemote] started the
// worktree from instead of origin's tip (#246). The zero value is a checkout at
// origin's tip.
type Resumed struct {
	// Checkpoint is the local branch's tip: a harness recovery checkpoint commit.
	Checkpoint string
	// Base is origin's tip, which the checkpoint sits on.
	Base string
}

// checkpointOn is the local branch as a Resumed when its tip is a recovery
// checkpoint with tracking's tip strictly behind it, or the zero value. Any git
// failure reads as no checkpoint: the checkout then starts from origin's tip.
func (w Worktree) checkpointOn(tracking string) Resumed {
	tip, err := w.output("git", "-C", w.repo, "log", "-1", "--format=%H %s", "refs/heads/"+w.branch, "--")
	if err != nil {
		return Resumed{}
	}
	sha, subject, _ := strings.Cut(strings.TrimSpace(string(tip)), " ")
	if !IsCheckpoint(subject) {
		return Resumed{}
	}
	out, err := w.output("git", "-C", w.repo, "rev-parse", "--verify", "-q", tracking)
	base := strings.TrimSpace(string(out))
	// A checkpoint origin already has is no unpushed work: the ticket loop pushes a
	// branch whose tip is a checkpoint, and is-ancestor holds for a commit itself.
	if err != nil || base == sha || w.run("git", "-C", w.repo, "merge-base", "--is-ancestor", tracking, sha) != nil {
		return Resumed{}
	}
	return Resumed{Checkpoint: sha, Base: base}
}

// LocalStateError is a checkout git refused because of local state on the host —
// the worktree at Path holds uncommitted work or is locked, or another worktree
// holds the branch — rather than anything the remote did (#247). Retrying cannot
// clear it and no session caused it: someone has to look at the worktree.
type LocalStateError struct {
	// Path is the worktree the checkout was for.
	Path string
	// Op is the step git refused.
	Op string
	// Err is git's own error.
	Err error
}

func (e *LocalStateError) Error() string {
	return fmt.Sprintf("worktree %s: %s: %v", e.Path, e.Op, e.Err)
}

func (e *LocalStateError) Unwrap() error { return e.Err }

// Remove tears down the worktree at `.claude/worktrees/<slug>` from the main
// checkout. The real-path bind mount (ADR-0002) makes the worktree's absolute
// `.git` pointer resolve on the host, so no throwaway container is needed. It is
// deliberately not forced: if the worktree still holds uncommitted work, git
// refuses and the harness keeps it (a recoverable artifact) rather than nuking
// unpushed changes.
func (w Worktree) Remove() error {
	return w.run("git", "-C", w.repo, "worktree", "remove", w.path)
}

// Discard removes the worktree and deletes its branch, so the next [Worktree.Create]
// cuts a fresh branch from the then-current origin/main instead of re-attaching
// this one at the base it was cut from (#125). It refuses a branch carrying commits
// ahead of origin/main, and, like Remove, a worktree with uncommitted work: it is
// for a worktree no session has touched.
func (w Worktree) Discard() error {
	if n := w.CommitsAhead(); n > 0 {
		return fmt.Errorf("%s carries %d commit(s) ahead of origin/main — not discarding it", w.branch, n)
	}
	if w.Exists() {
		if err := w.Remove(); err != nil {
			return err
		}
	}
	return w.run("git", "-C", w.repo, "branch", "-D", w.branch)
}

// FastForward moves a reused worktree that holds no work onto current origin/main
// (#334). A branch with nothing ahead of origin/main and a clean tree has nothing to
// preserve, yet left alone it sits on the base it was cut from however far main has
// moved since: the session reads superseded code and the base gate speaks for a
// commit main has left behind. It refreshes origin/main (best-effort, like
// [Worktree.Create]) and resets the worktree onto it — `reset --hard`, not a merge,
// for the linked-worktree reason [Worktree.Rebase] gives (BEH-618).
//
// It returns the commits it moved from and to, or two empty strings when it left
// the worktree alone: already current, commits ahead, or uncommitted work.
func (w Worktree) FastForward() (from, to string, err error) {
	// Count what the reset would move — the worktree's HEAD, not the branch ref
	// [Worktree.CommitsAhead] reads — and read a failed count as work to keep, not
	// as zero: a guess here is a `reset --hard` over someone's commits.
	base := w.freshBase()
	if base != "refs/remotes/origin/main" || !w.Clean() {
		return "", "", nil
	}
	ahead, err := w.output("git", "-C", w.path, "rev-list", "--count", base+"..HEAD")
	if err != nil || strings.TrimSpace(string(ahead)) != "0" {
		return "", "", nil
	}
	from, err = w.HeadSHA()
	if err != nil {
		return "", "", err
	}
	out, err := w.output("git", "-C", w.repo, "rev-parse", "--verify", "-q", base)
	if err != nil {
		return "", "", err
	}
	to = strings.TrimSpace(string(out))
	if from == to {
		return "", "", nil
	}
	if err := w.run("git", "-C", w.path, "reset", "-q", "--hard", to); err != nil {
		return "", "", err
	}
	return from, to, nil
}

// HeadSHA returns the commit SHA at the worktree's HEAD, read host-side via the
// real-path mount (the same seam Clean/Checkpoint use). It lets a caller capture
// the tip before a session and tell afterwards whether that session actually
// committed anything.
func (w Worktree) HeadSHA() (string, error) {
	out, err := w.output("git", "-C", w.path, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// ResetTo moves the worktree's branch back to tip, a commit it already carried,
// discarding nothing but a replay of it (#536).
func (w Worktree) ResetTo(tip string) error {
	return w.run("git", "-C", w.path, "reset", "-q", "--hard", tip)
}

// HeadTree returns the tree the worktree's HEAD commit records: two commits with
// the same tree carry byte-identical content, whatever their SHAs. Read host-side
// via the real-path mount.
func (w Worktree) HeadTree() (string, error) {
	out, err := w.output("git", "-C", w.path, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// BaseSHA returns the commit the feature branch was cut from or last rebased onto:
// its merge-base with origin/main, which stays put when origin/main advances
// underneath it. Local `main` is no stand-in — the harness never moves it, so once
// a sibling ticket merges it lags and `main...HEAD` takes in that sibling's work
// (#86). Read from the main checkout, like [Worktree.CommitSubjects].
func (w Worktree) BaseSHA() (string, error) {
	out, err := w.output("git", "-C", w.repo, "merge-base", "origin/main", w.branch)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// MainSHA is the commit origin/main points at, as of the last fetch: the
// worktree's view of [Checkout.MainSHA].
func (w Worktree) MainSHA() (string, error) {
	return Checkout{path: w.repo, runners: w.runners}.MainSHA()
}

// CommitSubjects returns the subject lines of the commits on the feature branch
// ahead of origin/main, newest last — the raw material for the templated PR body.
// Read from the main checkout (the shared `.git` holds the branch's objects); an
// empty result on any git failure keeps the caller crash-free.
func (w Worktree) CommitSubjects() []string {
	out, err := w.output("git", "-C", w.repo, "log", "--reverse", "--format=%s", "origin/main.."+w.branch)
	if err != nil {
		return nil
	}
	var subjects []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if s := strings.TrimSpace(line); s != "" {
			subjects = append(subjects, s)
		}
	}
	return subjects
}

// SubjectsSince returns the subject lines of the commits on the feature branch
// after rev, oldest first, and ok=false when the branch does not carry rev: a
// commit a rebase rewrote, one never on the branch, or one that does not resolve.
// A resumed run reads it to tell whether anything landed on the branch since its
// verified handoff (#367). Read from the main checkout, like
// [Worktree.CommitSubjects].
func (w Worktree) SubjectsSince(rev string) (subjects []string, ok bool) {
	if rev == "" || strings.HasPrefix(rev, "-") {
		return nil, false
	}
	if w.run("git", "-C", w.repo, "merge-base", "--is-ancestor", rev, "refs/heads/"+w.branch) != nil {
		return nil, false
	}
	out, err := w.output("git", "-C", w.repo, "log", "--reverse", "--format=%s", rev+"..refs/heads/"+w.branch, "--")
	if err != nil {
		return nil, false
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if s := strings.TrimSpace(line); s != "" {
			subjects = append(subjects, s)
		}
	}
	return subjects, true
}

// TipCheckpoint is the run of harness recovery checkpoints at a branch's tip:
// work a session left uncommitted when it was cut off, which the harness
// committed and no session has handed off since (#431).
type TipCheckpoint struct {
	// Commit is the newest checkpoint, the branch tip.
	Commit string
	// Since is the commit the run of checkpoints sits on: the last handed-off
	// commit, or the base when the branch holds nothing else.
	Since string
	// Paths are the paths the checkpoints change, Since..Commit.
	Paths []string
}

// TipCheckpoint reads the run of recovery checkpoints at the branch tip, and
// ok=false when the tip is not one: a checkpoint a later commit sits on was
// handed off by the session that made that commit. Read from the main checkout,
// like [Worktree.CommitSubjects]. Any git failure reads as no checkpoint.
func (w Worktree) TipCheckpoint() (TipCheckpoint, bool) {
	out, err := w.output("git", "-C", w.repo, "log", "--format=%H %s", "origin/main..refs/heads/"+w.branch, "--")
	if err != nil {
		return TipCheckpoint{}, false
	}
	var cp TipCheckpoint
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		sha, subject, _ := strings.Cut(strings.TrimSpace(line), " ")
		if sha == "" {
			break
		}
		if !IsCheckpoint(subject) {
			cp.Since = sha
			break
		}
		if cp.Commit == "" {
			cp.Commit = sha
		}
	}
	if cp.Commit == "" {
		return TipCheckpoint{}, false
	}
	if cp.Since == "" {
		if cp.Since, err = w.BaseSHA(); err != nil {
			return TipCheckpoint{}, false
		}
	}
	diff, err := w.output("git", "-C", w.repo, "diff", "--name-only", "--no-renames", cp.Since, cp.Commit, "--")
	if err != nil {
		return TipCheckpoint{}, false
	}
	cp.Paths = pathLines(diff)
	return cp, true
}

// Clean reports whether the worktree has no uncommitted changes — the guarantee
// that the tree the host-side gate validated is exactly the tree that [Worktree.Push]
// ships. The gate runs against the worktree's working files (committed +
// uncommitted), but the push ships only the committed branch tip; a dirty worktree
// (e.g. a review session that edited but never committed) would mean the gate
// validated a different tree than would ship. Read host-side via the real-path
// mount; any git failure is treated as not-clean (fail safe — never push on doubt).
func (w Worktree) Clean() bool {
	out, err := w.output("git", "-C", w.path, "status", "--porcelain")
	if err != nil {
		return false
	}
	return !porcelainHasRealChanges(string(out))
}

// Rebase replays the worktree's feature branch onto origin/main so the PR opens on
// a current base instead of the stale one a long pipeline accreted (a sibling PR
// merging underneath it — BEH-570). origin/main must already be fresh (call
// [Checkout.FetchMain] first) and the worktree clean. Run host-side against the
// worktree, whose absolute .git resolves via the real-path mount (ADR-0002) — the
// same seam Clean/Checkpoint use.
//
// The replay deliberately avoids `git rebase`: in a linked worktree (every harness
// worktree is a `git worktree add` checkout) rebase's detach-to-onto full-tree
// checkout false-fails with "local changes would be overwritten by merge" / "could
// not detach HEAD" even on a byte-clean tree — a known worktree checkout-safety
// artifact (BEH-618). It instead does `reset --hard origin/main` (the same full-tree
// move, but without the false-positive) then `cherry-pick`s the feature commits back
// on. cherry-pick's three-way merge surfaces only genuine content conflicts.
//
// A clean replay returns RebaseClean. A genuine content conflict returns
// RebaseConflict; git failing for any other reason returns RebaseFailed (#164).
// Either way the cherry-pick is aborted and the branch restored to its original
// tip, so the caller hands resolution on rather than pushing a branch it could not
// cleanly replay. There is no network here, so unlike the remote ops it is not
// retried; whether a RebaseFailed is worth one more replay is the caller's call.
func (w Worktree) Rebase() RebaseResult {
	return w.rebase(false).Result
}

// RebaseDetail is [Worktree.Rebase] that also says what git said. On a conflict it
// names the files git reported as conflicted, read before the replay is aborted
// (#114). A replay stops at its first conflicting commit, so a later commit's
// conflicts are not among them: the list is what git flagged, never more. On any
// result but a clean one it carries git's output from the failing step, so a run
// log can tell a content conflict from a git failure (#164).
func (w Worktree) RebaseDetail() RebaseReport {
	return w.rebase(true)
}

func (w Worktree) rebase(nameConflicts bool) RebaseReport {
	// Strip the readiness sentinel before replaying. new-worktree.sh drops an untracked
	// .worktree-ready into every worktree (BEH-549), and a checkout that wants to write a
	// now-tracked .worktree-ready over the untracked copy can refuse ("untracked working
	// tree files would be overwritten") — the BEH-617 trap. Best-effort: a no-op (os
	// error) when the sentinel is absent.
	_ = os.Remove(filepath.Join(w.path, WorktreeReadySentinel))

	// Pin the feature tip so `reset --hard` can't lose the commits and the cherry-pick
	// range / conflict-restore can name them.
	if err := w.run("git", "-C", w.path, "update-ref", rebaseBackupRef, "HEAD"); err != nil {
		return RebaseReport{Result: RebaseFailed, Output: err.Error()}
	}
	defer func() { _ = w.run("git", "-C", w.path, "update-ref", "-d", rebaseBackupRef) }()

	// Move the branch onto the fresh base. reset --hard escapes the rebase checkout
	// false-fail and also fast-forwards a branch that is merely behind origin/main.
	if err := w.run("git", "-C", w.path, "reset", "--hard", "origin/main"); err != nil {
		// A reset that failed part-way may have moved the branch; put it back.
		_ = w.run("git", "-C", w.path, "reset", "--hard", rebaseBackupRef)
		return RebaseReport{Result: RebaseFailed, Output: err.Error()}
	}

	// Nothing to replay if the feature tip is already contained in origin/main (the
	// branch was behind or equal): the reset alone completed the move. cherry-pick of
	// an empty range errors, so short-circuit it.
	if w.run("git", "-C", w.path, "merge-base", "--is-ancestor", rebaseBackupRef, "origin/main") == nil {
		return RebaseReport{Result: RebaseClean}
	}

	// Replay the feature's own commits (origin/main..tip) onto the new base. cherry-pick
	// rewrites the COMMITTER of every replayed commit to whoever runs it, so stamp the
	// harness identity — exactly as the old rebase did — so the pushed branch never
	// inherits the host checkout's placeholder identity (BEH-579).
	//
	// A bare cherry-pick (no `--empty=drop`) is used deliberately for git-version
	// portability: `--empty=<action>` for cherry-pick only landed in git 2.45 (May
	// 2024), and CI runners (and older host checkouts) still ship git 2.39, where the
	// flag is rejected with a usage error (exit 129) that fails EVERY clean replay.
	// A commit that BECOMES empty is instead handled by the auto-skip loop below,
	// which reproduces an ideal `git rebase`'s auto-drop without the flag.
	//
	// `--allow-empty` (in every git) keeps a commit that was INITIALLY empty: a
	// handoff commit, empty by design, whose message is what the review and the PR
	// read. Skipping it lost the handoff that described the change (#512, ADR-0088).
	//
	// What git prints is kept: it is the only record of why a replay stopped (#164).
	args := append([]string{"-C", w.path}, identityArgs()...)
	args = append(args, "cherry-pick", "--allow-empty", "origin/main.."+rebaseBackupRef)
	out, err := w.combined("git", args...)
	if err == nil {
		return RebaseReport{Result: RebaseClean}
	}
	said := gitSaid(out, err)

	// restore aborts the cherry-pick and puts the branch back on its original tip,
	// leaving it exactly as it was for whoever acts on the report (BEH-570). Both are
	// best-effort — if the cherry-pick never started, --abort fails harmlessly.
	restore := func(r RebaseReport) RebaseReport {
		_ = w.run("git", "-C", w.path, "cherry-pick", "--abort")
		_ = w.run("git", "-C", w.path, "reset", "--hard", rebaseBackupRef)
		return r
	}

	// The cherry-pick halted. With `--allow-empty` it halts on an empty commit only
	// when the commit BECOMES empty on replay because its diff is already in
	// origin/main (a sibling PR merged the same change, or a hotfix was cherry-picked
	// to main — the BEH-622 case), with "the previous cherry-pick is now empty" (exit
	// 1). That is not a content conflict: dropping it is a no-op, so escalating to a
	// sandboxed conflict-resolution session (BEH-581) would waste a whole session on an
	// empty commit. Auto-skip it inline instead, matching an ideal `git rebase`'s
	// auto-drop. Loop because a multi-commit replay can halt on several empty commits
	// in turn; each `--skip` consumes one, so it always makes progress and terminates.
	// An initially-empty handoff commit never reaches here: it is kept (#512).
	//
	// What halted is read from the index. Unmerged entries are a content conflict. A
	// clean index that matches HEAD is an empty commit. A clean index that does NOT
	// match HEAD is neither: the pick applied but git could not commit it (a ref
	// update refused, a lock held), and skipping it would silently drop a commit, so
	// it is a git failure (#164).
	//
	// Fail safe first: a cherry-pick error that left NO pick in progress is not a halt
	// at all, so restore the branch and report RebaseFailed rather than fall through
	// to RebaseClean and push an incompletely-replayed branch — the file's "never push
	// on doubt" convention. It is not reported as a conflict either: there are no
	// unmerged paths, and a resolution session would find nothing to resolve (#164).
	if !w.cherryPickInProgress() {
		return restore(RebaseReport{Result: RebaseFailed, Output: said})
	}
	for i := 0; w.cherryPickInProgress(); i++ {
		if w.hasUnmergedPaths() {
			r := RebaseReport{Result: RebaseConflict, Output: said}
			if nameConflicts {
				if out, err := w.output("git", "-C", w.path, "diff", "--name-only", "-z", "--diff-filter=U"); err == nil {
					r.Conflicted = nulPaths(out)
				}
			}
			return restore(r)
		}
		// A pathological non-progressing skip loop (the bound is a pure safety
		// backstop), or a halted pick that is not empty: neither is a conflict.
		if i >= maxCherryPickSkips || w.hasStagedChanges() {
			return restore(RebaseReport{Result: RebaseFailed, Output: said})
		}
		// Empty commit → drop it and continue the sequence. --skip may itself halt on the
		// next commit (empty or conflict), so its exit code isn't trusted — the loop
		// re-reads git state and re-classifies.
		if out, err := w.combined("git", "-C", w.path, "cherry-pick", "--skip"); err != nil {
			said = gitSaid(out, err)
		}
	}
	return RebaseReport{Result: RebaseClean}
}

// gitSaid is what a failed git command printed, or its error when it printed
// nothing.
func gitSaid(out []byte, err error) string {
	if s := strings.TrimSpace(string(out)); s != "" {
		return s
	}
	return err.Error()
}

// cherryPickInProgress reports whether a cherry-pick is currently halted awaiting
// resolution — `git rev-parse --verify --quiet CHERRY_PICK_HEAD` exits 0 iff
// CHERRY_PICK_HEAD resolves. Used to drive the auto-skip loop over initially-empty
// commits (BEH-678). Run host-side against the worktree via the real-path mount.
func (w Worktree) cherryPickInProgress() bool {
	return w.run("git", "-C", w.path, "rev-parse", "--verify", "--quiet", "CHERRY_PICK_HEAD") == nil
}

// hasUnmergedPaths reports whether the worktree's index carries unmerged (conflicted)
// entries — `git diff --quiet --diff-filter=U` exits 0 when there are none and
// non-zero when there are. It is what tells a genuine content conflict (unmerged
// entries) apart from a halted-but-empty cherry-pick (clean index) so the harness
// auto-skips the latter and only escalates the former (BEH-678). Run host-side
// against the worktree via the real-path mount.
func (w Worktree) hasUnmergedPaths() bool {
	return w.run("git", "-C", w.path, "diff", "--quiet", "--diff-filter=U") != nil
}

// hasStagedChanges reports whether the index differs from HEAD — `git diff
// --cached --quiet` exits non-zero when it does. A pick halted on an empty commit
// leaves the index matching HEAD; one that applied but could not be committed
// leaves its change staged, and must not be skipped as if it were empty (#164).
func (w Worktree) hasStagedChanges() bool {
	return w.run("git", "-C", w.path, "diff", "--cached", "--quiet") != nil
}

// AbortRebase restores a worktree a conflict-resolution session left mid-replay to a
// clean, on-branch state before the harness keeps it for a human (BEH-581). The
// session replays via `cherry-pick` (BEH-618), so a give-up can strand a cherry-pick
// in progress that `rebase --abort` won't clean — abort BOTH. Best-effort: if neither
// is in progress the aborts fail harmlessly, so there is nothing to surface — callers
// fire it unconditionally on a failed resolution.
func (w Worktree) AbortRebase() {
	_ = w.run("git", "-C", w.path, "rebase", "--abort")
	_ = w.run("git", "-C", w.path, "cherry-pick", "--abort")
}

// unfinished are the operations a session can leave stopped in a worktree, each
// by the marker git keeps for it in the worktree's git dir. A stopped rebase is
// read first: one that stopped on a pick can hold CHERRY_PICK_HEAD too, and its
// own abort clears that.
var unfinished = []struct{ marker, op string }{
	{"rebase-merge", "rebase"},
	{"rebase-apply", "rebase"},
	{"CHERRY_PICK_HEAD", "cherry-pick"},
	{"MERGE_HEAD", "merge"},
}

// AbortUnfinished aborts a merge, rebase or cherry-pick a session left stopped in
// the worktree, and names the operation it aborted, or "" when none was (#428).
// A half-resolved conflict is not worth resuming from, and saving it as a
// recovery checkpoint would commit its conflict markers, a stopped merge as a
// merge commit. Unlike [Worktree.AbortRebase] it fails when the abort does: the
// worktree is then still mid-operation, and the caller must not take it as
// clean.
func (w Worktree) AbortUnfinished() (string, error) {
	out, err := w.output("git", "-C", w.path, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	dir := strings.TrimSpace(string(out))
	for _, u := range unfinished {
		if _, err := os.Stat(filepath.Join(dir, u.marker)); err != nil {
			continue
		}
		if out, err := w.combined("git", "-C", w.path, u.op, "--abort"); err != nil {
			return u.op, fmt.Errorf("git %s --abort: %s", u.op, gitSaid(out, err))
		}
		return u.op, nil
	}
	return "", nil
}

// IsRebasedOnto reports whether ref (e.g. "origin/main") is an ancestor of the
// worktree's HEAD — i.e. the branch genuinely contains the latest base. It is the
// ground-truth guard the pre-push conflict-resolution path needs (BEH-581): a
// sandboxed session that gives up and runs `git rebase --abort` leaves a CLEAN
// worktree on the original stale tip, so Clean alone would wave it through.
// Confirming the rebase actually landed stops the harness re-gating and pushing a
// still-stale branch. Read host-side via the real-path mount; any git failure (the
// non-ancestor exit, or git refusing) reads as not-rebased.
func (w Worktree) IsRebasedOnto(ref string) bool {
	return w.run("git", "-C", w.path, "merge-base", "--is-ancestor", ref, "HEAD") == nil
}

// OnBase resolves commit (a full or abbreviated SHA) in the main checkout and
// reports its full SHA when origin/main contains it. It is the ground truth
// behind a session's "already resolved on main by <commit>" report (#329): the
// session's word names the commit, and git decides whether main has it. A commit
// that does not resolve, is not on origin/main, or looks like a flag reads as
// not on the base.
func (w Worktree) OnBase(commit string) (string, bool) {
	if commit == "" || strings.HasPrefix(commit, "-") {
		return "", false
	}
	out, err := w.output("git", "-C", w.repo, "rev-parse", "--verify", "-q", commit+"^{commit}")
	if err != nil {
		return "", false
	}
	sha := strings.TrimSpace(string(out))
	if w.run("git", "-C", w.repo, "merge-base", "--is-ancestor", sha, BaseRef) != nil {
		return "", false
	}
	return sha, true
}

// IsDisjointFrom reports whether the worktree's HEAD shares NO common ancestor
// with ref (e.g. "origin/main") — the disjoint-history condition (BEH-597) that
// passed the tdd gate as a 963-commits-ahead "success" in BEH-355. `git
// merge-base <ref> HEAD` exits 0 and prints the common ancestor when one exists;
// it exits non-zero with empty output when the histories are disjoint. The
// pre-push rebase needs this to avoid mislabelling the inevitable replay-collision
// of a disjoint branch as a content conflict and burning a sandboxed
// conflict-resolution session on the wrong problem. Read host-side via the
// real-path mount; at the call site both refs resolve, so any non-zero exit means
// no common ancestor (disjoint), not an unresolved ref.
func (w Worktree) IsDisjointFrom(ref string) bool {
	return branchesDisjoint(w.run, w.path, ref, "HEAD")
}

// RegraftOntoBase rescues verified work trapped on a DISJOINT branch (BEH-609).
// When a tdd session's handoff lands on a branch that roots at an unrelated history
// (an empty `git merge-base` with origin/main — the BEH-355/BEH-500 condition), the
// gate fails it and re-launching can never escape it: no in-sandbox work changes
// the branch's root commit. So the harness re-roots the work host-side — it captures
// the branch's CONTENT diff against ref (two-dot, a direct tree comparison, so it
// works ACROSS the disjoint root where `git diff ref...HEAD` would die with "no merge
// base"), resets the branch onto ref, and re-applies the diff as one fresh commit.
// The result shares ref's history (rebaseable, handoff-able) while preserving the
// exact verified tree. The original handoff message is carried over with a regraft
// note; the disjoint tip stays in the reflog for forensics. Errors (leaving the
// branch reset onto ref) if there is no content diff — nothing to recover, never an
// empty commit. Run host-side against the worktree via the real-path mount (ADR-0002).
func (w Worktree) RegraftOntoBase(ref string) error {
	// Capture the content diff and handoff message BEFORE moving the branch.
	// --binary so binary blobs / mode / deletion changes regraft faithfully.
	patch, err := w.output("git", "-C", w.path, "diff", "--binary", ref, "HEAD")
	if err != nil {
		return fmt.Errorf("capturing content diff against %s: %w", ref, err)
	}
	if len(bytes.TrimSpace(patch)) == 0 {
		return fmt.Errorf("no content diff against %s — nothing to regraft", ref)
	}
	msg, err := w.output("git", "-C", w.path, "log", "-1", "--format=%B")
	if err != nil {
		return fmt.Errorf("reading handoff message: %w", err)
	}
	// Re-root: reset --hard moves the branch ref onto ref's tip (escaping the
	// disjoint root; the old tip survives in the reflog) and matches the worktree.
	if err := w.run("git", "-C", w.path, "reset", "--hard", ref); err != nil {
		return fmt.Errorf("resetting onto %s: %w", ref, err)
	}
	// Re-apply the captured diff onto the fresh base (index + worktree).
	if out, aerr := w.pipe(patch, "git", "-C", w.path, "apply", "--index"); aerr != nil {
		return fmt.Errorf("re-applying diff onto %s: %w (%s)", ref, aerr, strings.TrimSpace(string(out)))
	}
	// Commit the regrafted tree, preserving the handoff message with a regraft note.
	commitMsg := strings.TrimRight(string(msg), "\n") +
		"\n\nRe-grafted onto " + ref + " to escape a disjoint history (BEH-609)."
	args := append([]string{"-C", w.path}, identityArgs()...)
	args = append(args, "commit", "--no-verify", "-m", commitMsg)
	if err := w.run("git", args...); err != nil {
		return fmt.Errorf("committing regrafted diff: %w", err)
	}
	return nil
}

// DiffEmpty reports whether the worktree's committed tip makes ZERO net change
// against origin/main (an empty `git diff origin/main`) — the empty-commit branch
// the harness wrongly opened as PR #642 (BEH-603). It is the detection half of the
// recommend-close disposition: a clean, gate-green, reviewed branch with an empty
// diff has nothing to ship, so the ticket should be closed as a duplicate/superseded
// rather than opened as an empty-commit PR. Callers must check Clean first — `git
// diff origin/main` includes uncommitted changes, so on a dirty tree an "empty"
// committed diff could still hide real uncommitted work.
//
// `git diff --quiet` exits 0 when there is no diff and non-zero when there is, so
// only a clean exit-0 reports empty. Any error (a non-zero diff exit, or an
// unresolvable ref) reads as NOT empty — the fail-safe direction: the harness would
// rather attempt the push than wrongly recommend closing a ticket on doubt. Read
// host-side via the real-path mount, the same seam Clean/Rebase use.
func (w Worktree) DiffEmpty() bool {
	return w.run("git", "-C", w.path, "diff", "--quiet", "origin/main") == nil
}

// DocsOnly reports whether the branch's net diff against origin/main touches ONLY
// documentation/prose paths that no build gate or CI job reads (BEH-687) — the
// condition under which the review host-gate re-run and the CI poll can be skipped
// for a change that provably cannot break the build. It reads the changed paths with
// `git diff --name-only origin/main` and classifies them with [DocsOnlyPaths]. Like
// DiffEmpty it is fail-safe: a git error (unresolvable ref, gone worktree) or an
// empty diff (the zero-net-diff case, BEH-602) reports false, so the normal gate +
// watch still run — the harness would rather validate than wrongly skip. Read
// host-side via the real-path mount, the same seam DiffEmpty uses.
// excludedRoots is the Consumer's declared list of directories whose contents are
// never inert (ADR-0008). An empty list disables the short-circuit entirely — see
// [DocsOnlyPaths] for why that is the safe default.
func (w Worktree) DocsOnly(excludedRoots []string) bool {
	paths, err := w.DiffPaths()
	if err != nil {
		return false
	}
	return DocsOnlyPaths(paths, excludedRoots)
}

// DiffPaths lists the paths the worktree's tree differs from origin/main in,
// committed or not (`git diff --name-only origin/main`): what [Worktree.DocsOnly]
// classifies, and what a PR loop fix matches against a Gate's skip_when_only
// (#221). A rename lists both ends, so a file moved out of a path a gate reads
// still counts as a change there. An error means the diff could not be read,
// which a caller treats as grounds to run the gate.
func (w Worktree) DiffPaths() ([]string, error) {
	return w.diffNames("origin/main")
}

// DiffPathsSince lists the paths the worktree's HEAD changed since base, from
// their merge-base (`git diff --name-only base...HEAD`): what main gained since
// an earlier base, which a changed-scope Gate is run over on the untouched base
// (#497). A rename lists both ends, as [Worktree.DiffPaths] does. An error means
// base is not in the repo or the diff could not be read.
func (w Worktree) DiffPathsSince(base string) ([]string, error) {
	return w.diffNames(base + "...HEAD")
}

// diffNames is `git diff --name-only --no-renames rev` in the worktree, one path
// per entry.
func (w Worktree) diffNames(rev string) ([]string, error) {
	out, err := w.output("git", "-C", w.path, "diff", "--name-only", "--no-renames", rev)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, line := range strings.Split(string(out), "\n") {
		if p := strings.TrimSpace(line); p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// ChangedFiles lists the paths the worktree has changed since it left origin/main,
// committed or not: its work in flight, which the overlap check compares a
// candidate ticket against (#97). The diff is against the merge-base, so what
// main gained since the branch was cut is not the branch's work. A worktree that
// does not exist has changed nothing. Untracked files are not listed: a session
// commits before it hands off, and an edit to a file that exists is the case that
// conflicts. A rename lists both its paths (--no-renames): a file moved away is a
// file the branch changed, which the SecurityFix check must see (ADR-0040).
func (w Worktree) ChangedFiles() ([]string, error) {
	if !w.Exists() {
		return nil, nil
	}
	out, err := w.output("git", "-C", w.path, "diff", "--name-only", "--no-renames", "--merge-base", "origin/main")
	if err != nil {
		return nil, err
	}
	return pathLines(out), nil
}

// TrackedFiles lists the paths the main checkout tracks: the files a ticket's text
// can name before any work exists, which the overlap check resolves a claimed
// ticket's mentions against (#97).
func (c Checkout) TrackedFiles() ([]string, error) {
	out, err := c.output("git", "-C", c.path, "ls-files")
	if err != nil {
		return nil, err
	}
	return pathLines(out), nil
}

// ClaudeDrift lists the tracked paths under the checkout's `.claude/` — its
// skills, settings and agents — that differ from ref, uncommitted edits included.
// A session that starts in the checkout rather than in a ticket's worktree loads
// those files as the checkout has them, and the harness never updates the
// checkout, so a skill fix merged to main does not reach that session until the
// operator pulls (#245). The worktrees under `.claude/worktrees/` are untracked
// and never listed. An unresolvable ref is an error, not a clean tree.
func (c Checkout) ClaudeDrift(ref string) ([]string, error) {
	out, err := c.output("git", "-C", c.path, "diff", "--name-only", ref, "--", ".claude/")
	if err != nil {
		return nil, err
	}
	return pathLines(out), nil
}

// CheckedOutBranches maps each branch a worktree of the checkout has checked out
// (the main checkout included) to that worktree's path, as `git worktree list
// --porcelain` reports it. git refuses to check a branch out a second time, so the
// PR loop skips a PR whose head branch is here under a worktree it does not own
// (#192). A detached or bare worktree holds no branch; a prunable one still does,
// as git refuses its branch until the worktree is pruned.
func (c Checkout) CheckedOutBranches() (map[string]string, error) {
	out, err := c.output("git", "-C", c.path, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	branches := map[string]string{}
	path := ""
	for _, line := range strings.Split(string(out), "\n") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			path = strings.TrimPrefix(line, "worktree ")
		case strings.HasPrefix(line, "branch refs/heads/"):
			branches[strings.TrimPrefix(line, "branch refs/heads/")] = path
		}
	}
	return branches, nil
}

// Listed is one worktree of the checkout as `git worktree list --porcelain`
// reports it.
type Listed struct {
	// Path is the worktree's path, as git spells it.
	Path string
	// Main says it is the main checkout, the list's first entry.
	Main bool
	// Locked says `git worktree lock` holds it, and LockReason is the reason given,
	// or "".
	Locked     bool
	LockReason string
}

// ListWorktrees is every worktree of the checkout, the main checkout first.
func (c Checkout) ListWorktrees() ([]Listed, error) {
	out, err := c.output("git", "-C", c.path, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var list []Listed
	for _, line := range strings.Split(string(out), "\n") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			list = append(list, Listed{Path: strings.TrimPrefix(line, "worktree "), Main: len(list) == 0})
		case len(list) > 0 && (line == "locked" || strings.HasPrefix(line, "locked ")):
			list[len(list)-1].Locked = true
			list[len(list)-1].LockReason = strings.TrimPrefix(strings.TrimPrefix(line, "locked"), " ")
		}
	}
	return list, nil
}

// LockWorktree locks the worktree at path with reason, so a `git worktree remove`
// refuses it unless forced twice (#404).
func (c Checkout) LockWorktree(path, reason string) error {
	return c.run("git", "-C", c.path, "worktree", "lock", "--reason", reason, path)
}

// UnlockWorktree lifts [Checkout.LockWorktree]'s lock.
func (c Checkout) UnlockWorktree(path string) error {
	return c.run("git", "-C", c.path, "worktree", "unlock", path)
}

// OccupiedReason is the `git worktree lock` reason [Worktree.Occupy] gives, so a
// later run, or the merged-worktree prune's shield, can tell the lock a killed
// run left from a lock someone else took (#478).
const OccupiedReason = "agent-harness: a run's sessions are in it, and the run removes it when the last one ends (#478)"

// Occupy locks the worktree for the run in it, its sessions and retrospective
// included, until the returned func lifts the lock (#478). `git worktree remove`
// refuses a locked worktree unless forced twice, so a remover that never reads
// the run lock, such as a Consumer's prune script run outside the shield, leaves
// it while a session is in it. The run vacates it, lifting the lock, only once
// its last session has exited, just before its own cleanup.
func (w Worktree) Occupy() (vacate func() error, err error) {
	if err := w.run("git", "-C", w.repo, "worktree", "lock", "--reason", OccupiedReason, w.path); err != nil {
		return nil, err
	}
	return func() error { return w.run("git", "-C", w.repo, "worktree", "unlock", w.path) }, nil
}

// LiftStaleOccupancy lifts the [Worktree.Occupy] lock a killed run left on the
// worktree, and says whether there was one. Only the next run on the worktree,
// which holds its run lock, calls it: no other run can be in it. A lock with any
// other reason, and a worktree that is not there, are left alone.
func (w Worktree) LiftStaleOccupancy() (bool, error) {
	if !w.Exists() {
		return false, nil
	}
	list, err := Checkout{path: w.repo, runners: w.runners}.ListWorktrees()
	if err != nil {
		return false, err
	}
	for _, l := range list {
		if l.Main || !samePath(l.Path, w.path) {
			continue
		}
		if !l.Locked || l.LockReason != OccupiedReason {
			return false, nil
		}
		if err := w.run("git", "-C", w.repo, "worktree", "unlock", w.path); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// Vacate lifts the [Worktree.Occupy] lock on the worktree, whichever run took it,
// and says whether there was one. It is [Worktree.LiftStaleOccupancy] under the
// name for a run lifting its own lock where it holds no vacate func: the ticket
// pipeline, whose worktree outlives any one stage (#481). Only a run holding the
// worktree's run lock calls it, so the lock is that run's own or a killed run's.
func (w Worktree) Vacate() (bool, error) { return w.LiftStaleOccupancy() }

// WorktreeSafeToRemove reports why removing the worktree at path would lose work,
// or nil when it would not: its tree is clean (the readiness sentinel aside) and
// origin's tip for its branch, tip, already contains its HEAD. A worktree left
// holding a PR's branch blocks the PR loop's checkout of it, and one that passes
// here is reclaimed rather than skipped forever (#231). A worktree whose directory
// is gone holds the branch only in git's records, and is safe. The main checkout
// never is.
func (c Checkout) WorktreeSafeToRemove(path, tip string) error {
	if samePath(path, c.path) {
		return fmt.Errorf("it is the main checkout")
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	}
	status, err := c.output("git", "-C", path, "status", "--porcelain")
	if err != nil {
		return fmt.Errorf("could not read its status: %w", err)
	}
	if porcelainHasRealChanges(string(status)) {
		return fmt.Errorf("it has uncommitted changes")
	}
	out, err := c.output("git", "-C", path, "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("could not read its HEAD: %w", err)
	}
	head := strings.TrimSpace(string(out))
	if tip == "" || (head != tip && c.run("git", "-C", c.path, "merge-base", "--is-ancestor", head, tip) != nil) {
		return fmt.Errorf("its HEAD %s is not on origin (origin's tip is %s): it has commits origin lacks, or the tip is not fetched", shortSHA(head), shortSHA(tip))
	}
	return nil
}

// RemoveWorktree removes the worktree at path, which [Checkout.WorktreeSafeToRemove]
// passed, so its branch can be checked out elsewhere. Like [Worktree.Remove] it is
// not forced: git still refuses a worktree with untracked work. One whose directory
// is gone is pruned from git's records instead.
func (c Checkout) RemoveWorktree(path string) error {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return c.run("git", "-C", c.path, "worktree", "prune")
	}
	_ = os.Remove(filepath.Join(path, WorktreeReadySentinel))
	return c.run("git", "-C", c.path, "worktree", "remove", path)
}

// samePath reports whether two paths name one directory: git lists a worktree by
// its real path, which a checkout reached through a symlink does not spell the
// same way.
func samePath(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// pathLines is git's one-path-per-line output, blank lines dropped.
func pathLines(out []byte) []string {
	var paths []string
	for _, line := range strings.Split(string(out), "\n") {
		if p := strings.TrimSpace(line); p != "" {
			paths = append(paths, p)
		}
	}
	return paths
}

// Push pushes the feature branch to origin from the main checkout (ADR-0002: the
// harness owns the push, host-side; the sandbox never reaches a remote). Run only
// after the harness's own gate re-run is green.
//
// --no-verify deliberately skips the host lefthook pre-push hook: the harness has
// already independently re-run the full gate in a throwaway Linux container
// (sandbox.BuildWorktreeCommandArgs) — that container's exit code is the sole
// authority for a push. The host hook is redundant duplication, and running it
// here is actively wrong: the push happens from the main checkout (HEAD=main, not
// the feature branch), so lefthook either silently skips every command (its
// push-file set is empty) or, if it ran, would build the wrong tree against
// host-platform node_modules the worktree doesn't have. Retried against transient
// remote blips under a wall-clock budget (BEH-329, widened in BEH-403).
func (w Worktree) Push() error {
	return w.withRetry(func() error {
		return w.run("git", "-C", w.repo, "push", "--no-verify", "origin", w.branch)
	})
}

// PushForceWithLease re-pushes the feature branch after an auto-rebase rewrote its
// history (BEH-570). It is needed only on the reactive path — a branch already on
// the remote whose tip the rebase moved — so a plain [Worktree.Push] would be
// rejected as non-fast-forward. --force-with-lease is the safe force: it refuses to
// overwrite remote commits the harness hasn't observed (it never will here — the
// harness owns the branch — but the lease is the correct, non-destructive force).
// --no-verify and the transient-retry budget match Push.
//
// The lease is explicit, against the tip [Worktree.observeRemoteTip] just fetched
// (#48). A bare --force-with-lease compares against refs/remotes/origin/<branch>,
// and when that ref is missing — the main checkout never fetched the branch a prior
// run pushed — git refuses with "stale info" on every attempt, forever.
func (w Worktree) PushForceWithLease() error {
	return w.withRetry(func() error {
		tip, err := w.observeRemoteTip()
		if err != nil {
			return err
		}
		return w.run("git", "-C", w.repo, "push", "--no-verify", "--force-with-lease="+w.branch+":"+tip, "origin", w.branch)
	})
}

// remoteRefMissing is the stderr git prints when a fetched ref is not on the
// remote, which proc.Run folds into the error as its last line.
const remoteRefMissing = "couldn't find remote ref"

// observeRemoteTip fetches the branch into its remote-tracking ref and returns the
// tip it found there, or "" when the branch is not on the remote — the value an
// explicit lease expects (an empty expect means "must not exist yet").
func (w Worktree) observeRemoteTip() (string, error) {
	tracking := "refs/remotes/origin/" + w.branch
	if err := w.run("git", "-C", w.repo, "fetch", "-q", "origin", "+refs/heads/"+w.branch+":"+tracking); err != nil {
		if strings.Contains(err.Error(), remoteRefMissing) {
			return "", nil
		}
		return "", err
	}
	out, err := w.output("git", "-C", w.repo, "rev-parse", "--verify", tracking)
	if err != nil {
		return "", fmt.Errorf("read %s after fetch: %w", tracking, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// CommitsAhead is the number of commits on the feature branch ahead of
// origin/main — the ground truth that a finished tdd session actually left a
// handoff. The sandbox commits into the shared `.git` (bind-mounted), so the
// feature branch ref + objects are visible from the main checkout without touching
// the worktree itself — the harness never runs git inside a worktree for these
// reads (a worktree's `.git` pointer is container-relative), only against the main
// checkout. On any failure (branch doesn't exist / no upstream) it reads as zero.
func (w Worktree) CommitsAhead() int {
	out, err := w.output("git", "-C", w.repo, "rev-list", "--count", "origin/main.."+w.branch)
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0
	}
	return n
}

// DisjointHistory reports whether the feature branch shares no common ancestor with
// origin/main (an empty merge-base — the BEH-355 condition). Like [Worktree.CommitsAhead]
// it reads the branch ref from the main checkout, so the worktree need not exist.
//
// It answers false for a branch that is not ahead, which is what makes it safe to
// call on its own: `git merge-base` also fails for an unresolvable ref, and without
// the ahead check an absent branch would read as "disjoint" rather than as the
// plain no-handoff failure it is (BEH-597). The cost is one extra `rev-list`, which
// is the right trade for a predicate no caller can hold wrong.
func (w Worktree) DisjointHistory() bool {
	return w.CommitsAhead() > 0 && branchesDisjoint(w.run, w.repo, w.branch, "origin/main")
}

// BranchExists reports whether the feature branch resolves to a git revision in the
// main checkout — i.e. the upstream implementation session actually created it. It
// reads the LOCAL head ref (`refs/heads/<branchPrefix>/<slug>`), where the sandbox's
// commits land via the shared `.git`; distinct from [Worktree.BranchPushed], which
// reads the remote-tracking ref. It is the retrospective's host-side precondition
// (BEH-553): a branch that doesn't resolve means there is no diff to retrospect. Any
// git failure → false (treat an unreadable ref as absent).
func (w Worktree) BranchExists() bool {
	return w.run("git", "-C", w.repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+w.branch) == nil
}

// BranchPushed reports whether the feature branch reached origin, read from the main
// checkout's remote-tracking ref (the review stage's host-side push sets it). It is
// the safe gate on tearing down a worktree: the harness only removes a worktree whose
// branch is on the remote, so a teardown can never lose work that hasn't been pushed
// (DESIGN.md "On a clean run … git worktree remove").
func (w Worktree) BranchPushed() bool {
	return w.run("git", "-C", w.repo, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+w.branch) == nil
}

// StripPaths removes the Consumer-declared handoff-strip paths from the worktree the
// implementation stage hands back. The sandbox builds the worktree on linux-arm64
// (ADR-0002), so a dependency tree installed in there carries Linux-only native
// bindings; a reviewer running the gates on a non-Linux host hits a cryptic load
// failure that a frozen re-install won't repair (the platform-conditional optional
// deps look satisfied). Stripping those paths means the reviewer always installs
// fresh for their own platform, and the Consumer's post_create re-provisions them
// before the review session (BEH-412).
//
// Which paths those are is a Consumer choice, not a harness fact: `web/node_modules`
// for a pnpm monorepo, `obj/` + `bin/` for .NET, nothing at all for Go (BEH-641).
// Paths are relative to the worktree root; an absolute or parent-escaping path is
// refused so a stray config value can never delete outside the worktree.
// Idempotent: a no-op when a path is already absent, and when none are declared.
func (w Worktree) StripPaths(paths []string) error {
	for _, rel := range paths {
		rel = strings.TrimSpace(rel)
		if rel == "" {
			continue
		}
		if filepath.IsAbs(rel) {
			return fmt.Errorf("handoff_strip_paths entry %q must be relative to the worktree", rel)
		}
		target := filepath.Join(w.path, rel)
		// filepath.Join cleans the path, so a `../` escape shows up here as a target
		// that is no longer under the worktree.
		if target != w.path && !strings.HasPrefix(target, w.path+string(filepath.Separator)) {
			return fmt.Errorf("handoff_strip_paths entry %q escapes the worktree", rel)
		}
		if target == w.path {
			return fmt.Errorf("handoff_strip_paths entry %q resolves to the worktree root", rel)
		}
		if err := os.RemoveAll(target); err != nil {
			return err
		}
	}
	return nil
}

// Checkpoint captures whatever uncommitted work a finished session left in the
// worktree as a recovery commit on the feature branch, so a session that ended
// (wall-clock cap / usage-policy refusal / crash) before committing its work leaves
// a recoverable commit instead of a bare worktree that needs manual rescue.
// Both stages use it: the tdd session (BEH-479: the cap fired during a final
// verification re-run and discarded a finished diff) and the review session
// (BEH-559: a cap killed a review mid-nit-fix, and the in-progress edit was
// silently lost on resume — the resumed review then re-judged the original diff and
// flipped its verdict). `session` names which stage left the work so the message
// attributes it correctly. It is a SAFETY NET, not a verdict — the work is
// unverified, so the commit subject loudly marks it a harness checkpoint. Staging
// is `-A` (this is recovery: capture every change, tracked and untracked) and the
// commit is `--no-verify` (the work may not pass hooks — that is precisely why it
// is a checkpoint and not a handoff). A no-op success when the worktree is already
// clean (nothing was left behind to recover). Run host-side against the worktree
// via the real-path mount (ADR-0002), the same seam Clean uses.
func (w Worktree) Checkpoint(identifier, session string) error {
	if w.Clean() {
		return nil
	}
	if err := w.run("git", "-C", w.path, "add", "-A"); err != nil {
		return err
	}
	// Never let the readiness sentinel (BEH-549) ride into a recovery commit: on a
	// stale-base branch where it is not yet gitignored, `add -A` stages it. Unstaging
	// it keeps the checkpoint to real session work and stops the gitignored artifact
	// reattaching as a tracked file (BEH-612). Best-effort — a no-op when absent.
	_ = w.run("git", "-C", w.path, "reset", "-q", "--", WorktreeReadySentinel)
	// Belt-and-braces: refuse to commit when nothing real is staged. `git diff
	// --cached --quiet` exits 0 (nil) iff the index matches HEAD — so a checkpoint
	// can never capture zero work (e.g. a sentinel-only tree the guard let through).
	if w.run("git", "-C", w.path, "diff", "--cached", "--quiet") == nil {
		return nil
	}
	args := append([]string{"-C", w.path}, identityArgs()...)
	args = append(args, "commit", "--no-verify", "-m", CheckpointMessage(identifier, session))
	return w.run("git", args...)
}

// EnsureCIRerunCommit guarantees the just-finished auto-fix session leaves CI a
// fresh HEAD to run against. An auto-fix agent that reproduces every gate locally
// and finds no code defect (the red was a cancelled/superseded/flaky run) should
// NOT fabricate a speculative diff just to satisfy the loop's "produce a commit"
// contract — it leaves the worktree clean with HEAD unmoved. In that case the
// harness adds an empty commit so the re-push moves the branch tip and CI re-runs
// (clearing the stale red); if the agent did commit a real fix (HEAD moved), this
// is a no-op. The worktree must already be clean — the caller checks that and the
// empty commit ships only committed history (BEH-561).
func (w Worktree) EnsureCIRerunCommit(headBefore string) error {
	head, err := w.HeadSHA()
	if err != nil {
		return err
	}
	// HEAD moved → the agent committed a real fix; that is what re-triggers CI.
	if head != headBefore {
		return nil
	}
	args := append([]string{"-C", w.path}, identityArgs()...)
	args = append(args, "commit", "--no-verify", "--allow-empty", "-m", CIRerunMessage())
	return w.run("git", args...)
}

// FetchMain fast-forwards the primary checkout's view of origin/main so commit
// ranges and the PR base are current (DESIGN.md: pull origin/main after every
// session). Retried against transient remote blips; a fetch failure is returned
// for the caller to log, not fatal.
func (c Checkout) FetchMain() error {
	return c.withRetry(func() error {
		return c.run("git", "-C", c.path, "fetch", "-q", "origin", "main")
	})
}

// MainSHA returns the commit origin/main points at in the primary checkout, as of
// the last FetchMain. The loop compares it with the base a red-base hold was on
// (#190); it reads the local ref only, so it makes no network call.
func (c Checkout) MainSHA() (string, error) {
	out, err := c.output("git", "-C", c.path, "rev-parse", "--verify", "refs/remotes/"+BaseRef)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// OnMain reports whether origin/main, as of the last FetchMain, contains commit:
// whether the commit a run found already resolving a ticket is still on main
// (#453). A revert that rewrote main's history, or a force-push, leaves it off.
// git's not-an-ancestor exit is false; any other failure, an unknown commit
// included, is an error, so the caller can tell a check that never ran.
func (c Checkout) OnMain(commit string) (bool, error) {
	if commit == "" || strings.HasPrefix(commit, "-") {
		return false, fmt.Errorf("not a commit: %q", commit)
	}
	err := c.run("git", "-C", c.path, "merge-base", "--is-ancestor", commit, "refs/remotes/"+BaseRef)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}

// MainCommitsSince counts the commits origin/main, as of the last FetchMain, has
// and commit lacks, among those touching paths: how many of the harness's own
// changes a binary built from commit is missing (#461). A commit main already
// contains, or one ahead of it, counts none. A commit git cannot resolve is an
// error, so the caller can tell a check that never ran.
func (c Checkout) MainCommitsSince(commit string, paths ...string) (int, error) {
	if commit == "" || strings.HasPrefix(commit, "-") {
		return 0, fmt.Errorf("not a commit: %q", commit)
	}
	args := append([]string{"-C", c.path, "rev-list", "--count", commit + "..refs/remotes/" + BaseRef, "--"}, paths...)
	out, err := c.output("git", args...)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(out)))
}

// TicketAlreadyOnMain reports whether the ticket Key already appears in recent
// origin/main history — i.e. its work merged, so dispatching a fresh tdd session
// would burn a whole worktree + install only to discover an empty diff and raise
// no PR (BEH-528) — and returns the newest commit that names it, which the loop
// puts on the ticket it hands to a human (#331). It first refreshes origin/main
// with a single best-effort fetch (the host checkout's remote-tracking ref can lag
// a just-merged PR), then scans.
//
// The key is the tracker-agnostic Key (ADR-0010) the adapter produced — a Linear
// `BEH-123` or a Jira `PROJ-123` all the same; the scan makes no `BEH-`
// assumption, treating the Key as an opaque token to word-boundary-match.
//
// It fails OPEN: any git error (no remote, detached/corrupt checkout, a fetch
// blip) returns false so a flaky read never blocks a legitimate dispatch. The
// asymmetry is deliberate — a false negative costs one session (the pre-guard
// status quo), whereas a false positive would silently drop real work.
func (c Checkout) TicketAlreadyOnMain(key string) (Landed, bool) {
	// Best-effort refresh; an offline/blipping remote just means we scan whatever
	// origin/main we already have rather than block dispatch behind the network.
	_ = c.run("git", "-C", c.path, "fetch", "-q", "origin", "main")
	out, err := c.output("git", "-C", c.path, "log", "--format=%H %s", "-"+strconv.Itoa(mainHistoryLookback), "origin/main")
	if err != nil {
		return Landed{}, false
	}
	for _, line := range strings.Split(string(out), "\n") {
		sha, subject, _ := strings.Cut(line, " ")
		if mainHistoryReferences(subject, key) {
			return Landed{SHA: sha, Subject: subject}, true
		}
	}
	return Landed{}, false
}

// Landed is one commit that reached origin/main, and the files it changed.
type Landed struct {
	SHA     string
	Subject string
	Files   []string
}

// LandedSince lists the commits that reached origin/main after since (by committer
// date, the time a squash or merge landed), newest first, within the same lookback
// as TicketAlreadyOnMain. It reads the origin/main the last fetch left and fetches
// nothing itself. #318 fixed #317 without naming it, so the own-key scan saw nothing
// and the ticket was dispatched again and again (#335). The files each commit
// changed are what a caller matches against the files a ticket names.
//
// Like TicketAlreadyOnMain it fails OPEN: a zero since (the tracker gave no filed
// time) or any git error lists nothing, because the caller only advises.
func (c Checkout) LandedSince(since time.Time) []Landed {
	if since.IsZero() {
		return nil
	}
	out, err := c.output("git", "-C", c.path, "log", "--name-only", "--format=%x00%h%x09%s",
		"--since="+since.UTC().Format(time.RFC3339), "-"+strconv.Itoa(mainHistoryLookback), "origin/main")
	if err != nil {
		return nil
	}
	var landed []Landed
	for _, rec := range strings.Split(string(out), "\x00") {
		header, files, _ := strings.Cut(rec, "\n")
		sha, subject, ok := strings.Cut(header, "\t")
		if !ok {
			continue
		}
		l := Landed{SHA: sha, Subject: subject}
		for _, f := range strings.Split(files, "\n") {
			if f = strings.TrimSpace(f); f != "" {
				l.Files = append(l.Files, f)
			}
		}
		landed = append(landed, l)
	}
	return landed
}

// MissingADRs returns each ADR number in nums, in order, that origin/main has no
// `docs/adr/NNNN-*.md` file for. It reads the origin/main the last fetch left and
// fetches nothing itself. A ticket cited the next free number, an ADR still
// planned, and the sessions it reached built without the design it named (#502).
//
// It fails OPEN: a git error, or an origin/main with no ADR under docs/adr/ (a
// project that keeps none there), names nothing, because the caller only advises.
func (c Checkout) MissingADRs(nums []string) []string {
	if len(nums) == 0 {
		return nil
	}
	out, err := c.output("git", "-C", c.path, "ls-tree", "--name-only", BaseRef, "docs/adr/")
	if err != nil {
		return nil
	}
	have := map[string]bool{}
	for _, f := range strings.Split(string(out), "\n") {
		name := strings.TrimPrefix(strings.TrimSpace(f), "docs/adr/")
		if num, _, ok := strings.Cut(name, "-"); ok && len(num) == 4 && strings.HasSuffix(name, ".md") {
			have[num] = true
		}
	}
	if len(have) == 0 {
		return nil
	}
	var missing []string
	for _, n := range nums {
		if !have[n] {
			missing = append(missing, n)
		}
	}
	return missing
}

// TicketHasRemoteBranch reports whether a branch referencing the ticket Key has been
// pushed to origin — the "work is in flight" signal the stale-claim reaper (BEH-677)
// checks alongside the linked-PR signal before releasing a claim. The harness names
// its feature branches `<prefix>/<slug>` where the slug carries the key, so a
// word-boundary match over `git ls-remote --heads` names finds it.
//
// It fails SAFE toward NOT reaping: any git error (no remote, a network blip)
// returns TRUE, so a flaky ls-remote can never cause a live claim to be released.
// The asymmetry with TicketAlreadyOnMain (which fails open to false) is deliberate —
// there a false positive drops work; here a false negative would reap live work, so
// each fails in its own safe direction.
func (c Checkout) TicketHasRemoteBranch(key string) bool {
	argv, err := HostArgs("-C", c.path, "ls-remote", "--heads", "origin")
	if err != nil {
		return true
	}
	out, _, err := proc.Output(remoteOpTimeout, "git", argv...)
	if err != nil {
		return true
	}
	return remoteBranchesReference(string(out), key)
}
