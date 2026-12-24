package sandbox

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/danoleary/agent-harness/internal/git"
)

// errFake stands in for the non-nil error `exec` returns on a failed command.
var errFake = errors.New("exit status 1")

// valuesForFlag pulls the value following each occurrence of flag (docker's
// `-v A:B` / `-e NAME` are positional pairs).
func valuesForFlag(args []string, flag string) []string {
	var out []string
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			out = append(out, args[i+1])
		}
	}
	return out
}

func baseConfig() Config {
	return Config{
		Image:          "herd-agent-harness:latest",
		ProjectPath:    "/Users/dan/herd",
		FindingsDir:    "/Users/dan/herd/.agent-harness/logs/run-1/findings/BEH-362-tdd",
		CacheVolume:    "herd-pnpm-store",
		CacheMountPath: "/pnpm-store",
		Prompt:         "/tdd Work on BEH-362.",
	}
}

// The toolchain cache is generalized (BEH-635): a Consumer declares both the
// volume name AND its in-container mount path, so a non-pnpm toolchain (NuGet,
// GOMODCACHE) mounts its cache wherever its tooling expects — not a hardcoded
// /pnpm-store.
func TestMountsCacheVolumeAtConfiguredPath(t *testing.T) {
	c := baseConfig()
	c.CacheVolume = "myproj-nuget"
	c.CacheMountPath = "/root/.nuget/packages"
	mounts := valuesForFlag(BuildDockerRunArgs(c), "-v")

	if !slices.Contains(mounts, "myproj-nuget:/root/.nuget/packages") {
		t.Errorf("cache should mount at the configured path, got mounts: %v", mounts)
	}
	// The old hardcoded /pnpm-store path must not leak in for a non-pnpm Consumer.
	for _, m := range mounts {
		if strings.HasSuffix(m, ":/pnpm-store") {
			t.Errorf("no /pnpm-store mount expected for a NuGet cache, got %q", m)
		}
	}
}

// The cache volume is OPTIONAL (BEH-635): a Consumer with no toolchain cache
// mounts nothing rather than a dead volume.
func TestOmitsCacheMountWhenNoCacheVolume(t *testing.T) {
	c := baseConfig()
	c.CacheVolume = ""
	for _, m := range valuesForFlag(BuildDockerRunArgs(c), "-v") {
		if strings.HasPrefix(m, ":") || strings.Contains(m, "pnpm-store") {
			t.Errorf("no cache mount expected when CacheVolume is empty, got %q", m)
		}
	}
}

func TestRunsClaudeWithPromptAndPrintFlags(t *testing.T) {
	c := baseConfig()
	args := BuildDockerRunArgs(c)

	if args[0] != "run" {
		t.Errorf("args[0] = %q, want run", args[0])
	}
	imageIdx := slices.Index(args, c.Image)
	if imageIdx < 0 {
		t.Fatal("image not found in args")
	}
	cmd := args[imageIdx+1:]

	for _, want := range []string{"claude", "-p", c.Prompt, "--dangerously-skip-permissions"} {
		if !slices.Contains(cmd, want) {
			t.Errorf("claude invocation missing %q", want)
		}
	}
	if !strings.Contains(strings.Join(cmd, " "), "--output-format stream-json") {
		t.Error("missing --output-format stream-json")
	}
}

// Review emits no findings (retrospective owns them), so it passes no
// FindingsDir — and the container must then mount no /findings dropbox at all,
// keeping the "do not write findings" steering honest (there's nowhere to write).
func TestOmitsFindingsMountWhenNoFindingsDir(t *testing.T) {
	c := baseConfig()
	c.FindingsDir = ""
	args := BuildDockerRunArgs(c)

	if slices.Contains(args, FindingsMountPath) {
		t.Error("findings mount path must not appear when FindingsDir is empty")
	}
	for _, m := range valuesForFlag(args, "-v") {
		if strings.HasSuffix(m, ":"+FindingsMountPath) {
			t.Errorf("no /findings bind mount expected, got %q", m)
		}
	}
}

func TestMountsFindingsWhenFindingsDirGiven(t *testing.T) {
	c := baseConfig() // FindingsDir is set
	mounts := valuesForFlag(BuildDockerRunArgs(c), "-v")

	if !slices.Contains(mounts, c.FindingsDir+":"+FindingsMountPath) {
		t.Errorf("findings mount expected when FindingsDir is set, got mounts: %v", mounts)
	}
}

// The throwaway gate-re-run container (DESIGN.md: harness re-runs the config-
// declared named gates on the branch) carries NO secrets — not even the Claude
// credential — and runs the config-supplied gate command verbatim in the worktree,
// not the main checkout. BEH-634 makes the command a parameter (was a hardcoded
// `pnpm check && pnpm typecheck`), so a Go/.NET Consumer differs only in config.
func TestGateRunArgsCarryNoSecretsAndRunGateCommandInWorktree(t *testing.T) {
	args := BuildWorktreeCommandArgs(GateConfig{
		Image:          "herd-agent-harness:latest",
		ProjectPath:    "/Users/dan/herd",
		WorktreePath:   "/Users/dan/herd/.claude/worktrees/beh-371",
		CacheVolume:    "herd-pnpm-store",
		CacheMountPath: "/pnpm-store",
		ContainerName:  "example-harness-gate-1",
	}, "pnpm run check")
	joined := strings.Join(args, " ")

	// No credential of any kind crosses into the gate container.
	for _, secret := range []string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "GH_TOKEN", "LINEAR"} {
		if regexp.MustCompile(`(?i)` + secret).MatchString(joined) {
			t.Errorf("gate container must carry no secrets, but argv mentions %q: %v", secret, args)
		}
	}
	// Runs exactly the config-supplied gate command — verbatim, and nothing else.
	// The command is now the sole source of truth (no hardcoded install prefix, no
	// hardcoded typecheck): node_modules is pre-populated by the separate install
	// container (BEH-490), and herd's `pnpm run check` resolves from the worktree
	// root via the committed root package.json passthrough.
	if !strings.Contains(joined, "pnpm run check") {
		t.Errorf("gate args must run the supplied command verbatim, got: %v", args)
	}
	// The command param is the ONLY gate content — the builder must not smuggle in
	// a second hardcoded gate the caller didn't ask for.
	if strings.Contains(joined, "typecheck") {
		t.Errorf("gate must run only the supplied command, not a hardcoded typecheck: %v", args)
	}
	// It must NOT run the full `pnpm run build` — its vite bundling + prerender
	// crawl is memory-heavy and gets OOM-killed (exit 137) in the sandbox even on a
	// correct diff (BEH-407/477/491/519/529), which once blocked a green, reviewed
	// branch from shipping. That guard belongs to the config; the builder just must
	// not inject build itself.
	if strings.Contains(joined, "run build") {
		t.Errorf("gate must not run the OOM-prone `pnpm run build`, got: %v", args)
	}
	// Working dir is the worktree (the branch under review), not the main checkout.
	workdirs := valuesForFlag(args, "-w")
	if len(workdirs) == 0 || !strings.HasPrefix(workdirs[len(workdirs)-1], "/Users/dan/herd/.claude/worktrees/beh-371") {
		t.Errorf("gate must run in the worktree, got -w %v", workdirs)
	}
}

