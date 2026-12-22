package fix

import (
	"fmt"

	"github.com/danoleary/agent-harness/internal/config"
	gitpkg "github.com/danoleary/agent-harness/internal/git"
)

// UntouchedBase is the gate list the implementation stage runs over the base it
// just cut, before any session (#125), and the gates that list cannot check.
// Over the untouched base the diff against origin/main is empty, so a
// changed-scope gate as configured selects nothing there and passes (#497).
type UntouchedBase struct {
	Gates []config.Gate
	// Vacuous names each changed-scope gate left out of Gates: it would have
	// checked nothing on the base.
	Vacuous []string
}

// UntouchedBase builds the base gate list over the worktree's HEAD. since is the
// base the ticket loop last gated green, empty when there is none. A gate that is
// not diff-scoped runs as configured. A diff-scoped one runs its base_command
// with {paths} the paths main changed since that base, so it checks the commits
// that landed after it (ADR-0082). Without a base_command, an earlier green base,
// or a non-empty diff from it, the gate is left out and the log says it is
// skipped as vacuous on base, not passed.
func (e Env) UntouchedBase(since string) UntouchedBase {
	wt := e.Host.Worktree()
	var base UntouchedBase
	for _, g := range e.Cfg.Gates {
		if !diffScoped(g) {
			base.Gates = append(base.Gates, g)
			continue
		}
		cmd, why := e.sinceCommand(wt, g, since)
		if why != "" {
			e.Log.Event(fmt.Sprintf("%s · base gate %q skipped: vacuous on base — it is scoped by the diff against %s, which is empty on the untouched base, and %s; it is not counted as passed (#497)", e.Who, g.Name, gitpkg.BaseRef, why))
			base.Vacuous = append(base.Vacuous, g.Name)
			continue
		}
		g.Command = cmd
		base.Gates = append(base.Gates, g)
	}
	return base
}

// sinceCommand is g's base_command over the paths the worktree's HEAD changed
// since the base since; why says why there is none to run.
func (e Env) sinceCommand(wt gitpkg.Worktree, g config.Gate, since string) (cmd, why string) {
	if g.BaseCommand == "" {
		return "", "it sets no base_command to run over what main changed since the last green base"
	}
	if since == "" {
		return "", "no earlier base was gated green to diff from"
	}
	paths, err := wt.DiffPathsSince(since)
	if err != nil {
		return "", fmt.Sprintf("the diff from the last green base %s could not be read (%v)", shortSHA(since), err)
	}
	if len(paths) == 0 {
		return "", fmt.Sprintf("main changed no paths since the last green base %s", shortSHA(since))
	}
	return expandPaths(g.BaseCommand, paths), ""
}

// RunOver runs gates over the ticket's worktree under labelPrefix, as
// [Env.Gates] runs the configured ones. No gates is green.
func (e Env) RunOver(gates []config.Gate, labelPrefix string) GateResult {
	if len(gates) == 0 {
		return GateResult{}
	}
	return e.gatesIn(e.Host.Worktree().Path(), gates, labelPrefix, nil)
}

// RanNothing names each gate in res that passed and whose log says it ran zero
// tests (`0 tests ran`, `Ran 0 tests`): a gate scoped by the diff behind a
// wrapper, whose green on the untouched base checked nothing (#497).
func (e Env) RanNothing(res GateResult, gates []config.Gate) []string {
	var names []string
	for _, g := range gates {
		log, ran := res.Logs[g.Name]
		if !ran || g.Name == res.FailedGate || !selectedNothing(e.gateLog(log)) {
			continue
		}
		names = append(names, g.Name)
	}
	return names
}
