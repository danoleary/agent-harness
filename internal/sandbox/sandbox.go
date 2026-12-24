// Package sandbox builds the docker argv to run one sandboxed claude session.
package sandbox

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/danoleary/agent-harness/internal/git"
	"github.com/danoleary/agent-harness/internal/proc"
)

// PreflightTimeout bounds each Preflight docker probe. A wedged daemon (e.g. its
// overlay2 store gone read-only) never returns from `docker info`; without a
// deadline the probe — and the whole run — blocks forever (BEH-386: one such hang
// stranded a run for two days). 30s is generous for a healthy daemon's round-trip
// yet fails fast on a hung one, before the ticket is ever claimed.
const PreflightTimeout = 30 * time.Second

// ProbeRunner is the production runner for Preflight: each docker probe is bounded
// by PreflightTimeout so a wedged daemon fails fast rather than hanging the run
// (BEH-386). The three cmd/ tools all pass this; tests inject their own runner.
// doctor runs its git probes through it too, so a git one carries [git.HostArgs].
func ProbeRunner(name string, args ...string) ([]byte, error) {
	if name == "git" {
		argv, err := git.HostArgs(args...)
		if err != nil {
			return []byte(err.Error()), err
		}
		args = argv
	}
	return proc.CombinedOutput(PreflightTimeout, name, args...)
}

// helpTrailerRE matches docker's generic "See 'docker run --help'." footer,
// which it prints *after* the real error line — uninformative on its own.
var helpTrailerRE = regexp.MustCompile(`^See '.*--help'\.?$`)

// ExitCannotStart is Docker's reserved exit code for "the `docker run` command
// itself failed" — daemon unreachable, image missing, or a bad flag — as
// opposed to a code returned by the process inside the container.
const ExitCannotStart = 125

// ExitOOMKill is the exit code of a container killed by SIGKILL (128 + 9). Under
// host memory pressure this is the Linux OOM-killer reaping the container (or a
// `docker kill`). Unlike a non-zero code the process itself returns — a real
// failure such as a typecheck error or a failing test — a 137 is environmental
// and transient: the same `pnpm install --frozen-lockfile` that 137'd under
// memory pressure completed in ~4s on a bare retry once memory freed (BEH-524).
// So a 137 is worth retrying; a genuine failure is not.
const ExitOOMKill = 137

// transientStartReasonRE matches the docker stderr reasons for the environmental,
// transient class of exit-125 launch failure. Two known signatures, both the host
// momentarily wedging rather than a code/config fault:
//   - the overlay2 store gone read-only under host disk/IO pressure — the kernel's
//     EROFS ("read-only file system"), e.g. `driver "overlay2" failed to remove
//     root filesystem: unlinkat …: read-only file system` (BEH-542).
//   - the container vanishing mid-launch with the engine's wait failing on a
//     severed stream — `error waiting for container: unexpected EOF` (BEH-547/
//     BEH-550: a session was killed ~90s in by exactly this, costing the whole
//     ticket; the same memory-pressure/OOM class as the 137 kill, but it took out
//     the whole container rather than one command, so docker reports it as a
//     launch failure with no recovery turn left to the agent). The match is
//     anchored on "waiting for container" so a bare "unexpected EOF" from a
//     genuine config/parse fault (e.g. a yaml parse error) stays terminal.
//
// Like the 137 OOM-kill (ExitOOMKill), the same `docker run` succeeds on a bare
// retry once the engine recovers — so both are worth retrying.
var transientStartReasonRE = regexp.MustCompile(`(?i)read-only file system|waiting for container: unexpected EOF`)

// IsRetryableStartFailure reports whether a docker "cannot start" (exit 125)
// reason line is one of the transient engine-wedge classes worth retrying
// (overlay2 read-only filesystem, or a container-wait "unexpected EOF"), mirroring
// the ExitOOMKill (137) precedent. reason is docker's own error line
// (DockerErrorReason). An empty or unrecognised reason is NOT retryable: only the
// known transient signatures match, so a genuine 125 (daemon down, image missing,
// bad flag) still fails fast and terminal.
func IsRetryableStartFailure(reason string) bool {
	return transientStartReasonRE.MatchString(reason)
}

// MinFreeDiskBytes is the host free-space floor Preflight refuses to launch below.
// Below it a session reliably exhausts the disk mid-run — a fresh worktree's
// web/node_modules (multiple GiB) plus the container's overlay2 layers plus
// logs/findings outgrow what's left — and the failure then surfaces opaquely and
// *after* the ticket is already claimed: an overlay2 "read-only file system"
// exit-125 teardown (BEH-542) or a findings-dir mkdir ENOSPC (BEH-540). Failing
// fast here turns that into one clear, actionable message before any state is
// mutated. The floor sits well above new-worktree.sh's 2 GiB *warning* threshold,
// which proved too low — BEH-540's session was warned at 1282 MiB free and still
// ran and died; the harness needs headroom for a whole worktree + overlay churn,
// not just a warning's-worth.
const MinFreeDiskBytes = 5 << 30 // 5 GiB