func TestGateRunArgsMountCheckoutAndPnpmStore(t *testing.T) {
	c := GateConfig{
		Image:          "herd-agent-harness:latest",
		ProjectPath:    "/Users/dan/herd",
		WorktreePath:   "/Users/dan/herd/.claude/worktrees/beh-371",
		CacheVolume:    "herd-pnpm-store",
		CacheMountPath: "/pnpm-store",
	}
	mounts := valuesForFlag(BuildWorktreeCommandArgs(c, "pnpm run check"), "-v")

	// The whole checkout is bind-mounted at its real path so the worktree's
	// absolute .git pointer resolves; the pnpm store keeps install near-instant.
	for _, want := range []string{
		c.ProjectPath + ":" + c.ProjectPath,
		c.CacheVolume + ":" + c.CacheMountPath,
	} {
		if !slices.Contains(mounts, want) {
			t.Errorf("gate mounts missing %q, got: %v", want, mounts)
		}
	}
}

// Gates and post_create must see the same PATH as the agent session, which runs
// `claude` directly under the image's ENV. A login shell (`bash -l`) sources
// /etc/profile, and Debian's assigns PATH unconditionally, wiping a toolchain
// directory the Consumer's Dockerfile added with `ENV PATH=...` — the session
// went green and the harness's own gate re-run went red with exit 127 (#38).
func TestWorktreeCommandArgsRunCommandInNonLoginShell(t *testing.T) {
	args := BuildWorktreeCommandArgs(GateConfig{Image: "img"}, "go test ./...")

	want := []string{"img", "bash", "-c", "go test ./..."}
	if got := args[len(args)-len(want):]; !slices.Equal(got, want) {
		t.Errorf("worktree command must run as `bash -c <command>` after the image, got tail %q", got)
	}
}

func TestGateRunArgsNameContainerForKill(t *testing.T) {
	args := BuildWorktreeCommandArgs(GateConfig{ContainerName: "example-harness-gate-1"}, "pnpm run check")
	if !slices.Contains(valuesForFlag(args, "--name"), "example-harness-gate-1") {
		t.Error("gate container must be nameable so the harness can kill it on timeout")
	}
}

// the main checkout (herd's post_create symlinks web/.env.local from $PROJECT_PATH).
func TestPostCreateRunArgsRunCommandInWorktreeWithProjectPathNoSecrets(t *testing.T) {
	postCreate := `for f in .env.local; do ln -sf "$PROJECT_PATH/web/$f" "web/$f"; done; cd web && pnpm install --frozen-lockfile`
	args := BuildWorktreeCommandArgs(GateConfig{
		Image:          "herd-agent-harness:latest",
		ProjectPath:    "/Users/dan/herd",
		WorktreePath:   "/Users/dan/herd/.claude/worktrees/beh-636",
		CacheVolume:    "herd-pnpm-store",
		CacheMountPath: "/pnpm-store",
		ContainerName:  "example-harness-postcreate-1",
	}, postCreate)
	joined := strings.Join(args, " ")

	// Runs the supplied command verbatim.
	if !strings.Contains(joined, "pnpm install --frozen-lockfile") {
		t.Errorf("post_create args must run the supplied command, got: %v", args)
	}
	// Carries PROJECT_PATH so the env-symlink step can reach the main checkout.
	if !slices.Contains(valuesForFlag(args, "-e"), "PROJECT_PATH=/Users/dan/herd") {
		t.Errorf("post_create must pass PROJECT_PATH so env-symlink steps resolve, got: %v", args)
	}
	// No credential of any kind crosses into the post_create container.
	for _, secret := range []string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "GH_TOKEN", "LINEAR"} {
		if regexp.MustCompile(`(?i)` + secret).MatchString(joined) {
			t.Errorf("post_create container must carry no secrets, but argv mentions %q: %v", secret, args)
		}
	}
	// Runs in the worktree (the freshly-created branch), not the main checkout.
	workdirs := valuesForFlag(args, "-w")
	if len(workdirs) == 0 || workdirs[len(workdirs)-1] != "/Users/dan/herd/.claude/worktrees/beh-636" {
		t.Errorf("post_create must run in the worktree, got -w %v", workdirs)
	}
	// Nameable so the harness can kill it on timeout.
	if !slices.Contains(valuesForFlag(args, "--name"), "example-harness-postcreate-1") {
		t.Error("post_create container must be nameable so the harness can kill it on timeout")
	}
}

func TestPinsModelWhenGiven(t *testing.T) {
	c := baseConfig()
	c.Model = "opus"
	models := valuesForFlag(BuildDockerRunArgs(c), "--model")

	if !slices.Contains(models, "opus") {
		t.Errorf("--model opus should be emitted when a model is set, got: %v", models)
	}
}

func TestOmitsModelWhenAbsent(t *testing.T) {
	if slices.Contains(BuildDockerRunArgs(baseConfig()), "--model") {
		t.Error("--model should be omitted when no model is given")
	}
}

// The checkout is bind-mounted at its real host path (ADR-0002), not a synthetic
// container path, so a worktree's absolute `.git` pointer resolves identically in
// the container and on the host.
func TestBindMountsCheckoutAtRealHostPath(t *testing.T) {
	c := baseConfig()
	args := BuildDockerRunArgs(c)
	mounts := valuesForFlag(args, "-v")

	for _, want := range []string{
		c.ProjectPath + ":" + c.ProjectPath,
		c.CacheVolume + ":/pnpm-store",
		c.FindingsDir + ":" + FindingsMountPath,
	} {
		if !slices.Contains(mounts, want) {
			t.Errorf("mounts missing %q", want)
		}
	}

	if workdirs := valuesForFlag(args, "-w"); !slices.Contains(workdirs, c.ProjectPath) {
		t.Errorf("workdir should be the real host path %q, got -w %v", c.ProjectPath, workdirs)
	}
}

// A ticket's session starts in the ticket's worktree, as its gate container does,
// so Claude Code loads `.claude/skills`, `.claude/settings.json` and CLAUDE.md from
// the base commit the worktree was cut from, not from whatever branch the
// operator's host checkout sits on (#245). The checkout stays mounted whole: the
// worktree resolves into it, and the logs and locks live there.
func TestAgentSessionStartsInTheWorktree(t *testing.T) {
	c := baseConfig()
	c.WorkDir = "/Users/dan/herd/.claude/worktrees/beh-362"
	args := BuildDockerRunArgs(c)

	if workdirs := valuesForFlag(args, "-w"); !slices.Equal(workdirs, []string{c.WorkDir}) {
		t.Errorf("-w = %v, want only the worktree %q", workdirs, c.WorkDir)
	}
	if mounts := valuesForFlag(args, "-v"); !slices.Contains(mounts, c.ProjectPath+":"+c.ProjectPath) {
		t.Errorf("mounts %v lost the checkout %q, which the worktree resolves into", mounts, c.ProjectPath)
	}
}

func TestPassesSandboxSecretsByNameButNeverLinear(t *testing.T) {
	args := BuildDockerRunArgs(baseConfig())
	envNames := valuesForFlag(args, "-e")

	if !slices.Contains(envNames, "ANTHROPIC_API_KEY") {
		t.Error("missing ANTHROPIC_API_KEY")
	}
	if !slices.Contains(envNames, "CLAUDE_CODE_OAUTH_TOKEN") {
		t.Error("missing CLAUDE_CODE_OAUTH_TOKEN — oat tokens need Bearer auth, not x-api-key")
	}
	// The container no longer pushes (ADR-0002): only the Claude credential crosses
	// the boundary. GH_TOKEN stays host-only for the harness's own push/PR.
	if slices.Contains(envNames, "GH_TOKEN") {
		t.Error("GH_TOKEN must not cross the sandbox boundary — the container no longer pushes")
	}
	if regexp.MustCompile(`(?i)GH_TOKEN`).MatchString(strings.Join(args, " ")) {
		t.Error("GH_TOKEN may not appear anywhere in the argv")
	}
	if slices.Contains(envNames, "LINEAR_API_KEY") {
		t.Error("LINEAR_API_KEY must never cross the boundary")
	}
	if regexp.MustCompile(`(?i)LINEAR`).MatchString(strings.Join(args, " ")) {
		t.Error("no Linear secret may appear anywhere in the argv")
	}
}

