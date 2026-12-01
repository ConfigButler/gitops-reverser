# Decision: a commit window stays within one GitTarget

Status: **decided 2026-12-01.** A commit window holds the writes of one `GitTarget`, and a commit
never spans `GitTarget`s. A `CommitWindow` ([idea-commit-window-records.md](idea-commit-window-records.md))
references a `GitTarget`. This page records why, so a later look at the question can start from
evidence and from these arguments.

## The question

Several `GitTarget`s can write to one branch, each in its own folder, and each `GitTarget` watches
one cluster. A window holds one `GitTarget`'s writes: when the same author writes through a second
target on the branch, a second window opens beside the first, so one change becomes two commits.

Letting a window span `GitTarget`s would make the branch the unit of a commit, as design statement
3 in [commit-window-use-cases.md](commit-window-use-cases.md) suggests. Because a
`GitTarget` watches one cluster, it is also the only way a window could cross clusters.

## Why not

### Few known use cases

Spanning helps one situation: **one person writes through two `GitTarget`s of one branch within a
window's few seconds**, and wants one commit. Nothing shows that this is common:

- No client has asked for it. The editor that files saves works within one `GitTarget`.
- Most branches have one `GitTarget`, or `GitTarget`s that belong to different teams, whose writes
  come from different people and land in different windows anyway.
- A team that wants an app and its configuration in one commit can usually get it today: several
  `WatchRule`s can feed one `GitTarget`, so the scope of a change can be the scope of one target.
- The cost below is paid by every installation; the benefit only by the few that hit the case.

Until G3, `git_commit_windows_total{close_reason="other_target"}` counted every window a write of
another target cut short. Since G3 such a write closes nothing, so no close reason counts the case;
two commits of one author in two targets of a branch, seconds apart, are what to look for.

### The same name on two clusters is not the same person

A window groups by author, and the author is a username. Within one cluster that is sound: the API
server authenticated it. Across clusters it is an assumption, and a bad one:

- **Default identities repeat.** Every kubeadm or kind cluster's admin kubeconfig authenticates as
  `kubernetes-admin`. Many distributions ship a shared admin name of their own. Two administrators
  on two clusters are then one "author".
- **Service accounts repeat by construction.** `system:serviceaccount:flux-system:kustomize-controller`
  exists on every cluster that runs Flux, and is a different process on each.
- **Identity providers differ per cluster.** Whether an OIDC username carries its issuer depends on
  each API server's `--oidc-username-prefix`. Without a prefix, `alice` from one identity provider
  and `alice` from another are the same string. Cloud mappings (EKS access entries, for example)
  let each cluster's administrator choose usernames freely.

If windows crossed clusters, a shared name would merge two people's writes into one window. The
commit would credit one of them with the other's edit; a save would put one person's message over
another's change; a keyed change would sweep someone else's writes into a person's change. All of
it **silently**: nothing in the commit shows that two clusters, and two people, were involved.
Established authorship is the product's core promise ("authors are established, never asserted",
[README.md](../../README.md)), and this would break it in exactly the setups where several clusters
feed one repository.

Making it safe needs more than an assumption: each `KubeProvider` would declare an identity domain
(an OIDC issuer, say), and only providers that share one could share a window. That is a new
concept and new configuration for a case with no known demand.

### The other costs

- **A large breaking change.** Timers and message templates would move from `GitTarget` to
  `GitBranch`; the live and request templates would lose `.GitTarget`; the window metrics would be
  relabeled by branch; about 15 test files and 17 docs set the settings that move.
- **Teams would lose their own settings.** A `GitBranch` is often the platform team's. Today the
  team that owns a `GitTarget` chooses its timers and message templates.
- **Saves and their grants.** A `CommitRequest` is admitted through one `GitTarget`'s
  `allowedCommitRequests`. A spanning window would let its message describe writes in a target that
  never granted its author a save.
- **One target's trouble would reach another's writes.** A suspended target, one whose render
  fidelity is not established, or one whose placement refuses an object would share a commit with
  healthy targets, which then holds part of a change after all.
- **Folder ownership in Git.** A commit across two teams' folders crosses `CODEOWNERS` and review
  boundaries, and reverting one team's half means editing the other's commit.
- **The riskiest code.** The commit path assumes one target per commit for encryption and bootstrap
  files, and resyncs and snapshots are per target. This is the Git write path, where a mistake costs
  the most.

## What we give up

Stated plainly, so the trade is visible:

- One change through two `GitTarget`s is two commits: two diffs to review, two reverts.
- A save holds only its own `GitTarget`'s writes; the author's writes through another target commit
  on their own, under a generated message.
- A CRD in one target and its first custom resource in another can land in separate commits, and an
  applier can apply the commit that has only one of them.
- Edits in two clusters in the same minute are always two commits.

## What follows

- A `CommitWindow` references a `GitTarget`, lives in its namespace, and is owned by it. The team
  that owns the `GitTarget` can read its windows.
- Timers and message templates stay on `GitTarget.spec.commit`. An attached `CommitRequest`'s
  timers replace the `GitTarget`'s for its window.
- The window metrics keep their `gittarget_*` labels.
- `close_reason="other_target"` is gone, for another reason: windows of different `GitTarget`s stay
  open side by side, each committing within its own target
  ([G3 in commit-window-use-cases.md](commit-window-use-cases.md#g3-windows-of-different-gittargets-side-by-side)).
  That changes when windows close, never what one commit holds.
- No assumption about identities across clusters is needed: a `GitTarget` watches one cluster.
- Design statement 3 in [commit-window-use-cases.md](commit-window-use-cases.md) is narrowed:
  the branch stays one queue, and a commit stays within one `GitTarget`.

## What would reopen it

All three, not one of them:

1. **Measured demand:** one person's change steadily landing as two commits in two `GitTarget`s of a
   branch, especially on saves.
2. **A concrete client case** that one `GitTarget` per change cannot serve.
3. **An identity design** that keeps a window to people the operator can prove are the same, such
   as identity domains on `KubeProvider`s, instead of assuming it.