// DiskReclaimHint is the single source of truth for the "how to free disk"
// remediation appended to every disk-full message (the Preflight floor error
// here, plus the stages' findings-dir-mkdir ENOSPC warnings). One constant so
// the three sites can never drift (BEH-566).
//
// It names the Docker reclaims FIRST because they are usually the biggest win
// for the harness: it launches `docker run` sandboxes, so stale build cache and
// unreferenced images accrete on the Docker volume and are frequently the
// largest consumer — yet a real incident (BEH-433, 3.6 GiB free) showed the
// toolchain-cache/worktree reclaims recovered almost nothing while `docker
// builder prune -af` recovered 6.6 GB. The Consumer's own cache prune and the
// merged-worktree prune follow as the cheaper, non-destructive fallbacks.
//
// The two Docker commands are harness facts, so they are named literally. The
// cache prune is a Consumer fact — it was a hardcoded `pnpm store prune` here
// until BEH-641, printed to operators of projects that have never used pnpm —
// so it points at the Consumer's own declared command instead.
const DiskReclaimHint = "reclaim Docker space with `docker builder prune -af` / `docker system prune -af` " +
	"(build cache and unreferenced images are often the largest consumer for the harness), " +
	"or free space by running your project's `cache.prune_command` and pruning merged worktrees"

// FreeDiskBytes reports the bytes available to an unprivileged writer on the
// filesystem holding path, via statfs (Bavail × Bsize). It is the production
// diskFree passed to Preflight; tests inject their own.
func FreeDiskBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}

// FindingsMountPath is the fixed container path the findings dropbox is mounted at.
const FindingsMountPath = "/findings"

// ContainerPrefix is the name prefix every container this harness launches for a
// given Consumer carries. It is derived from the Consumer's checkout rather than
// being a constant, because one host can run the harness against SEVERAL projects
// at once and `cmd/loop`'s abort path kills containers by
// `docker ps --filter name=<prefix>`. A shared prefix would make one project's
// Ctrl-C kill another project's in-flight session.
//
// Non-alphanumerics are folded to `-` because Docker only accepts
// [a-zA-Z0-9][a-zA-Z0-9_.-]* as a container name, and a checkout directory can
// hold anything. An empty or fully-folded name falls back to "project" so the
// prefix is never a bare "-harness-".
func ContainerPrefix(projectPath string) string {
	base := filepath.Base(strings.TrimRight(projectPath, string(filepath.Separator)))

	var b strings.Builder
	for _, r := range base {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '_' || r == '.' || r == '-':
			b.WriteRune('-')
		default:
			b.WriteRune('-')
		}
	}
	name := strings.Trim(b.String(), "-")
	if name == "" {
		name = "project"
	}
	return name + "-harness-"
}

// PnpmStoreMountPath is the container path herd's pnpm store mounts at — retained
// as the herd-toolchain invariant tests' reference and the back-compat default for
// the deprecated pnpm_store_volume key. The actual mount path is now Consumer-
// configurable per container (Config.CacheMountPath / GateConfig.CacheMountPath),
// so a NuGet/GOMODCACHE Consumer mounts elsewhere (BEH-635).
const PnpmStoreMountPath = "/pnpm-store"

// bashDefaultTimeoutMS / bashMaxTimeoutMS raise Claude Code's per-Bash-command
// deadline inside the agent container. The agent's first act every session is
// `new-worktree.sh`, whose 1428-file `git worktree add` checkout + frozen install
// + Playwright Chromium runs for minutes on slow sandbox I/O — past the CLI's
// short default (2 min documented; this sandbox historically hit a ~3m20s wall
// per BEH-480), which fired mid-checkout and burned a turn on the re-run
// (BEH-486, follow-up to BEH-480). 10 min comfortably covers setup in one shot;
// the 20 min ceiling lets the agent set an even longer explicit deadline (a full
// `build`/`test-storybook`) while staying under the session wall-clock cap.
const (
	bashDefaultTimeoutMS = "600000"  // 10 minutes
	bashMaxTimeoutMS     = "1200000" // 20 minutes
)

// SecretEnv is the only set of secrets that ever cross the sandbox boundary
// (ADR-0002): the Claude credential and nothing else. LINEAR_API_KEY and
// GH_TOKEN are deliberately absent — Linear access never enters the container,
// and the container no longer pushes (the harness owns all remote git I/O), so
// the host's GH_TOKEN stays host-only. Both Claude credential vars are listed:
// an `sk-ant-api03-` API key (ANTHROPIC_API_KEY, x-api-key auth) and an
// `sk-ant-oat01-` subscription OAuth token (CLAUDE_CODE_OAUTH_TOKEN, Bearer
// auth — an oat token passed as ANTHROPIC_API_KEY is rejected as an invalid
// x-api-key). `docker -e NAME` forwards only host vars that are actually set,
// so whichever one the operator configured flows through and the other is a
// no-op (BEH-316).
var SecretEnv = []string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN"}