// The entrypoint matches the runtime uid to the checkout's owner by stat-ing the
// mount, so it must know where the checkout landed. With the mount now at the
// real host path, that path is passed in by value as PROJECT_PATH (not a secret).
func TestPassesMountPathToEntrypoint(t *testing.T) {
	c := baseConfig()
	envs := valuesForFlag(BuildDockerRunArgs(c), "-e")

	if !slices.Contains(envs, "PROJECT_PATH="+c.ProjectPath) {
		t.Errorf("entrypoint needs the mount path: expected -e PROJECT_PATH=%s, got %v", c.ProjectPath, envs)
	}
}

// BEH-579: the bind-mounted checkout carries a placeholder `Test
// <test@example.com>` LOCAL git config that overrides the entrypoint's `git
// config --global` identity, so the agent's in-container handoff commit was
// authored AND committed as Test — polluting `git blame`/contributor stats on
// every harness-built PR. The launcher stamps the harness bot identity via
// GIT_AUTHOR_*/GIT_COMMITTER_* env, which take precedence over every git config
// level, so the in-container commit carries an intentional author/committer.
func TestStampsHarnessGitIdentityForAgentCommits(t *testing.T) {
	args := BuildDockerRunArgs(baseConfig())

	for _, name := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		if got := envValue(args, name); got != git.HarnessAuthorName {
			t.Errorf("%s = %q, want the bot identity %q (else the leaked Test identity wins)", name, got, git.HarnessAuthorName)
		}
	}
	for _, email := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		if got := envValue(args, email); got != git.HarnessAuthorEmail {
			t.Errorf("%s = %q, want the bot email %q", email, got, git.HarnessAuthorEmail)
		}
	}
}

func TestNamesContainerWhenGiven(t *testing.T) {
	c := baseConfig()
	c.ContainerName = "example-harness-run1-tdd"
	names := valuesForFlag(BuildDockerRunArgs(c), "--name")

	if !slices.Contains(names, "example-harness-run1-tdd") {
		t.Error("container not named")
	}
}

func TestOmitsNameWhenAbsent(t *testing.T) {
	if slices.Contains(BuildDockerRunArgs(baseConfig()), "--name") {
		t.Error("--name should be omitted when no container name is given")
	}
}

func TestSecretsPassedByNameOnly(t *testing.T) {
	args := BuildDockerRunArgs(baseConfig())

	if !slices.Contains(args, "ANTHROPIC_API_KEY") {
		t.Error("ANTHROPIC_API_KEY should be passed by name")
	}
	// `-e NAME` (docker reads the value from the harness env), not `-e NAME=value`.
	if strings.Contains(strings.Join(args, " "), "ANTHROPIC_API_KEY=") {
		t.Error("secret value must not be embedded in the argv")
	}
}

// envValue pulls the value of a `-e NAME=value` pair from the argv, returning
// "" if the var is absent or passed by name only (`-e NAME`).
func envValue(args []string, name string) string {
	for _, e := range valuesForFlag(args, "-e") {
		if k, v, ok := strings.Cut(e, "="); ok && k == name {
			return v
		}
	}
	return ""
}

// The agent runs new-worktree.sh through Claude Code's Bash tool, whose
// per-command deadline defaults to 2 min (BASH_DEFAULT_TIMEOUT_MS, per the CLI
// docs) — too short for the first-run 1428-file checkout + frozen install +
// Playwright Chromium on slow I/O, which spuriously timed out and burned a turn
// on a re-run (BEH-486, follow-up to BEH-480, where this sandbox hit a ~3m20s
// wall). The launcher raises that default by passing BASH_DEFAULT_TIMEOUT_MS into
// the container, generous enough to finish setup in one shot. The 200_000ms bound
// below is a conservative floor: above both the 2-min documented default and the
// ~3m20s historically observed in-sandbox.
func TestRaisesBashCommandDeadlineAboveTheTimingOutDefault(t *testing.T) {
	v := envValue(BuildDockerRunArgs(baseConfig()), "BASH_DEFAULT_TIMEOUT_MS")
	if v == "" {
		t.Fatal("BASH_DEFAULT_TIMEOUT_MS must be passed into the agent container so new-worktree.sh gets a generous deadline")
	}
	ms, err := strconv.Atoi(v)
	if err != nil {
		t.Fatalf("BASH_DEFAULT_TIMEOUT_MS must be an integer ms value, got %q", v)
	}
	// Must comfortably exceed the short default that was timing out — 200_000ms is
	// a conservative floor above both the 2-min documented default and the ~3m20s
	// this sandbox historically hit (BEH-480).
	if ms <= 200_000 {
		t.Errorf("BASH_DEFAULT_TIMEOUT_MS = %d ms, want > 200000 (above the short default that timed out)", ms)
	}
}

// The raised default is only honoured if the ceiling is at least as high —
// Claude Code clamps a default above BASH_MAX_TIMEOUT_MS back down to the max,
// which would silently defeat the fix. The launcher must lift the ceiling too.
func TestBashTimeoutCeilingIsAtLeastTheRaisedDefault(t *testing.T) {
	args := BuildDockerRunArgs(baseConfig())
	def, err1 := strconv.Atoi(envValue(args, "BASH_DEFAULT_TIMEOUT_MS"))
	max, err2 := strconv.Atoi(envValue(args, "BASH_MAX_TIMEOUT_MS"))
	if err1 != nil || err2 != nil {
		t.Fatalf("both BASH_*_TIMEOUT_MS must be integer ms values, got default=%q max=%q",
			envValue(args, "BASH_DEFAULT_TIMEOUT_MS"), envValue(args, "BASH_MAX_TIMEOUT_MS"))
	}
	if max < def {
		t.Errorf("BASH_MAX_TIMEOUT_MS (%d) must be >= BASH_DEFAULT_TIMEOUT_MS (%d), else the raised default is clamped away", max, def)
	}
}

