# Architecture decision records

One file per decision. This index lists every ADR in ascending order, and
`make check` fails if it doesn't (ADR-0034). To add one, take the number after
the last line below (check `origin/main`, not local main), write
`NNNN-<slug>.md`, and append its line at the end. Two branches that take the
same number then conflict here on GitHub, before either reaches main. A local
replay keeps both lines (`merge=union` in `.gitattributes`), and `check-adr`
catches a duplicate there.

- [ADR-0001](0001-harness-owns-linear-integration.md): The harness owns all Linear I/O; nothing Linear enters the sandbox
- [ADR-0002](0002-harness-owns-remote-io.md): The harness owns all remote I/O; the sandbox holds no credential but Anthropic's and reaches no remote the harness owns; the checkout is mounted at its real host path
- [ADR-0003](0003-claim-on-select.md): `--next` claims the ticket during selection, before Docker preflight
- [ADR-0004](0004-loop-is-a-long-running-daemon.md): The autonomous loop is a long-running daemon, not drain-and-exit + cron
- [ADR-0005](0005-loop-viewer-is-a-separate-reader-over-a-structured-stream.md): The loop viewer is a separate read-only reader over a structured event stream
- [ADR-0006](0006-loop-viewer-stopped-signal-is-liveness-authoritative.md): The loop viewer's "stopped" signal is liveness-authoritative and loud
- [ADR-0007](0007-extract-harness-to-standalone-open-source-repo.md): Extract the harness into a standalone, open-source repo; herd becomes a Consumer
- [ADR-0008](0008-project-config-lives-in-the-consumer-repo.md): Project configuration and the adapter surface live in the Consumer repo
- [ADR-0009](0009-prompts-are-a-contract-envelope-around-a-project-body.md): Stage prompts are a non-overridable contract envelope around a Consumer-supplied body
- [ADR-0010](0010-tracker-is-a-port-with-linear-jira-github-adapters.md): The issue tracker is a port with Linear, Jira, and GitHub Issues adapters
- [ADR-0011](0011-harness-findings-file-upstream-to-the-public-harness-repo.md): Harness findings are classified at source and filed upstream as issues on the public harness repo
- [ADR-0012](0012-one-command-install-behind-a-single-dispatcher.md): One-command install, behind a single `agent-harness` entrypoint
- [ADR-0013](0013-stages-talk-to-the-host-through-one-port.md): Stages talk to the host through one port
- [ADR-0014](0014-the-daemon-takes-a-host-limits-and-a-clock.md): The daemon takes a Host, Limits and a Clock
- [ADR-0015](0015-the-worktree-is-a-type.md): The worktree is a type
- [ADR-0016](0016-verify-gathers-its-own-ground-truth.md): verify gathers its own ground truth
- [ADR-0017](0017-ship-lands-the-branch.md): ship lands the branch
- [ADR-0018](0018-the-dry-run-plan-is-the-stages-own-run-specs.md): The dry-run plan is the Stages' own run specs
- [ADR-0019](0019-a-loop-is-a-source-and-a-pipeline.md): A loop is a Source and a Pipeline
- [ADR-0020](0020-doctor-checks-the-whole-setup-in-one-pass.md): `agent-harness doctor` checks the whole setup in one pass
- [ADR-0021](0021-init-scaffolds-a-consumer-from-recorded-toolchain-defaults.md): `agent-harness init` scaffolds a Consumer from recorded toolchain defaults
- [ADR-0022](0022-a-branch-that-edits-the-sandbox-dockerfile-is-gated-in-its-own-image.md): A branch that edits the sandbox Dockerfile is gated in its own image
- [ADR-0023](0023-a-ticket-waits-on-an-open-pr-its-body-names.md): A ticket waits on an open PR its body names
- [ADR-0024](0024-several-instances-of-the-ticket-loop-share-a-claim-lock-and-gate-slots.md): Several instances of the ticket loop share a claim lock and gate slots
- [ADR-0025](0025-the-host-is-bound-to-one-ticket-and-git-is-not-faked.md): The Host is bound to one ticket, and git is not faked
- [ADR-0026](0026-one-stage-frame-and-one-pipeline-composition-root.md): One Stage frame, and one pipeline composition root
- [ADR-0027](0027-loop-reclaims-disk-by-pruning-merged-worktrees.md): The autonomous loop reclaims disk by pruning merged worktrees
- [ADR-0028](0028-a-ready-ticket-with-open-questions-is-dispatched-with-a-warning.md): A ready ticket with open questions is dispatched with a warning
- [ADR-0029](0029-docs-are-split-by-diataxis-and-live-in-the-repo.md): The docs are split by Diátaxis and live in the repo, not a wiki
- [ADR-0030](0030-a-signal-killed-session-is-interrupted-not-failed.md): A signal-killed session is Interrupted, not failed
- [ADR-0031](0031-the-ticket-loop-can-leave-ci-to-the-pr-loop.md): The ticket loop can leave CI to the PR loop
- [ADR-0032](0032-a-ticket-that-names-files-in-flight-waits-for-them.md): A ticket that names files in flight waits for them
- [ADR-0033](0033-a-filed-finding-is-agent-ready-unless-it-needs-a-human.md): A filed finding is agent-ready unless it needs a human
- [ADR-0034](0034-adr-numbers-are-reserved-in-an-append-only-index.md): ADR numbers are reserved in an append-only index
- [ADR-0035](0035-a-conflict-resolutions-edits-beyond-the-conflict-are-reviewed-before-push.md): A conflict resolution's edits beyond the conflict are reviewed before push
- [ADR-0036](0036-a-red-base-holds-dispatch-instead-of-being-repaired-in-every-branch.md): A red base holds dispatch instead of being repaired in every branch
- [ADR-0037](0037-a-replay-git-could-not-run-is-retried-not-resolved.md): A replay git could not run is retried, not resolved
- [ADR-0038](0038-a-finding-with-no-ticket-files-into-the-trackers-findings-team.md): A finding with no ticket files into the tracker's findings team
- [ADR-0039](0039-the-loop-idles-on-a-held-red-base-instead-of-reselecting.md): The loop idles on a held red base instead of re-selecting
- [ADR-0040](0040-open-security-alerts-are-fixed-by-a-loop-that-opens-its-own-pr.md): Open security alerts are fixed by a loop that opens its own PR
- [ADR-0041](0041-the-host-fetches-the-sentry-issues-a-ticket-cites-into-the-prompt.md): The host fetches the Sentry issues a ticket cites into the prompt
- [ADR-0042](0042-the-committed-fix-recovery-lands-only-a-tip-the-review-cleared.md): The committed-fix recovery lands only a tip the review cleared
- [ADR-0043](0043-a-branch-is-held-by-a-live-run-not-by-a-leftover-worktree.md): A branch is held by a live run, not by a leftover worktree
- [ADR-0044](0044-a-sandboxed-session-reaps-a-leftover-browser-before-a-story-run.md): A sandboxed session reaps a leftover browser before a story run
- [ADR-0045](0045-a-triage-loop-moves-agent-ready-tickets-into-the-ready-queue.md): A triage loop moves agent-ready tickets into the ready queue
- [ADR-0046](0046-a-tickets-session-starts-in-its-worktree.md): A ticket's session starts in its worktree
- [ADR-0047](0047-an-overlap-mention-must-name-a-file-in-particular.md): An overlap mention must name a file in particular, and a held queue says so
- [ADR-0048](0048-a-red-re-gate-over-a-red-base-holds-the-pr-instead-of-blaming-it.md): A red re-gate over a red base holds the PR instead of blaming it
- [ADR-0049](0049-a-pr-fix-may-skip-a-gate-its-diff-cannot-reach.md): A PR fix may skip a gate its diff cannot reach
- [ADR-0050](0050-a-replays-resolution-reports-what-the-branch-duplicates-of-main.md): A replay's resolution reports what the branch duplicates of main
- [ADR-0051](0051-a-gate-may-isolate-a-worktree-cache-from-the-sandbox.md): A gate may isolate a worktree cache from the sandbox
- [ADR-0052](0052-a-sessions-already-resolved-on-main-stop-is-handed-to-a-human.md): A session's already-resolved-on-main stop is handed to a human, not failed
- [ADR-0053](0053-a-ticket-whose-last-run-found-no-work-waits-for-main-or-the-ticket-to-move.md): A ticket whose last run found no work waits for main or the ticket to move
- [ADR-0054](0054-a-branch-image-needs-a-dockerfile-the-branch-itself-changed.md): A branch image needs a Dockerfile the branch itself changed
- [ADR-0055](0055-a-commit-that-landed-on-a-file-the-ticket-names-is-named-at-dispatch.md): A commit that landed on a file the ticket names is named at dispatch
- [ADR-0056](0056-a-ticket-skipped-as-already-merged-on-main-leaves-the-queue.md): A ticket skipped as already merged on main leaves the queue
- [ADR-0057](0057-the-host-runs-no-code-the-sandbox-can-write.md): The host runs no code the sandbox can write
- [ADR-0058](0058-host-git-refuses-a-command-the-repository-config-names.md): Host git refuses a command the repository's config names
- [ADR-0059](0059-a-sandboxed-session-refuses-an-interactive-git-mode.md): A sandboxed session refuses an interactive git mode
- [ADR-0060](0060-a-green-base-unsettles-a-stale-base-red-finding-and-says-so-on-it.md): A green base unsettles a stale base-red finding and says so on it
- [ADR-0061](0061-a-run-that-cannot-take-its-run-lock-runs-nothing.md): A run that cannot take its run lock runs nothing
- [ADR-0062](0062-a-re-run-on-a-branch-that-stands-on-its-verified-handoff-starts-at-review.md): A re-run on a branch that stands on its verified handoff starts at review
- [ADR-0063](0063-the-ticket-loop-leaves-ci-to-the-pr-loop.md): The ticket loop leaves CI to the PR loop
- [ADR-0064](0064-a-worktree-a-live-run-is-in-is-never-reclaimed.md): A worktree a live run is in is never reclaimed
- [ADR-0065](0065-a-session-is-told-its-role-and-whether-it-may-write.md): A session is told its role and whether it may write
- [ADR-0066](0066-the-merged-worktree-prune-leaves-a-worktree-a-live-run-is-in.md): The merged-worktree prune leaves a worktree a live run is in
- [ADR-0067](0067-a-cap-abort-is-read-from-the-streams-rate-limit-signal-and-ends-the-slice.md): A cap abort is read from the stream's rate-limit signal, and ends the slice
- [ADR-0068](0068-a-pr-or-security-alerts-run-holds-a-run-lock.md): A PR or security-alerts run holds a run lock, as a ticket's run does
- [ADR-0069](0069-ci-still-pending-past-the-poll-budget-is-unknown-not-red.md): CI still pending past the poll budget is unknown, not red
- [ADR-0070](0070-a-session-reports-a-block-or-a-follow-up-in-a-marker.md): A session reports a block or a follow-up ticket in a marker, and the host settles both on the tracker
- [ADR-0071](0071-a-handoff-that-left-work-uncommitted-reaches-review-as-a-named-checkpoint.md): A handoff that left work uncommitted reaches review as a named checkpoint
- [ADR-0072](0072-a-diff-scoped-gate-is-compared-on-the-base-over-the-branchs-paths.md): A diff-scoped gate is compared on the base over the branch's paths, or not at all
- [ADR-0073](0073-a-resolved-on-main-ticket-waits-for-close-not-for-main.md): A resolved-on-main ticket waits for close, not for main
- [ADR-0074](0074-a-checks-poll-github-refused-is-a-failed-run-not-a-pass.md): A checks poll GitHub refused is a failed run, not a pass
- [ADR-0075](0075-a-github-server-error-on-the-checks-poll-is-retried.md): A GitHub server error on the checks poll is retried like a network error
- [ADR-0076](0076-a-pr-loop-run-locks-its-worktree-until-its-last-session-exits.md): A PR-loop run locks its worktree until its last session exits
- [ADR-0077](0077-a-saved-conflict-resolution-is-replayed-onto-a-moved-base.md): A saved conflict resolution is replayed onto a moved base, not dropped
- [ADR-0078](0078-a-resolved-verdict-outlives-the-blocked-label-and-reaches-the-next-run.md): A resolved verdict outlives the blocked label and reaches the next run
- [ADR-0079](0079-an-api-transport-error-is-infrastructure-not-a-failed-session.md): An API transport error is infrastructure, not a failed session
- [ADR-0080](0080-the-session-cap-is-not-charged-for-api-retry-backoff.md): The session cap is not charged for api_retry backoff
- [ADR-0081](0081-a-follow-up-already-filed-for-the-ticket-is-not-filed-again.md): A follow-up already filed for the ticket is not filed again
- [ADR-0082](0082-a-changed-scope-gate-is-gated-on-the-base-over-what-main-changed-since-the-last-green-base.md): A changed-scope gate is gated on the base over what main changed since the last green base
- [ADR-0083](0083-a-cleared-branch-the-network-kept-from-origin-only-lands-on-the-next-run.md): A cleared branch the network kept from origin only lands on the next run
- [ADR-0084](0084-a-ci-fix-gate-killed-twice-is-inconclusive-and-ci-judges-it.md): A CI fix's gate killed twice is inconclusive, and the PR's CI judges it
- [ADR-0085](0085-a-diff-scoped-gate-lists-its-selection-to-the-session.md): A diff-scoped gate lists its selection to the session
- [ADR-0086](0086-a-resolution-that-touches-a-lockfile-is-installed-before-it-is-gated.md): A resolution that touches a lockfile is installed with post_create before it is gated
- [ADR-0087](0087-an-umbrella-whose-sub-issues-are-all-done-is-not-dispatched.md): An umbrella whose sub-issues are all done is not dispatched
- [ADR-0088](0088-a-replay-keeps-the-branchs-empty-handoff-commits.md): A replay keeps the branch's empty handoff commits
- [ADR-0089](0089-a-ci-fix-is-tested-for-conflicts-before-its-gates-and-a-pre-existing-conflict-does-not-drop-it.md): A CI fix is tested for conflicts before its gates, and a conflict the PR head already had does not drop it
- [ADR-0090](0090-a-review-gate-killed-twice-is-re-run-host-side-not-handed-to-a-session.md): A review gate killed twice is re-run host-side, not handed to a session