// Config describes one sandboxed claude session.
type Config struct {
	// Image is the sandbox image tag.
	Image string
	// ProjectPath is the host path to the herd checkout to bind-mount.
	ProjectPath string
	// WorkDir is the directory the session starts in: the ticket's worktree, so
	// Claude Code loads `.claude/skills`, `.claude/settings.json` and CLAUDE.md
	// from the base commit the worktree was cut from rather than from whatever the
	// host checkout has checked out (#245, ADR-0046). It lies inside ProjectPath,
	// which is still mounted whole. Empty starts the session in the checkout.
	WorkDir string
	// FindingsDir is the host path to this session's findings dropbox dir,
	// mounted at /findings.
	FindingsDir string
	// CacheVolume is the Docker volume name for the optional persistent toolchain
	// cache. Empty omits the cache mount entirely (BEH-635).
	CacheVolume string
	// CacheMountPath is the in-container path CacheVolume mounts at (Consumer-
	// declared). Only used when CacheVolume is set.
	CacheMountPath string
	// Prompt is the `-p` prompt to hand to claude.
	Prompt string
	// Model is the claude `--model` to pin the session to (e.g. "claude-opus-5-5"). Empty
	// omits the flag and lets the CLI fall back to its account default — which is
	// not guaranteed to be Opus, so the harness always sets it (BEH-316).
	Model string
	// ContainerName is an optional `--name` so the harness can `docker kill` the
	// container on timeout.
	ContainerName string
	// NoMCP starts the session with no MCP servers, ignoring those the Consumer's
	// project config declares. A session that drives no browser (a CI fix) would
	// otherwise idle the browser-verification servers beside its test runs (#248).
	NoMCP bool
	// ShmSize is the container's `--shm-size`, the Consumer's `[sandbox]
	// shm_size`. Empty takes DefaultShmSize.
	ShmSize string
	// Role is the kind of session this is, exported as RoleEnv (and ReadOnlyEnv
	// for a read-only role) so the Consumer's hooks can tell them apart (#391).
	Role Role
}

// BuildDockerRunArgs builds the argv (everything after `docker`) to run one
// sandboxed claude session. Secrets are passed by name only (`-e NAME`, no
// value) so they are read from the harness's own environment at spawn time and
// never appear in the process table. The herd checkout is bind-mounted at its
// real host path (ADR-0002) so a worktree's absolute `.git` pointer resolves
// identically inside the container and on the host.
func BuildDockerRunArgs(c Config) []string {
	args := []string{"run", "--rm", "--init", "--shm-size", shmSize(c.ShmSize)}

	if c.ContainerName != "" {
		args = append(args, "--name", c.ContainerName)
	}

	for _, name := range SecretEnv {
		args = append(args, "-e", name)
	}

	// The mount path is the real host path, which the entrypoint stat-s to match
	// the runtime uid to the checkout's owner. It is not a secret, so pass it by
	// value (unlike the `-e NAME` secrets read from the harness env).
	args = append(args, "-e", "PROJECT_PATH="+c.ProjectPath)

	// Give the agent's Bash tool a generous per-command deadline so the first-run
	// `new-worktree.sh` (multi-minute checkout + install on slow I/O) completes in
	// one shot instead of hitting the CLI's short default mid-checkout (BEH-486).
	// Not secrets — passed by value.
	args = append(args,
		"-e", "BASH_DEFAULT_TIMEOUT_MS="+bashDefaultTimeoutMS,
		"-e", "BASH_MAX_TIMEOUT_MS="+bashMaxTimeoutMS,
	)

	// Stamp the harness bot identity on the agent's in-container commits (the
	// handoff commit, any checkpoint). GIT_AUTHOR_*/GIT_COMMITTER_* env take
	// precedence over every git config level, so they override the bind-mounted
	// checkout's placeholder `Test <test@example.com>` LOCAL config that defeats
	// the entrypoint's `git config --global` identity (BEH-579). Not secrets —
	// passed by value.
	args = append(args,
		"-e", "GIT_AUTHOR_NAME="+git.HarnessAuthorName,
		"-e", "GIT_AUTHOR_EMAIL="+git.HarnessAuthorEmail,
		"-e", "GIT_COMMITTER_NAME="+git.HarnessAuthorName,
		"-e", "GIT_COMMITTER_EMAIL="+git.HarnessAuthorEmail,
	)

	args = append(args, gitStatArgs()...)
	args = append(args, roleArgs(c.Role)...)

	args = append(args, "-v", c.ProjectPath+":"+c.ProjectPath)

	// Hide the Consumer's credential file, if it keeps one in the repo. The whole
	// checkout is mounted, so `.agent-harness/.env` would otherwise be a readable
	// file holding the tracker and GitHub tokens that ADR-0001/0002 keep host-side.
	// It must come after the checkout mount, which would otherwise replace it.
	args = append(args, maskArgs(c.ProjectPath)...)

	// The toolchain cache is mounted only when a Consumer declares one (BEH-635):
	// a language with no persistent cache (or a Consumer that opts out) mounts
	// nothing rather than a dead volume.
	if c.CacheVolume != "" {
		args = append(args, "-v", c.CacheVolume+":"+c.CacheMountPath)
		// The entrypoint must chown the volume to the runtime uid: a named volume
		// mounts root-owned on its first use on Linux, and the unprivileged session
		// could not otherwise write it. The base image cannot know the path — it is
		// the Consumer's `[cache].path` — so it is passed by value here.
		args = append(args, "-e", "HARNESS_CACHE_PATH="+c.CacheMountPath)
		args = append(args, corepackHomeArgs(c.CacheMountPath)...)
	}

	// The findings dropbox is mounted only when the tool produces findings.
	// Review emits none (retrospective owns findings, DESIGN.md), so it passes an
	// empty FindingsDir and gets no /findings mount — there is nowhere to write,
	// which keeps its "do not write findings" steering honest.
	if c.FindingsDir != "" {
		args = append(args, "-v", c.FindingsDir+":"+FindingsMountPath)
	}

	workDir := c.WorkDir
	if workDir == "" {
		workDir = c.ProjectPath
	}
	args = append(args,
		"-w", workDir,
		c.Image,
		"claude",
		"-p", c.Prompt,
		"--dangerously-skip-permissions",
		"--output-format", "stream-json",
		"--verbose",
		"--settings", sessionSettings(),
	)

	if c.Model != "" {
		args = append(args, "--model", c.Model)
	}
	// --strict-mcp-config with no --mcp-config: only servers named there, so none.
	if c.NoMCP {
		args = append(args, "--strict-mcp-config")
	}

	return args
}