func TestDockerErrorReason(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"empty", "", ""},
		{"blank only", "\n  \n\t\n", ""},
		{"single", "hello", "hello"},
		{"trailing newline", "a\nb\n", "b"},
		{"trailing blanks trimmed", "real reason\n\n  \n", "real reason"},
		{"inner blanks ignored", "first\n\nlast", "last"},
		{"trims the returned line", "  spaced  \n", "spaced"},
		// docker prints the real cause, then a generic help trailer — skip it.
		{
			"skips help trailer",
			"Unable to find image 'x:latest' locally\ndocker: Error response from daemon: pull access denied for x.\nSee 'docker run --help'.",
			"docker: Error response from daemon: pull access denied for x.",
		},
		{"help trailer only falls through to prior line", "the cause\nSee 'docker run --help'", "the cause"},
		{"all help trailers yield empty", "See 'docker run --help'.\nSee 'docker run --help'.", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := DockerErrorReason(c.in); got != c.want {
				t.Errorf("DockerErrorReason(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestIsRetryableStartFailure(t *testing.T) {
	cases := []struct {
		name, reason string
		want         bool
	}{
		// The reported BEH-542 signature: overlay2 teardown failing because the
		// store went read-only under disk/IO pressure — environmental & transient.
		{
			"overlay2 read-only teardown",
			`driver "overlay2" failed to remove root filesystem: unlinkat /var/lib/docker/overlay2/abc/merged: read-only file system`,
			true,
		},
		{"bare read-only file system", "write /var/lib/docker/...: read-only file system", true},
		{"mixed case EROFS", "Read-Only File System", true},
		// The reported BEH-547/BEH-550 signature: the container vanished mid-session
		// under memory pressure and the engine reported the wait failing on a severed
		// stream — environmental & transient, the same class as the 137 OOM-kill but
		// surfaced as an exit-125 launch failure, recoverable on a bare retry.
		{"container wait unexpected EOF", "error waiting for container: unexpected EOF", true},
		{"wrapped container wait EOF", `level=error msg="error waiting for container: unexpected EOF"`, true},
		{"mixed case container wait EOF", "error Waiting For Container: Unexpected EOF", true},
		// Genuine, terminal 125s carry none of the transient signatures.
		{"daemon down", "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?", false},
		{"image missing", "Unable to find image 'herd-agent-harness:latest' locally", false},
		{"bad flag", "unknown flag: --nope", false},
		// A bare "unexpected EOF" without the container-wait context is a config/parse
		// fault, not the engine wedge — terminal, so the match stays anchored on
		// "waiting for container".
		{"unrelated parse EOF", "yaml: line 3: unexpected EOF", false},
		{"empty", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := IsRetryableStartFailure(c.reason); got != c.want {
				t.Errorf("IsRetryableStartFailure(%q) = %v, want %v", c.reason, got, c.want)
			}
		})
	}
}

const (
	testImage      = "herd-agent-harness:latest"
	testContext    = "/herd/agent-harness"
	testDockerfile = "/herd/agent-harness/Dockerfile"
)

// pf is the BUILD-path PreflightConfig the existing tests exercise: a Dockerfile
// is declared, so an image miss is resolved by building. Pull is a no-op (never
// reached on the build path); pull-path tests construct PreflightConfig directly
// with Dockerfile:"" and their own Pull.
func pf(run func(string, ...string) ([]byte, error), build func(image, dockerfile, buildContext string, out io.Writer) error, disk func(string) (uint64, error)) PreflightConfig {
	return PreflightConfig{
		Image:        testImage,
		Dockerfile:   testDockerfile,
		BuildContext: testContext,
		Run:          run,
		Build:        build,
		Pull:         func(string) error { return nil },
		DiskFree:     disk,
	}
}

// noPull is a puller that fails the test if invoked — for the build path, where
// the image is resolved by building and pull must never be called.
func noPull(t *testing.T) func(string) error {
	return func(image string) error {
		t.Helper()
		t.Errorf("pull should not be called on the build path (image=%q)", image)
		return nil
	}
}

// reply is one canned docker response. A reply of {nil,nil} means "succeeds
// with no output".
type reply struct {
	out []byte
	err error
}

// fakeDocker routes by the docker sub-command so a test can fail just `info` or
// just `image inspect` while letting the other pass. The "image" verb accepts a
// *sequence* of replies (popped per call) so a test can model "inspect fails,
// then — after a build — succeeds"; a single reply is reused for every call.
func fakeDocker(byVerb map[string][]reply, calls *[]string) func(string, ...string) ([]byte, error) {
	return func(name string, args ...string) ([]byte, error) {
		if calls != nil {
			*calls = append(*calls, strings.Join(append([]string{name}, args...), " "))
		}
		verb := ""
		if len(args) > 0 {
			verb = args[0] // "info" or "image"
		}
		seq := byVerb[verb]
		if len(seq) == 0 {
			return nil, nil
		}
		r := seq[0]
		if len(seq) > 1 {
			byVerb[verb] = seq[1:] // consume; last reply sticks
		}
		return r.out, r.err
	}
}

// one wraps a single reply reused for every call to a verb.
func one(out []byte, err error) []reply { return []reply{{out, err}} }

// noBuild is a builder that fails the test if invoked — for the paths where the
// image is already present and no build should happen.
func noBuild(t *testing.T) func(string, string, string, io.Writer) error {
	return func(image, _, _ string, _ io.Writer) error {
		t.Helper()
		t.Errorf("build should not be called when the image is present (image=%q)", image)
		return nil
	}
}

func TestPreflightOKWhenDaemonAndImagePresent(t *testing.T) {
	run := fakeDocker(map[string][]reply{
		"info":  one([]byte("Server Version: 27.0.0"), nil),
		"image": one([]byte(`[{"Id":"sha256:abc"}]`), nil),
	}, nil)
	if err := Preflight(pf(run, noBuild(t), plentyDisk)); err != nil {
		t.Errorf("Preflight should pass when daemon is up and image is present, got: %v", err)
	}
}

func TestPreflightSurfacesDaemonDownReason(t *testing.T) {
	run := fakeDocker(map[string][]reply{
		"info": one(
			[]byte("Client: Docker Engine\n\nCannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?\n"),
			errFake,
		),
	}, nil)
	err := Preflight(pf(run, noBuild(t), plentyDisk))
	if err == nil {
		t.Fatal("Preflight should fail when the daemon is unreachable")
	}
	if !strings.Contains(err.Error(), "Is the docker daemon running?") {
		t.Errorf("error should carry docker's own reason, got: %v", err)
	}
	if !strings.Contains(err.Error(), "Docker Desktop") {
		t.Errorf("error should hint at Docker Desktop, got: %v", err)
	}
}

func TestPreflightBuildsImageOnMiss(t *testing.T) {
	var builtImage, builtDockerfile, builtContext string
	builds := 0
	build := func(image, dockerfile, buildContext string, _ io.Writer) error {
		builds++
		builtImage, builtDockerfile, builtContext = image, dockerfile, buildContext
		return nil
	}
	// inspect fails first (missing), then succeeds (after the build).
	run := fakeDocker(map[string][]reply{
		"info": one([]byte("Server Version: 27.0.0"), nil),
		"image": {
			{[]byte("Error: No such image: herd-agent-harness:latest"), errFake},
			{[]byte(`[{"Id":"sha256:abc"}]`), nil},
		},
	}, nil)
	if err := Preflight(pf(run, build, plentyDisk)); err != nil {
		t.Fatalf("Preflight should build the image on miss and pass, got: %v", err)
	}
	if builds != 1 {
		t.Errorf("build should be called exactly once, got %d", builds)
	}
	if builtImage != testImage || builtDockerfile != testDockerfile || builtContext != testContext {
		t.Errorf("build called with (%q, %q, %q), want (%q, %q, %q)", builtImage, builtDockerfile, builtContext, testImage, testDockerfile, testContext)
	}
}

func TestPreflightSurfacesBuildFailure(t *testing.T) {
	run := fakeDocker(map[string][]reply{
		"info":  one([]byte("Server Version: 27.0.0"), nil),
		"image": one([]byte("Error: No such image: herd-agent-harness:latest"), errFake),
	}, nil)
	build := func(string, string, string, io.Writer) error { return errFake }
	err := Preflight(pf(run, build, plentyDisk))
	if err == nil {
		t.Fatal("Preflight should fail when the build fails")
	}
	if !strings.Contains(err.Error(), testImage) || !strings.Contains(err.Error(), testContext) {
		t.Errorf("error should name the image and build context, got: %v", err)
	}
	if !strings.Contains(err.Error(), "docker build") {
		t.Errorf("error should give the manual build command, got: %v", err)
	}
}

func TestPreflightFailsWhenImageAbsentAfterBuild(t *testing.T) {
	// A build that "succeeds" but produces no such tag (wrong context/Dockerfile)
	// must still fail rather than fall through to a doomed `docker run`.
	run := fakeDocker(map[string][]reply{
		"info":  one([]byte("Server Version: 27.0.0"), nil),
		"image": one([]byte("Error: No such image: herd-agent-harness:latest"), errFake),
	}, nil)
	build := func(string, string, string, io.Writer) error { return nil }
	err := Preflight(pf(run, build, plentyDisk))
	if err == nil {
		t.Fatal("Preflight should fail when the image is still absent after a 'successful' build")
	}
	if !strings.Contains(err.Error(), "still not present after build") {
		t.Errorf("error should flag the post-build absence, got: %v", err)
	}
}

// A Consumer that names a prebuilt image (no Dockerfile) has its image PULLED on
// a local miss, not built (ADR-0008). Preflight must call pull, never build.
func TestPreflightPullsImageOnMissWhenNoDockerfile(t *testing.T) {
	var pulledImage string
	pulls := 0
	// inspect fails first (missing), then succeeds (after the pull).
	run := fakeDocker(map[string][]reply{
		"info": one([]byte("Server Version: 27.0.0"), nil),
		"image": {
			{[]byte("Error: No such image: myproj/sandbox:1.2.3"), errFake},
			{[]byte(`[{"Id":"sha256:abc"}]`), nil},
		},
	}, nil)
	pc := PreflightConfig{
		Image:        "myproj/sandbox:1.2.3",
		Dockerfile:   "", // prebuilt ref => pull path
		BuildContext: testContext,
		Run:          run,
		Build: func(string, string, string, io.Writer) error {
			t.Errorf("build must not be called on the pull path")
			return nil
		},
		Pull:     func(image string) error { pulls++; pulledImage = image; return nil },
		DiskFree: plentyDisk,
	}
	if err := Preflight(pc); err != nil {
		t.Fatalf("Preflight should pull the image on miss and pass, got: %v", err)
	}
	if pulls != 1 || pulledImage != "myproj/sandbox:1.2.3" {
		t.Errorf("pull called %d time(s) with %q, want 1 with the prebuilt ref", pulls, pulledImage)
	}
}

func TestPreflightSurfacesPullFailure(t *testing.T) {
	run := fakeDocker(map[string][]reply{
		"info":  one([]byte("Server Version: 27.0.0"), nil),
		"image": one([]byte("Error: No such image: myproj/sandbox:1.2.3"), errFake),
	}, nil)
	pc := PreflightConfig{
		Image:        "myproj/sandbox:1.2.3",
		BuildContext: testContext,
		Run:          run,
		Build:        noBuild(t),
		Pull:         func(string) error { return errFake },
		DiskFree:     plentyDisk,
	}
	err := Preflight(pc)
	if err == nil {
		t.Fatal("Preflight should fail when the pull fails")
	}
	if !strings.Contains(err.Error(), "myproj/sandbox:1.2.3") || !strings.Contains(err.Error(), "docker pull") {
		t.Errorf("error should name the image and the manual pull command, got: %v", err)
	}
}

// The build path must never pull — a Consumer that commits a Dockerfile builds it.
func TestPreflightBuildsNotPullsWhenDockerfileGiven(t *testing.T) {
	run := fakeDocker(map[string][]reply{
		"info": one([]byte("Server Version: 27.0.0"), nil),
		"image": {
			{[]byte("Error: No such image: herd-agent-harness:latest"), errFake},
			{[]byte(`[{"Id":"sha256:abc"}]`), nil},
		},
	}, nil)
	pc := pf(run, func(string, string, string, io.Writer) error { return nil }, plentyDisk)
	pc.Pull = noPull(t) // fails the test if pull is called on the build path
	if err := Preflight(pc); err != nil {
		t.Fatalf("Preflight build path should pass, got: %v", err)
	}
}

func TestPreflightDoesNotInspectImageWhenDaemonDown(t *testing.T) {
	var calls []string
	run := fakeDocker(map[string][]reply{
		"info": one(nil, errFake),
	}, &calls)
	_ = Preflight(pf(run, noBuild(t), plentyDisk))
	// A down daemon should short-circuit before the image check — no point
	// inspecting an image we can't run anyway.
	if len(calls) != 1 || calls[0] != "docker info" {
		t.Errorf("Preflight should stop after `docker info` fails, got calls: %v", calls)
	}
}

func TestPreflightProbesDaemonNotClientVersion(t *testing.T) {
	var calls []string
	run := fakeDocker(map[string][]reply{
		"info":  one(nil, nil),
		"image": one(nil, nil),
	}, &calls)
	_ = Preflight(pf(run, noBuild(t), plentyDisk))
	// `docker info` round-trips to the daemon; `docker --version` is client-only
	// and would pass even with the daemon down.
	if len(calls) == 0 || calls[0] != "docker info" {
		t.Errorf("Preflight should probe with `docker info` first, got: %v", calls)
	}
	if len(calls) < 2 || calls[1] != "docker image inspect "+testImage {
		t.Errorf("Preflight should then inspect the image, got: %v", calls)
	}
}

func TestPreflightFallsBackToErrWhenNoOutput(t *testing.T) {
	run := fakeDocker(map[string][]reply{
		"info": one(nil, errFake),
	}, nil)
	err := Preflight(pf(run, noBuild(t), plentyDisk))
	if err == nil || !strings.Contains(err.Error(), errFake.Error()) {
		t.Errorf("Preflight should fall back to the runner error when there is no output, got: %v", err)
	}
}

// plentyDisk / scantDisk are diskFree stand-ins for Preflight: one reports far
// more free space than the floor, the other far less. The disk-agnostic Preflight
// tests pass plentyDisk so the new precondition never trips them.
func plentyDisk(string) (uint64, error) { return MinFreeDiskBytes * 4, nil }
func scantDisk(string) (uint64, error)  { return MinFreeDiskBytes / 2, nil }

func TestPreflightRefusesToLaunchWhenDiskBelowFloor(t *testing.T) {
	run := fakeDocker(map[string][]reply{
		"info":  one([]byte("Server Version: 27.0.0"), nil),
		"image": one([]byte(`[{"Id":"sha256:abc"}]`), nil),
	}, nil)
	err := Preflight(pf(run, noBuild(t), scantDisk))
	if err == nil {
		t.Fatal("Preflight should refuse to launch when free disk is below the floor")
	}
}

// The disk check is the cheapest precondition and the root cause of the opaque
// downstream docker failures — so it must short-circuit before any docker call,
// not after a (possibly slow / wedged) `docker info`.
func TestPreflightChecksDiskBeforeTouchingDocker(t *testing.T) {
	var calls []string
	run := fakeDocker(map[string][]reply{
		"info":  one([]byte("Server Version: 27.0.0"), nil),
		"image": one([]byte(`[{"Id":"sha256:abc"}]`), nil),
	}, &calls)
	_ = Preflight(pf(run, noBuild(t), scantDisk))
	if len(calls) != 0 {
		t.Errorf("Preflight should fail on the disk floor before any docker call, got calls: %v", calls)
	}
}

// The actionable message must name how much is free, where, and the reclaim steps
// — otherwise the operator is left with a bare "insufficient disk" and no next move.
func TestPreflightDiskErrorIsActionable(t *testing.T) {
	run := fakeDocker(map[string][]reply{}, nil)
	err := Preflight(pf(run, noBuild(t), scantDisk))
	if err == nil {
		t.Fatal("expected a disk-floor error")
	}
	// The cache/worktree reclaims are often NOT the real culprit for the harness —
	// its `docker run` sandboxes accrete stale build cache / unreferenced images,
	// which is frequently the largest consumer — so the hint must also point at
	// the Docker reclaims (BEH-566).
	for _, want := range []string{testContext, "MiB", "cache.prune_command", "worktrees", "docker builder prune", "docker system prune"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("disk error should mention %q, got: %v", want, err)
		}
	}
	// The Docker commands are harness facts and stay literal; the cache reclaim is
	// a Consumer fact, so the hint must point at their declared command rather than
	// print one toolchain's to every operator (BEH-641).
	if strings.Contains(err.Error(), "pnpm") {
		t.Errorf("the disk hint must not name one Consumer's toolchain, got: %v", err)
	}
}