// GateConfig describes the throwaway container that re-runs the quality gates on
// a reviewed branch, host-side, after the review session exits.
type GateConfig struct {
	// Image is the sandbox image tag (reused — its entrypoint matches the runtime
	// uid to the checkout owner and trusts the repo, which the gate run also needs).
	Image string
	// ProjectPath is the host path to the herd checkout to bind-mount at its real path.
	ProjectPath string
	// WorktreePath is the host path of the feature worktree the gates run against
	// (the branch under review). It resolves into the mounted checkout.
	WorktreePath string
	// CacheVolume is the Docker volume name for the optional persistent toolchain
	// cache, so the gate/install run is a near-instant hardlink op, not a fetch.
	// Empty omits the cache mount (BEH-635).
	CacheVolume string
	// CacheMountPath is the in-container path CacheVolume mounts at. Only used when
	// CacheVolume is set.
	CacheMountPath string
	// ContainerName is an optional `--name` so the harness can `docker kill` it on timeout.
	ContainerName string
	// ShmSize is the container's `--shm-size`, as Config.ShmSize. Empty takes
	// DefaultShmSize.
	ShmSize string
	// IsolatePaths are worktree-relative directories this container must not
	// share with the sandbox session: each gets an empty tmpfs mounted over it
	// (a gate's cache_isolate, #314, ADR-0051). Config validation keeps them
	// inside the worktree.
	IsolatePaths []string
}

// corepackHomeArgs point Corepack's home into the cache volume mounted at
// cachePath. Corepack downloads the package manager a project pins into its home,
// which in a --rm container is gone with the container, so every gate,
// post_create and session fetched it from the registry again, and a network blip
// in that fetch failed the gate before the project's tool ran (#470). On the
// volume the first download is the only one. It overrides a COREPACK_HOME the
// image bakes; with no volume, the image's own stands.
func corepackHomeArgs(cachePath string) []string {
	return []string{"-e", "COREPACK_HOME=" + path.Join(cachePath, "corepack")}
}