// A statfs failure (unreadable path, exotic FS) must NOT block a launch — free
// space simply couldn't be read, which is not evidence the disk is full. Preflight
// falls through to the docker probes.
func TestPreflightProceedsWhenDiskProbeErrors(t *testing.T) {
	run := fakeDocker(map[string][]reply{
		"info":  one([]byte("Server Version: 27.0.0"), nil),
		"image": one([]byte(`[{"Id":"sha256:abc"}]`), nil),
	}, nil)
	probeErr := func(string) (uint64, error) { return 0, errFake }
	if err := Preflight(pf(run, noBuild(t), probeErr)); err != nil {
		t.Errorf("a statfs error should not block launch, got: %v", err)
	}
}

// Exactly at the floor is enough — the guard only refuses strictly below it.
func TestPreflightAllowsLaunchAtTheFloor(t *testing.T) {
	run := fakeDocker(map[string][]reply{
		"info":  one([]byte("Server Version: 27.0.0"), nil),
		"image": one([]byte(`[{"Id":"sha256:abc"}]`), nil),
	}, nil)
	atFloor := func(string) (uint64, error) { return MinFreeDiskBytes, nil }
	if err := Preflight(pf(run, noBuild(t), atFloor)); err != nil {
		t.Errorf("Preflight should allow launch with free space exactly at the floor, got: %v", err)
	}
}

// staleFixture writes a real Dockerfile so the staleness check has something to
// fingerprint, and returns the build-path config for it plus that fingerprint.
func staleFixture(t *testing.T, run func(string, ...string) ([]byte, error), build func(string, string, string, io.Writer) error) (PreflightConfig, string) {
	t.Helper()
	df := filepath.Join(t.TempDir(), "Dockerfile")
	if err := os.WriteFile(df, []byte("FROM ghcr.io/danoleary/agent-harness-base:0.6.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp, err := DockerfileFingerprint(df)
	if err != nil {
		t.Fatal(err)
	}
	pc := pf(run, build, plentyDisk)
	pc.Dockerfile, pc.BuildContext = df, filepath.Dir(df)
	return pc, fp
}

// An image built from an older Dockerfile (a base pin or CLI bump since) is
// rebuilt, not reused: resolve-on-miss alone kept every upgraded operator on the
// old base until they found `docker rmi` themselves.
func TestPreflightRebuildsAnImageBuiltFromAnOlderDockerfile(t *testing.T) {
	builds := 0
	build := func(string, string, string, io.Writer) error { builds++; return nil }
	run := fakeDocker(map[string][]reply{
		"info": one([]byte("Server Version: 27.0.0"), nil),
		"image": {
			{[]byte(`[{"Id":"sha256:abc"}]`), nil}, // present
			{[]byte("0123stale\n"), nil},           // ...but labelled with another Dockerfile
		},
	}, nil)
	pc, _ := staleFixture(t, run, build)
	if err := Preflight(pc); err != nil {
		t.Fatalf("Preflight() = %v, want a rebuild then pass", err)
	}
	if builds != 1 {
		t.Errorf("builds = %d, want 1 (the image is stale)", builds)
	}
}

// An image that predates the label (`<no value>`) is treated as stale too.
func TestPreflightRebuildsAnUnlabelledImage(t *testing.T) {
	builds := 0
	run := fakeDocker(map[string][]reply{
		"info":  one(nil, nil),
		"image": {{nil, nil}, {[]byte("<no value>\n"), nil}},
	}, nil)
	pc, _ := staleFixture(t, run, func(string, string, string, io.Writer) error { builds++; return nil })
	if err := Preflight(pc); err != nil || builds != 1 {
		t.Errorf("Preflight() = %v with %d builds, want nil and 1", err, builds)
	}
}

// An image whose label matches the current Dockerfile is reused as-is.
func TestPreflightReusesAnImageBuiltFromTheCurrentDockerfile(t *testing.T) {
	var calls []string
	byVerb := map[string][]reply{"info": one(nil, nil)}
	pc, fp := staleFixture(t, fakeDocker(byVerb, &calls), noBuild(t))
	byVerb["image"] = []reply{{nil, nil}, {[]byte(fp + "\n"), nil}}
	if err := Preflight(pc); err != nil {
		t.Errorf("Preflight() = %v, want nil", err)
	}
	if !strings.Contains(strings.Join(calls, "\n"), DockerfileLabel) {
		t.Errorf("Preflight never read the image's %s label; calls = %v", DockerfileLabel, calls)
	}
}

// A failed rebuild names the image as stale and gives the manual command.
func TestPreflightSurfacesAFailedRebuild(t *testing.T) {
	run := fakeDocker(map[string][]reply{
		"info":  one(nil, nil),
		"image": {{nil, nil}, {[]byte("old\n"), nil}},
	}, nil)
	pc, _ := staleFixture(t, run, func(string, string, string, io.Writer) error { return errFake })
	err := Preflight(pc)
	if err == nil || !strings.Contains(err.Error(), "out of date") || !strings.Contains(err.Error(), "docker build") {
		t.Errorf("Preflight() = %v, want an out-of-date rebuild failure with the manual command", err)
	}
}

// steppingClock returns start on its first call and start+each step after, so a
// test can pin the elapsed time Preflight narrates.
func steppingClock(steps ...time.Duration) func() time.Time {
	start := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	calls := 0
	return func() time.Time {
		at := start
		if calls > 0 && calls <= len(steps) {
			at = start.Add(steps[calls-1])
		}
		calls++
		return at
	}
}

// The #464 incident: a harness upgrade changed the sandbox Dockerfile, so the
// checkout image's fingerprint label was stale and Preflight spent 6m21s
// rebuilding it with nothing in the run log between `fetched` and `already
// claimed`. Both ends of the rebuild must now be narrated, with why and how long.
func TestPreflightNarratesAStaleRebuildWithItsDuration(t *testing.T) {
	run := fakeDocker(map[string][]reply{
		"info":  one([]byte("Server Version: 27.0.0"), nil),
		"image": {{[]byte(`[{"Id":"sha256:abc"}]`), nil}, {[]byte("0123stale\n"), nil}},
	}, nil)
	var events []string
	built := false
	pc, _ := staleFixture(t, run, func(string, string, string, io.Writer) error {
		if len(events) != 1 {
			t.Errorf("the build-start event should be narrated before the build runs; events = %q", events)
		}
		built = true
		return nil
	})
	pc.Narrate = func(m string) { events = append(events, m) }
	pc.Now = steppingClock(6*time.Minute + 21*time.Second + 400*time.Millisecond)
	if err := Preflight(pc); err != nil || !built {
		t.Fatalf("Preflight() = %v (built %v), want a rebuild then pass", err, built)
	}
	if len(events) != 2 {
		t.Fatalf("events = %q, want a start and an end", events)
	}
	if !strings.Contains(events[0], testImage) || !strings.Contains(events[0], "Dockerfile changed since the image was built") {
		t.Errorf("start event = %q, want it to name the image and say its Dockerfile changed", events[0])
	}
	if want := "sandbox image " + strconv.Quote(testImage) + " rebuilt in 6m21s"; events[1] != want {
		t.Errorf("end event = %q, want %q", events[1], want)
	}
}

// A missing image is built with its own reason, and a failure is narrated with
// its elapsed time rather than a success line.
func TestPreflightNarratesABuildOnMissAndItsFailure(t *testing.T) {
	run := fakeDocker(map[string][]reply{
		"info":  one(nil, nil),
		"image": one([]byte("Error: No such image: herd-agent-harness:latest"), errFake),
	}, nil)
	var events []string
	pc := pf(run, func(string, string, string, io.Writer) error { return errFake }, plentyDisk)
	pc.Narrate = func(m string) { events = append(events, m) }
	pc.Now = steppingClock(42 * time.Second)
	if err := Preflight(pc); err == nil {
		t.Fatal("Preflight should fail when the build fails")
	}
	if len(events) != 2 {
		t.Fatalf("events = %q, want a start and a failure", events)
	}
	if !strings.Contains(events[0], "missing") || !strings.Contains(events[0], testDockerfile) {
		t.Errorf("start event = %q, want it to say the image is missing and name the Dockerfile", events[0])
	}
	if !strings.Contains(events[1], "build failed after 42s") || !strings.Contains(events[1], errFake.Error()) {
		t.Errorf("end event = %q, want the failure with its elapsed time and reason", events[1])
	}
}

// #507: a branch image build failed after a few minutes, and the run log held
// only its exit status. docker's output now goes to BuildLog as well as stderr,
// and a failure's narration and error carry the file's path and its tail, so the
// cause is in run.jsonl.
func TestPreflightSavesAFailedBuildsOutputAndNarratesItsTail(t *testing.T) {
	run := fakeDocker(map[string][]reply{
		"info":  one(nil, nil),
		"image": one([]byte("Error: No such image: herd-agent-harness:latest"), errFake),
	}, nil)
	build := func(_, _, _ string, out io.Writer) error {
		fmt.Fprintln(out, "#7 [3/9] RUN corepack prepare pnpm@10.4.1 --activate")
		fmt.Fprintln(out, "#7 ERROR: process \"/bin/sh -c corepack prepare pnpm@10.4.1 --activate\" did not complete successfully: exit code: 1")
		return errors.New("exit status 1")
	}
	var events []string
	pc := pf(run, build, plentyDisk)
	pc.Narrate = func(m string) { events = append(events, m) }
	pc.BuildLog = filepath.Join(t.TempDir(), "image-build.log")

	err := Preflight(pc)

	if err == nil {
		t.Fatal("Preflight should fail when the build fails")
	}
	saved, rerr := os.ReadFile(pc.BuildLog)
	if rerr != nil || !strings.Contains(string(saved), "corepack prepare pnpm@10.4.1") {
		t.Fatalf("build log = %q, %v; want docker's output saved", saved, rerr)
	}
	for name, got := range map[string]string{"error": err.Error(), "narration": strings.Join(events, "\n")} {
		for _, want := range []string{pc.BuildLog, "did not complete successfully: exit code: 1"} {
			if !strings.Contains(got, want) {
				t.Errorf("%s = %q, want it to carry %q", name, got, want)
			}
		}
	}
}

// A pull on a miss is narrated the same way: it is the same silent wait.
func TestPreflightNarratesAPullOnMiss(t *testing.T) {
	run := fakeDocker(map[string][]reply{
		"info":  one(nil, nil),
		"image": {{nil, errFake}, {nil, nil}},
	}, nil)
	var events []string
	pc := pf(run, noBuild(t), plentyDisk)
	pc.Dockerfile = ""
	pc.Narrate = func(m string) { events = append(events, m) }
	pc.Now = steppingClock(3 * time.Second)
	if err := Preflight(pc); err != nil {
		t.Fatalf("Preflight() = %v, want a pull then pass", err)
	}
	if len(events) != 2 || !strings.Contains(events[0], "pulling") || !strings.HasSuffix(events[1], "pulled in 3s") {
		t.Errorf("events = %q, want a pull start and `pulled in 3s`", events)
	}
}

// An image built from the current Dockerfile needs no build, so nothing is
// narrated: the run log stays as quiet as it was.
func TestPreflightNarratesNothingWhenTheFingerprintMatches(t *testing.T) {
	byVerb := map[string][]reply{"info": one(nil, nil)}
	pc, fp := staleFixture(t, fakeDocker(byVerb, nil), noBuild(t))
	byVerb["image"] = []reply{{nil, nil}, {[]byte(fp + "\n"), nil}}
	var events []string
	pc.Narrate = func(m string) { events = append(events, m) }
	if err := Preflight(pc); err != nil {
		t.Fatalf("Preflight() = %v, want nil", err)
	}
	if len(events) != 0 {
		t.Errorf("events = %q, want none for a current image", events)
	}
}

// Narrate is optional: a config without one (doctor, older callers) still builds.
func TestPreflightBuildsWithoutANarrator(t *testing.T) {
	run := fakeDocker(map[string][]reply{
		"info":  one(nil, nil),
		"image": {{nil, nil}, {[]byte("old\n"), nil}},
	}, nil)
	pc, _ := staleFixture(t, run, func(string, string, string, io.Writer) error { return nil })
	if err := Preflight(pc); err != nil {
		t.Errorf("Preflight() = %v, want nil", err)
	}
}

func TestDockerfileFingerprintTracksContent(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	_ = os.WriteFile(a, []byte("FROM base:0.5.0\n"), 0o644)
	_ = os.WriteFile(b, []byte("FROM base:0.6.0\n"), 0o644)
	fa, _ := DockerfileFingerprint(a)
	fb, _ := DockerfileFingerprint(b)
	if fa == "" || fa == fb {
		t.Errorf("fingerprints %q and %q should be non-empty and differ", fa, fb)
	}
}

func TestBranchImageTagReplacesTheTagWithTheFingerprint(t *testing.T) {
	fp := "0123456789abcdef0123456789abcdef"
	for _, tc := range []struct{ image, want string }{
		{"agent-harness-self:latest", "agent-harness-self:branch-0123456789ab"},
		{"agent-harness-self", "agent-harness-self:branch-0123456789ab"},
		{"localhost:5000/team/img:1.2", "localhost:5000/team/img:branch-0123456789ab"},
		{"localhost:5000/team/img", "localhost:5000/team/img:branch-0123456789ab"},
		{"img@sha256:feed", "img:branch-0123456789ab"},
	} {
		if got := BranchImageTag(tc.image, fp); got != tc.want {
			t.Errorf("BranchImageTag(%q) = %q, want %q", tc.image, got, tc.want)
		}
	}
}

// writeDockerfile puts a Dockerfile at root/rel and returns its path.
func writeDockerfile(t *testing.T, root, rel, body string) string {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// #61: a branch whose diff IS the sandbox Dockerfile must have its prep and gates
// run in an image built from that Dockerfile, not the checkout's pre-change one.
func TestWorktreeImageIsBranchScopedOnlyWhenTheBranchChangedTheDockerfile(t *testing.T) {
	const rel = ".agent-harness/Dockerfile"
	checkout, worktree := t.TempDir(), t.TempDir()
	writeDockerfile(t, checkout, rel, "FROM base:0.5.0\n")

	t.Run("same Dockerfile runs the checkout image", func(t *testing.T) {
		wt := t.TempDir()
		writeDockerfile(t, wt, rel, "FROM base:0.5.0\n")
		if got, branch := WorktreeImage("img:latest", checkout, wt, rel); got != "img:latest" || branch {
			t.Errorf("WorktreeImage = %q, %v; want the checkout image", got, branch)
		}
	})

	t.Run("changed Dockerfile runs a branch image", func(t *testing.T) {
		p := writeDockerfile(t, worktree, rel, "FROM base:0.6.0\nRUN apt-get install -y golang\n")
		fp, _ := DockerfileFingerprint(p)
		got, branch := WorktreeImage("img:latest", checkout, worktree, rel)
		if want := BranchImageTag("img:latest", fp); got != want || !branch {
			t.Errorf("WorktreeImage = %q, %v; want %q, true", got, branch, want)
		}
	})

	t.Run("a prebuilt image has no Dockerfile to compare", func(t *testing.T) {
		if got, branch := WorktreeImage("ghcr.io/x/img:1", checkout, worktree, ""); got != "ghcr.io/x/img:1" || branch {
			t.Errorf("WorktreeImage = %q, %v; want the prebuilt image", got, branch)
		}
	})

	t.Run("a worktree with no Dockerfile runs the checkout image", func(t *testing.T) {
		if got, branch := WorktreeImage("img:latest", checkout, t.TempDir(), rel); got != "img:latest" || branch {
			t.Errorf("WorktreeImage = %q, %v; want the checkout image", got, branch)
		}
	})
}

// Headless Chrome keeps its tabs' renderer memory in /dev/shm, and Docker's 64 MB
// default crashes them mid-story (#313). Every session and every worktree command
// container gets a bigger one: 1g unless the Consumer's `[sandbox] shm_size` says
// otherwise. Never --ipc=host, which would share the host's IPC namespace.
func TestEveryContainerCarriesAShmSize(t *testing.T) {
	for _, tc := range []struct {
		name, shmSize, want string
	}{
		{"default", "", "1g"},
		{"override", "2g", "2g"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := baseConfig()
			c.ShmSize = tc.shmSize
			gc := GateConfig{Image: "img", ProjectPath: "/src/p", WorktreePath: "/src/p/wt", ShmSize: tc.shmSize}
			for kind, args := range map[string][]string{
				"session":          BuildDockerRunArgs(c),
				"worktree command": BuildWorktreeCommandArgs(gc, "go test ./..."),
			} {
				if got := valuesForFlag(args, "--shm-size"); !slices.Equal(got, []string{tc.want}) {
					t.Errorf("%s container --shm-size = %v, want [%s]", kind, got, tc.want)
				}
				if slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "--ipc") }) {
					t.Errorf("%s container must not share the host IPC namespace, got %v", kind, args)
				}
			}
		})
	}
}