// BuildWorktreeCommandArgs builds the argv (everything after `docker`) for a
// throwaway container that runs ONE command in the feature worktree: a
// config-declared named gate, or the Consumer's `post_create` toolchain-setup
// hook (ADR-0008/BEH-636). The two used to be separate exported wrappers whose
// bodies were verified byte-identical; they differ only in which command the
// caller passes, so there is one builder.
//
// The container carries NO secrets at all (not even the Claude credential): it
// runs no model, only the command, so nothing needs to cross the boundary. It
// runs in the worktree (the branch under review), not the main checkout, and
// PROJECT_PATH is passed so a Consumer's env-symlink step can reference the main
// checkout.
//
// The command is the sole source of truth (BEH-634): the harness never prepends a
// toolchain-specific `install && check && typecheck` — the worktree is
// pre-provisioned by a separate post_create run (BEH-490/BEH-641), and each gate
// command runs verbatim from config, so a Go (`go test ./...`) or .NET
// (`dotnet test`) Consumer differs only in config. A Consumer that gates on a
// cheap `typecheck` rather than a memory-heavy full build (herd does, after
// BEH-529) expresses that in its own config, not here; CI's full build is the
// backstop the harness watches post-PR via ci.WatchAndFix.
//
// The command runs under a NON-login `bash -c` so it inherits the image's ENV
// exactly as the agent session (which execs `claude` directly) does: gates and
// sessions must see the same PATH. A login shell would source /etc/profile,
// which on Debian assigns PATH unconditionally and wipes a toolchain directory a
// Consumer's Dockerfile added with `ENV PATH=...` — a green session, then a red
// gate re-run on `command not found` (#38).
//
// For the gate case this is the harness's OWN ground truth — never the agent's
// self-report — and the push gate (DESIGN.md).
func BuildWorktreeCommandArgs(c GateConfig, command string) []string {
	args := []string{"run", "--rm", "--init", "--shm-size", shmSize(c.ShmSize)}

	if c.ContainerName != "" {
		args = append(args, "--name", c.ContainerName)
	}

	// PROJECT_PATH lets the shared entrypoint stat the mount to match the runtime uid
	// to the checkout owner. It is the mount path, not a secret — passed by value.
	args = append(args, "-e", "PROJECT_PATH="+c.ProjectPath)
	args = append(args, gitStatArgs()...)

	args = append(args, "-v", c.ProjectPath+":"+c.ProjectPath)
	// These containers carry no secrets of their own, but the credential file is in
	// the tree rather than the environment, so they need the same mask.
	args = append(args, maskArgs(c.ProjectPath)...)
	if c.CacheVolume != "" {
		args = append(args, "-v", c.CacheVolume+":"+c.CacheMountPath)
		args = append(args, "-e", "HARNESS_CACHE_PATH="+c.CacheMountPath)
		args = append(args, corepackHomeArgs(c.CacheMountPath)...)
	}
	// A cache the gate must not share with the session (herd's Vite dependency
	// cache) is shadowed by a fresh tmpfs, so the gate rebuilds its own and the
	// session's copy in the checkout is never touched (#314). Mode 1777 lets the
	// unprivileged runtime uid write it; the tmpfs goes with the container.
	for _, p := range c.IsolatePaths {
		args = append(args, "--mount", "type=tmpfs,dst="+filepath.Join(c.WorktreePath, filepath.FromSlash(p))+",tmpfs-mode=1777")
	}
	args = append(args,
		"-w", c.WorktreePath,
		c.Image,
		"bash", "-c", command,
	)

	return args
}

// DefaultShmSize is the /dev/shm every sandbox and worktree command container
// gets unless the Consumer's `[sandbox] shm_size` sets another. Docker's own
// default is 64 MB, and headless Chrome keeps its tabs' renderer memory there,
// so a browser-driven story crashed its tabs (#313). The size is a ceiling on a
// tmpfs, not a reservation: an idle container costs nothing for it. A private
// shm rather than --ipc=host, which would hand the container the host's IPC
// namespace.
const DefaultShmSize = "1g"

func shmSize(configured string) string {
	if configured == "" {
		return DefaultShmSize
	}
	return configured
}

// gitStatArgs makes git inside the container ignore the stat fields a bind mount
// does not preserve. The checkout's index is written by host git, and the inode
// and ctime the container sees for the same file differ, so git's racy-index
// check reads a clean tree as dirty and a rebase refuses with phantom "local
// changes would be overwritten" (#151). core.checkStat=minimal with
// core.trustctime=false leaves only whole-second mtime and size, which survive
// the mount. It travels as GIT_CONFIG_COUNT env rather than entrypoint config so
// it outranks every config level and reaches an already-built image on the next
// run — entrypoint.sh changes only land when the base image is republished. Not
// secrets — passed by value.
func gitStatArgs() []string {
	return []string{
		"-e", "GIT_CONFIG_COUNT=2",
		"-e", "GIT_CONFIG_KEY_0=core.checkStat",
		"-e", "GIT_CONFIG_VALUE_0=minimal",
		"-e", "GIT_CONFIG_KEY_1=core.trustctime",
		"-e", "GIT_CONFIG_VALUE_1=false",
	}
}

// BuildImage builds the sandbox image from a Consumer Dockerfile, streaming
// docker's progress so the operator sees the (multi-minute) build rather than a
// silent hang. It is the production builder; Preflight tests inject a fake. The
// dockerfile is passed with `-f` (so a Consumer's `.agent-harness/Dockerfile` is
// found regardless of the context root's own `Dockerfile`), and buildContext is
// the directory the build runs in. docker's output goes to out as well as stderr
// when out is not nil, so a failed build leaves its cause in the run's log dir
// (#507).
//
// The image is labelled with the Dockerfile's fingerprint (DockerfileLabel), which
// is how Preflight later tells an image built from an older Dockerfile — a base
// pin or claude CLI bump since — from a current one.
func BuildImage(image, dockerfile, buildContext string, out io.Writer) error {
	fmt.Fprintf(os.Stderr,
		"building sandbox image %q from %s (first run, pruned, or the Dockerfile changed; this takes a few minutes)…\n",
		image, dockerfile,
	)
	args := []string{"build", "-t", image, "-f", dockerfile}
	if fp, err := DockerfileFingerprint(dockerfile); err == nil {
		args = append(args, "--label", DockerfileLabel+"="+fp)
	}
	cmd := exec.Command("docker", append(args, buildContext)...) // allow-unbounded-exec: docker build can take minutes, streams user-visible progress
	// Build chatter is diagnostic, not harness output — keep it off stdout so a
	// caller parsing stdout (e.g. --dry-run) stays clean.
	var w io.Writer = os.Stderr
	if out != nil {
		w = io.MultiWriter(os.Stderr, out)
	}
	cmd.Stdout = w
	cmd.Stderr = w
	return cmd.Run()
}

// DockerfileLabel is the image label BuildImage stamps with the fingerprint of the
// Dockerfile it built from.
const DockerfileLabel = "org.agent-harness.dockerfile-sha256"

// DockerfileFingerprint is the sha256 of a Dockerfile's bytes. It covers what an
// upgrade changes — the FROM pin on the base and the ARG pins in it — but not
// files the Dockerfile COPYs from the build context.
func DockerfileFingerprint(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// BranchImageTag is the local tag of the image built from a feature branch's own
// Dockerfile: image's repository with its tag (or digest) replaced by
// `branch-<first 12 hex of fp>`. Keying it by fingerprint rather than by branch
// means two branches with the same Dockerfile share one image, and a branch that
// edits its Dockerfile again gets a fresh one. Like the main image it is left
// unreferenced between runs, so the daemon's image prune reclaims it.
func BranchImageTag(image, fp string) string {
	repo := image
	if i := strings.Index(repo, "@"); i >= 0 {
		repo = repo[:i]
	}
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		repo = repo[:i]
	}
	if len(fp) > 12 {
		fp = fp[:12]
	}
	return repo + ":branch-" + fp
}

// WorktreeImage is the image a worktree command (post_create, a gate) runs in
// (#61). When the branch has changed the Consumer Dockerfile itself, running its
// prep and gates in the checkout's pre-change image would test the branch against
// the very environment it fixes: it returns the branch-scoped BranchImageTag and
// branch=true. Otherwise — no Dockerfile declared (a prebuilt image), the same
// Dockerfile as the checkout's, no Dockerfile in the worktree, or a Dockerfile
// only the base changed — it returns image unchanged.
//
// "The branch changed it" takes two tests. The worktree's Dockerfile bytes must
// differ from the checkout's (DockerfileFingerprint), so a branch that changes
// only a file the Dockerfile COPYs still runs in the checkout image. And the
// worktree must differ from its merge-base with origin/main at the Dockerfile
// (branchChangedFile): a branch cut before main moved the Dockerfile on differs
// from the checkout without having touched it, and building its stale copy would
// run its gates on a superseded toolchain (#333). When git cannot answer — no
// repository, no origin/main — the byte comparison alone decides, as before.
func WorktreeImage(image, projectPath, worktreePath, dockerfileRel string) (tag string, branch bool) {
	if dockerfileRel == "" || worktreePath == "" {
		return image, false
	}
	theirs, err := DockerfileFingerprint(filepath.Join(worktreePath, dockerfileRel))
	if err != nil {
		return image, false
	}
	if ours, err := DockerfileFingerprint(filepath.Join(projectPath, dockerfileRel)); err == nil && ours == theirs {
		return image, false
	}
	if changed, err := branchChangedFile(worktreePath, dockerfileRel); err == nil && !changed {
		return image, false
	}
	return BranchImageTag(image, theirs), true
}

// gitReadTimeout bounds the local git reads WorktreeImage makes.
const gitReadTimeout = 30 * time.Second

// branchChangedFile reports whether the worktree's copy of rel differs from the
// one at its branch point, the merge-base of HEAD and origin/main: whether the
// branch's own commits (or its uncommitted edits) changed it, rather than main
// after the branch was cut.
func branchChangedFile(worktreePath, rel string) (bool, error) {
	argv, err := git.HostArgs("-C", worktreePath, "merge-base", "HEAD", git.BaseRef)
	if err != nil {
		return false, err
	}
	out, _, err := proc.Output(gitReadTimeout, "git", argv...)
	if err != nil {
		return false, err
	}
	base := strings.TrimSpace(string(out))
	if argv, err = git.HostArgs("-C", worktreePath, "diff", "--name-only", base, "--", ":(literal)"+filepath.ToSlash(rel)); err != nil {
		return false, err
	}
	out, _, err = proc.Output(gitReadTimeout, "git", argv...)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) != "", nil
}