// gitIn runs git in dir, cut off from the operator's own config (which may sign
// commits), and fails the test on error.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// staleBranchWorktree is the #333 incident on disk: a worktree whose branch was
// cut from a base with Dockerfile v1, after which origin/main moved on to v2 (a
// release bumping the toolchain pin) and the host checkout pulled it. The branch
// itself has no commits. It returns the checkout and the worktree.
func staleBranchWorktree(t *testing.T, rel string) (checkout, worktree string) {
	t.Helper()
	worktree = t.TempDir()
	gitIn(t, worktree, "init", "-q", "-b", "feat/gh-333")
	writeDockerfile(t, worktree, rel, "FROM base:0.11.2\n")
	gitIn(t, worktree, "add", "-A")
	gitIn(t, worktree, "commit", "-q", "-m", "base")
	gitIn(t, worktree, "checkout", "-q", "-b", "main")
	writeDockerfile(t, worktree, rel, "FROM base:0.11.3\n")
	gitIn(t, worktree, "commit", "-q", "-am", "Release v0.11.3")
	gitIn(t, worktree, "update-ref", "refs/remotes/origin/main", "HEAD")
	gitIn(t, worktree, "checkout", "-q", "feat/gh-333")
	checkout = t.TempDir()
	writeDockerfile(t, checkout, rel, "FROM base:0.11.3\n")
	return checkout, worktree
}

// #333: a branch that is merely behind origin/main sees a different Dockerfile
// than the checkout's, but it changed nothing — main did. Its prep and gates run
// in the checkout image main ships, and no branch image is built.
func TestWorktreeImageIgnoresADockerfileOnlyTheBaseChanged(t *testing.T) {
	const rel = ".agent-harness/Dockerfile"
	checkout, worktree := staleBranchWorktree(t, rel)

	if got, branch := WorktreeImage("img:latest", checkout, worktree, rel); got != "img:latest" || branch {
		t.Errorf("WorktreeImage = %q, %v; want the checkout image for a branch with no Dockerfile commits", got, branch)
	}
}

// The other side of #333: once the stale branch commits its own Dockerfile
// change, it does get its own image.
func TestWorktreeImageBuildsForADockerfileTheBranchCommitted(t *testing.T) {
	const rel = ".agent-harness/Dockerfile"
	checkout, worktree := staleBranchWorktree(t, rel)
	p := writeDockerfile(t, worktree, rel, "FROM base:0.11.2\nRUN install-go\n")
	gitIn(t, worktree, "commit", "-q", "-am", "Install go in the sandbox")
	fp, _ := DockerfileFingerprint(p)

	got, branch := WorktreeImage("img:latest", checkout, worktree, rel)
	if want := BranchImageTag("img:latest", fp); got != want || !branch {
		t.Errorf("WorktreeImage = %q, %v; want %q, true", got, branch, want)
	}
}

// #391: the Consumer's Stop hooks that guard an implementation handoff (a format
// check, an uncommitted-work warning) fired in the read-only retrospective too,
// and told it to run the formatter and re-commit in a worktree it must not
// touch. Every session is told its role, and a session that must not write is
// told that as well, so a Consumer hook can tell the two apart.
func TestTellsTheSessionItsRoleAndWhetherItMayWrite(t *testing.T) {
	for _, tc := range []struct {
		role     Role
		readOnly bool
	}{
		{RoleImplementation, false},
		{RoleReview, false},
		{RoleCIFix, false},
		{RoleRebaseFix, false},
		{RoleSecurityFix, false},
		{RoleRetrospective, true},
		{RoleTriage, true},
	} {
		t.Run(string(tc.role), func(t *testing.T) {
			c := baseConfig()
			c.Role = tc.role
			args := BuildDockerRunArgs(c)
			if got := envValue(args, RoleEnv); got != string(tc.role) {
				t.Errorf("%s = %q, want %q", RoleEnv, got, tc.role)
			}
			want := ""
			if tc.readOnly {
				want = "1"
			}
			if got := envValue(args, ReadOnlyEnv); got != want {
				t.Errorf("%s = %q, want %q", ReadOnlyEnv, got, want)
			}
		})
	}
}

// A session launched with no role claims none, rather than reading as a
// handoff session a Consumer's hooks should guard.
func TestOmitsTheRoleWhenNoneIsGiven(t *testing.T) {
	envs := valuesForFlag(BuildDockerRunArgs(baseConfig()), "-e")
	for _, e := range envs {
		if strings.HasPrefix(e, RoleEnv+"=") || strings.HasPrefix(e, ReadOnlyEnv+"=") {
			t.Errorf("a session with no role carries %s", e)
		}
	}
}