// PullImage pulls a prebuilt sandbox image, streaming docker's progress. It is
// the production puller for the Consumer path that names a prebuilt `image`
// (rather than committing a Dockerfile); Preflight tests inject a fake.
func PullImage(image string) error {
	fmt.Fprintf(os.Stderr,
		"sandbox image %q not present locally — pulling it now (first run, or it was pruned)…\n",
		image,
	)
	cmd := exec.Command("docker", "pull", image) // allow-unbounded-exec: docker pull can take minutes, streams user-visible progress
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// PreflightConfig describes what Preflight needs to guarantee a runnable sandbox
// image before a run commits to a ticket. Dockerfile selects how a local image
// miss is resolved (ADR-0008): when set, the harness BUILDS the image from the
// Consumer's Dockerfile; when empty, Image is a prebuilt ref the harness PULLS.
// BuildContext is the docker build context (for the build path) and doubles as
// the disk-check path (the checkout filesystem, where worktree + overlay churn
// lands) for both paths. Run/Build/Pull/DiskFree are injected so the check is
// unit-testable; production passes ProbeRunner, BuildImage, PullImage, and
// FreeDiskBytes.
//
// Narrate, when set, receives one line as an image build or pull starts (saying
// why) and one as it ends (with its elapsed time, or the failure), so a
// multi-minute rebuild shows in the run log rather than as an unexplained gap
// between two events (#464); docker's own chatter stays on stderr. Now is the
// clock that times it, time.Now when nil.
//
// BuildLog, when set, is the file a build's docker output is saved to. A failed
// build's error then names it and carries its last lines, so the narration of the
// failure puts the cause in the run log, not only its exit status (#507).
type PreflightConfig struct {
	Image        string
	Dockerfile   string
	BuildContext string
	Run          func(name string, args ...string) ([]byte, error)
	Build        func(image, dockerfile, buildContext string, out io.Writer) error
	BuildLog     string
	Pull         func(image string) error
	DiskFree     func(path string) (uint64, error)
	Narrate      func(message string)
	Now          func() time.Time
}

// timed narrates the start of a build or pull, runs it, and narrates its end:
// `<subject> <done> in 6m21s` on success, `<subject> <verb> failed after 42s: …`
// on failure. With no Narrate it just runs fn.
func (pc PreflightConfig) timed(start, subject, done, verb string, fn func() error) error {
	if pc.Narrate == nil {
		return fn()
	}
	now := pc.Now
	if now == nil {
		now = time.Now
	}
	pc.Narrate(start)
	began := now()
	err := fn()
	elapsed := now().Sub(began).Round(time.Second)
	if err != nil {
		pc.Narrate(fmt.Sprintf("%s %s failed after %s: %v", subject, verb, elapsed, err))
	} else {
		pc.Narrate(fmt.Sprintf("%s %s in %s", subject, done, elapsed))
	}
	return err
}

// PreflightFor builds the production PreflightConfig for a checkout, wiring the
// real Run/Build/Pull/DiskFree. dockerfileRel is the Consumer's checkout-relative
// Dockerfile path (config `dockerfile`): when set, it resolves to an absolute
// Dockerfile + its directory as the build context (the build path); when empty,
// Image is a prebuilt ref to pull and the checkout root is the disk-check path.
func PreflightFor(image, herdPath, dockerfileRel string) PreflightConfig {
	pc := PreflightConfig{
		Image:        image,
		BuildContext: herdPath,
		Run:          ProbeRunner,
		Build:        BuildImage,
		Pull:         PullImage,
		DiskFree:     FreeDiskBytes,
	}
	if dockerfileRel != "" {
		pc.Dockerfile = filepath.Join(herdPath, dockerfileRel)
		pc.BuildContext = filepath.Dir(pc.Dockerfile)
	}
	return pc
}

// Preflight verifies the harness can actually launch a sandbox before it commits
// to a run (claiming the ticket, mutating Linear state) — first that free disk is
// above the floor, then that the Docker daemon is reachable, then that the sandbox
// image is present locally, resolving it on miss by BUILDING (when a Consumer
// Dockerfile is declared) or PULLING (when a prebuilt image is named), and
// rebuilding a built image whose Dockerfile has changed since. A bare
// missing image otherwise surfaces only as exit 125 *after* the ticket is already
// claimed with no worktree (BEH-316); and because every session runs `docker run
// --rm`, the image is left unreferenced between runs, so a `docker system prune -a`
// (or Docker Desktop's "reclaim disk") quietly deletes it — resolve-on-miss makes
// that self-healing instead of a hard failure.
func Preflight(pc PreflightConfig) error {
	// Disk precondition FIRST — before any docker call. A full host disk is the
	// root cause that, downstream, wedges the daemon (overlay2 read-only, exit
	// 125) and fails the findings mkdir (ENOSPC) — opaquely, and after the ticket
	// is claimed (BEH-540). Refuse to launch with an actionable message instead. A
	// statfs error is itself non-fatal: don't block a launch because free space
	// couldn't be read — let the docker probes below run.
	if free, err := pc.DiskFree(pc.BuildContext); err == nil && free < MinFreeDiskBytes {
		return fmt.Errorf(
			"insufficient free disk to launch a sandbox: %d MiB free at %s, need ≥ %d MiB — %s and re-run",
			free>>20, pc.BuildContext, MinFreeDiskBytes>>20, DiskReclaimHint,
		)
	}

	// Daemon reachable? `docker info` is the cheapest call that actually
	// round-trips to the daemon — `docker --version` is client-only and passes
	// even when the daemon is down.
	if out, err := pc.Run("docker", "info"); err != nil {
		return fmt.Errorf(
			"docker daemon not reachable — is Docker Desktop running? (%s)", reasonOr(out, err),
		)
	}

	// Image present? A missing image makes `docker run` try to pull a private/
	// nonexistent repo and die with exit 125. Resolve it (build or pull) first.
	if _, err := pc.Run("docker", "image", "inspect", pc.Image); err != nil {
		if err := pc.resolveMissingImage(); err != nil {
			return err
		}
		// Re-verify: a build/pull that "succeeded" but produced no such tag (wrong
		// context, bad Dockerfile, mistyped ref) would otherwise still die at
		// `docker run`.
		if out, err := pc.Run("docker", "image", "inspect", pc.Image); err != nil {
			what := "pull"
			if pc.Dockerfile != "" {
				what = "build"
			}
			return fmt.Errorf(
				"sandbox image %q still not present after %s — check the image source (%s)",
				pc.Image, what, reasonOr(out, err),
			)
		}
		return nil
	}

	return pc.rebuildIfStale()
}

// rebuildIfStale rebuilds a present image whose DockerfileLabel doesn't match the
// Consumer Dockerfile as it is now — including an image built before the label
// existed. Without it, resolve-on-miss reused the old image forever: an operator
// who upgraded the harness kept running the old base and claude CLI until they
// found `docker rmi` themselves. The pull path has no Dockerfile to compare, and an
// unreadable Dockerfile skips the check, leaving the build to report it.
func (pc PreflightConfig) rebuildIfStale() error {
	if pc.Dockerfile == "" {
		return nil
	}
	want, err := DockerfileFingerprint(pc.Dockerfile)
	if err != nil {
		return nil
	}
	out, err := pc.Run("docker", "image", "inspect", "-f", `{{ index .Config.Labels "`+DockerfileLabel+`" }}`, pc.Image)
	if err == nil && strings.TrimSpace(string(out)) == want {
		return nil
	}
	if err := pc.timed(
		fmt.Sprintf("sandbox image %q is out of date — the Dockerfile changed since the image was built (%s); rebuilding it (this takes a few minutes)", pc.Image, pc.Dockerfile),
		fmt.Sprintf("sandbox image %q", pc.Image), "rebuilt", "rebuild",
		pc.build,
	); err != nil {
		return fmt.Errorf(
			"sandbox image %q is out of date with %s and the rebuild failed — run `docker build -t %s -f %s %s` manually (%s)",
			pc.Image, pc.Dockerfile, pc.Image, pc.Dockerfile, pc.BuildContext, err,
		)
	}
	return nil
}

// buildLogTailLines bounds how much of a failed build's output its error carries.
const buildLogTailLines = 20

// build runs Build, saving its output to BuildLog when one is set. A failure
// that left output there names the file and carries its last lines.
func (pc PreflightConfig) build() error {
	if pc.BuildLog == "" {
		return pc.Build(pc.Image, pc.Dockerfile, pc.BuildContext, nil)
	}
	f, err := os.Create(pc.BuildLog)
	if err != nil {
		return pc.Build(pc.Image, pc.Dockerfile, pc.BuildContext, nil)
	}
	err = pc.Build(pc.Image, pc.Dockerfile, pc.BuildContext, f)
	_ = f.Close()
	if err == nil {
		return nil
	}
	raw, rerr := os.ReadFile(pc.BuildLog)
	if rerr != nil || strings.TrimSpace(string(raw)) == "" {
		return err
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) > buildLogTailLines {
		lines = lines[len(lines)-buildLogTailLines:]
	}
	return fmt.Errorf("%w; docker build output saved to %s, last %d lines:\n%s", err, pc.BuildLog, len(lines), strings.Join(lines, "\n"))
}

// resolveMissingImage builds the image from the Consumer Dockerfile when one is
// declared, else pulls the named prebuilt ref (ADR-0008). Each path surfaces the
// manual recovery command in its error.
func (pc PreflightConfig) resolveMissingImage() error {
	subject := fmt.Sprintf("sandbox image %q", pc.Image)
	if pc.Dockerfile != "" {
		if err := pc.timed(
			fmt.Sprintf("sandbox image %q missing — building it from %s (this takes a few minutes)", pc.Image, pc.Dockerfile),
			subject, "built", "build",
			pc.build,
		); err != nil {
			return fmt.Errorf(
				"sandbox image %q missing and the build failed — run `docker build -t %s -f %s %s` manually (%s)",
				pc.Image, pc.Image, pc.Dockerfile, pc.BuildContext, err,
			)
		}
		return nil
	}
	if err := pc.timed(
		fmt.Sprintf("sandbox image %q missing — pulling it", pc.Image),
		subject, "pulled", "pull",
		func() error { return pc.Pull(pc.Image) },
	); err != nil {
		return fmt.Errorf(
			"sandbox image %q missing and the pull failed — run `docker pull %s` manually, or check the ref/registry auth (%s)",
			pc.Image, pc.Image, err,
		)
	}
	return nil
}

// reasonOr returns docker's own error line from out, falling back to err's text
// when out carries nothing useful.
func reasonOr(out []byte, err error) string {
	if hint := DockerErrorReason(string(out)); hint != "" {
		return hint
	}
	return err.Error()
}

// DockerErrorReason extracts the most informative line from docker's stderr: the
// last non-blank line that isn't docker's generic "See '… --help'." trailer.
// Surfaced on the console — otherwise docker's reason is teed only to the
// transcript and the operator sees a bare exit code (BEH-316).
func DockerErrorReason(stderr string) string {
	lines := strings.Split(stderr, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		t := strings.TrimSpace(lines[i])
		if t == "" || helpTrailerRE.MatchString(t) {
			continue
		}
		return t
	}
	return ""
}
