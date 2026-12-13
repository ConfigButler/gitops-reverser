# Idea: edits in a test environment become proposals, and unaccepted ones are reverted

Status: **idea, nothing built** (2026-12-01). It picks up
[idea-application-editing.md](idea-application-editing.md), an earlier sketch of the same wish, and
tests it against what exists now: bi-directional Argo CD, `CommitWindow` records
([idea-commit-window-records.md](idea-commit-window-records.md)), and keyed saves
([changes, windows and saves](commit-window-use-cases.md#changes-windows-and-saves)).

## The wish

Someone changes a test environment through the Argo CD UI. The change becomes a pull request on its
own. If nobody accepts it in time, the pull request is closed and the test environment goes back to
what it was. The conditions should be flexible, and GitOps Reverser should not call the GitHub API.

## Short answer

- **Start with the test environment syncing `main`, and no environment branch.** A UI edit is then
  drift that Argo CD shows as `OutOfSync`, GitOps Reverser turns it into a proposal branch on
  `main`, and the next sync of `main` is the revert. Merging the pull request is acceptance, and
  Argo CD reports `Synced` without any further step
  ([option B](#two-ways-to-run-the-test-environment)).
- **A first version runs today with no operator change:** a one-way `GitTarget`, a bot that turns
  its commits into pull requests, and a scheduled sync
  ([phase 0](#phase-0-the-demo-with-no-operator-change)).
- **Opening the pull request needs no Git host API in the operator.** GitLab, Gitea and Forgejo
  open one from push options; on GitHub and Azure DevOps a workflow triggered by the push opens it.
  **Closing the loop is the harder half:** no host tells a plain Git client that a pull request was
  closed without merge ([details](#opening-the-pull-request-without-the-git-hosts-api)).
- **An environment branch that Argo CD applies (option A) is for later,** and only if edits must
  survive other people's merges for days. It costs a revert commit, a new apply reason, and a way
  for the branch to follow `main`.
- **A proposal is a concept of its own,** and neither a field on the `CommitWindow` nor a branch per
  window ([why](#why-not-a-revert-on-the-commitwindow)).
- **Argo CD UI attribution is the gap that matters either way:** the audit log names
  `argocd-server` for every UI user ([who the Argo CD user is](#who-the-argo-cd-user-is)).

## Two ways to run the test environment

GitOps Reverser writes the whole live state to one branch, continuously, before anyone reviews it.
That branch always exists. The choice is whether Argo CD applies it.

### Option B: Argo CD syncs `main` (start here)

```mermaid
flowchart LR
    UI(["Argo CD UI"]) -->|edit| K["Test cluster"]
    K -->|"watch + audit"| REV["GitOps Reverser<br/>(one-way GitTarget)"]
    REV -->|"commit, push"| MIR[("reverser/test<br/>= what the cluster runs")]
    REV -->|"publish"| PROP[("proposals/test/…<br/>= main + one change")]
    PROP -->|"push option, or a workflow on push"| PR["Pull request into main"]
    PR -->|"merge"| MAIN[("main")]
    MAIN -->|"Argo CD sync"| K
```

- **The `Application` syncs `main`, with `selfHeal: false`.** With `selfHeal: true` Argo CD reverts
  the edit within a second, before it reaches Git.
- **The `GitTarget` writes `reverser/test`, with `main` as its parent branch, and no
  `ArgoCDClaim`.** Nothing applies that branch. It records what the cluster runs, and proposals are
  built from it.
- **The mirror follows `main` through the cluster.** When Argo CD syncs `main`, its writes reach
  the watch like any other write, and are mirrored: a write is the applier's, and not mirrored, only
  for an applier a `GitTarget` of the mirrored branch names
  ([architecture](../architecture.md#audit-decides-who-wrote-a-version)).
  Windows written by an applier never open or join a proposal.
- **During review, Argo CD's diff view is the review.** The `Application` shows `OutOfSync` on
  exactly the objects the proposal changes.

When the edit is reset depends on the `Application`'s sync policy:

| Sync policy | An unmerged edit lasts until | Other merges reach test |
| --- | --- | --- |
| `automated` on, `selfHeal: false` | The next commit to `main`, by anyone | At once |
| `automated` off, a scheduled `argocd app sync` (say nightly) | The scheduled sync | At the scheduled sync |

The second reads well to people: "your edit lasts until the nightly reset, unless its pull request
is merged". Merging it before the reset makes the reset a no-op for those objects.

### Option A: Argo CD syncs an environment branch

```mermaid
flowchart LR
    UI(["Argo CD UI"]) -->|edit| K["Test cluster"]
    K -->|"watch + audit"| REV["GitOps Reverser<br/>(ArgoCDClaim)"]
    REV -->|"commit, push"| ENV[("env/test<br/>= main + open proposals")]
    REV -->|"publish"| PROP[("proposals/test/…<br/>= main + one change")]
    PROP -->|"push option, or a workflow on push"| PR["Pull request into main"]
    PR -->|"merge"| MAIN[("main")]
    MAIN -.->|"must follow"| ENV
    ENV -->|"ArgoCDClaim sync"| K
```

An `ArgoCDClaim` needs its `GitTarget` to write the branch the `Application` syncs
([bi-directional.md](../bi-directional.md)). That branch cannot be `main`, or every edit lands on
`main` before review. So the edit lives in Git on `env/test`, and stays on the cluster until
something takes it out.

### Side by side

| | **B: Argo CD syncs `main`** | **A: Argo CD syncs `env/test`** |
| --- | --- | --- |
| Operator setup | One-way `GitTarget` on an unapplied branch | `ArgoCDClaim`, the write branch is the applied branch |
| A UI edit | Drift, shown as `OutOfSync` | Committed to `env/test`, `Synced` |
| Accepted | `main` holds it, Argo CD reports `Synced` | `main` holds it, and `env/test` must catch up |
| Rejected or expired | The next sync of `main` resets it | A revert commit on `env/test`, then an apply with a new reason `Revert` |
| Other merges reach test | Argo CD follows `main` | A bot merges `main` into `env/test`, or the operator rebuilds it |
| An edit survives other merges | No, under `automated` sync | Yes, until its deadline |
| An object the edit created | Stays: Argo CD prunes only objects it tracks | Adopted by a `CatchUp` apply, pruned by the revert's sync with `automated.prune: true` |
| New operator work | Proposal branches only | Proposal branches, revert, apply reason, following `main` |

**Use B until someone needs an edit to survive other people's merges for days.** Then A is the
answer, and everything B builds (proposals, their branches, the pull-request loop) carries over.

## A normal flow

Option B, on GitHub, with a nightly reset. Jane raises the replicas of `web` for a load test.

```mermaid
sequenceDiagram
    actor Jane
    participant UI as Argo CD UI
    participant K as Test cluster
    participant R as GitOps Reverser
    participant G as Git host
    participant W as Workflow (relay)
    participant A as Argo CD

    Jane->>UI: Edit web: replicas 2 → 5
    UI->>K: Patch Deployment web
    K-->>R: Watch event + audit event
    R->>G: Commit web.yaml to reverser/test
    Note over A,K: Application OutOfSync on web
    Jane->>K: CommitRequest "Raise web replicas for the load test"
    R->>G: Force-push proposals/test/7k2xq<br/>(main + web.yaml, message = the save)
    G-->>W: push event
    W->>G: Open pull request into main

    alt Reviewed and merged
        G->>A: main moved
        A->>K: Sync main (replicas already 5)
        Note over A,K: Synced: test runs main again
        R->>R: Proposal Accepted
    else Closed without merge, or deadline passed
        R->>G: Delete proposals/test/7k2xq (on expiry)
        A->>K: Nightly sync of main: replicas 2
        R->>G: Commit web.yaml (by Argo CD) to reverser/test
        R->>R: Proposal Rejected or Expired
    end
```

Every arrow except the workflow's exists today. The new parts are the proposal branch and the
proposal's states.

## Opening the pull request without the Git host's API

### What each host gives a plain `git push`

| Git host | Opens a pull request | Updates it | Tells Git it was closed without merge |
| --- | --- | --- | --- |
| GitLab | Push options `merge_request.create`, `merge_request.target=main`, `merge_request.title`, `merge_request.description` | A push to the same branch | No: the branch stays |
| Gitea | AGit: push to `refs/for/main` with `-o topic=…`; `title` and `description` options | A push with the same topic and `-o force-push=true` | No: there is no branch, the head is `refs/pull/N/head` |
| Forgejo | AGit, as Gitea; the topic can also be in the ref, `refs/for/main/<topic>`; title and body default to the commit message | As Gitea | No, as Gitea |
| GitHub | Nothing at push time | A push to the head branch | No |
| Azure DevOps | Nothing at push time | A push to the source branch | No |

The Gitea and Forgejo rows are read from their source
(`services/agit/agit.go` in each). Gitea refuses a push without a topic, prefixes the head with the
pusher's username, and refuses a non-fast-forward update unless `force-push` is set: a proposal
rebuilt on a newer `main` needs it. The GitLab row is from GitLab's documentation as remembered and
still to be checked.

go-git, which GitOps Reverser pushes with, sends push options (`PushOptions.Options` in v6). Whether
it accepts Gitea's reply to a `refs/for/` push, which reports a different ref than the one pushed,
is not tested. The e2e cluster already runs Gitea, so it can be.

### On GitHub: the push is the webhook

The operator pushes with its own credentials, so a push to a proposal branch starts GitHub Actions
workflows. The proposal branch's commit message carries the title and body. No outbound webhook is
needed:

```yaml
name: proposals
on:
  push:
    branches: ["proposals/**"]
  pull_request:
    types: [closed]
permissions: {}
jobs:
  open:
    if: github.event_name == 'push' && !github.event.deleted
    runs-on: ubuntu-latest
    steps:
      - uses: actions/create-github-app-token@v2
        id: app
        with:
          app-id: ${{ vars.PROPOSALS_APP_ID }}
          private-key: ${{ secrets.PROPOSALS_APP_KEY }}
      - env:
          GH_TOKEN: ${{ steps.app.outputs.token }}
          REPO: ${{ github.repository }}
          BRANCH: ${{ github.ref_name }}
          MESSAGE: ${{ github.event.head_commit.message }}
        run: |
          if [ -n "$(gh pr list -R "$REPO" --head "$BRANCH" --state open --json number -q '.[].number')" ]; then
            exit 0   # the push updated the open pull request
          fi
          gh pr create -R "$REPO" --base main --head "$BRANCH" \
            --title "$(printf '%s\n' "$MESSAGE" | head -n1)" \
            --body "$(printf '%s\n' "$MESSAGE" | tail -n +3)"
  close:
    if: >-
      github.event_name == 'pull_request' && !github.event.pull_request.merged &&
      startsWith(github.event.pull_request.head.ref, 'proposals/')
    runs-on: ubuntu-latest
    permissions: {contents: write}
    steps:
      - env:
          GH_TOKEN: ${{ github.token }}
          REPO: ${{ github.repository }}
          REF: ${{ github.event.pull_request.head.ref }}
        run: gh api -X DELETE "repos/$REPO/git/refs/heads/$REF"
```

- **Open with a GitHub App token.** A pull request opened with `GITHUB_TOKEN` starts
  no other workflows, so CI would never run on it.
- **Pass the commit message through `env`.** Inlining `${{ … }}` in `run` lets a commit message
  inject shell.
- **Deleting the branch is the rejection signal** the operator reads.
- **Expiry needs no API on GitHub, if** deleting a pull request's head branch closes the pull
  request, as remembered for branches in the same repository. Then the operator closes it by
  deleting the branch at the deadline. Check before relying on it.

Azure DevOps works the same way: a pipeline triggered on `proposals/*` runs `az repos pr create`.

### What the operator observes

| Signal | Means | Read from | Works on |
| --- | --- | --- | --- |
| `main`'s files equal the proposal branch tip's, for every object | `Accepted` | Fetching `main` | Every host |
| The deadline passed | `Expired` | The clock | Every host |
| The proposal branch is gone, and not accepted | `Rejected` | The ref advertisement | Only where something deletes it: the GitHub workflow above, or a person |

So without a relay, the operator sees open, accepted and expired. A rejection then counts as an
expiry. Whatever decides "rejected" (a person closing the pull request, failed CI, a label, a
calendar) lives in the relay, which says so by deleting the branch. The operator keeps three plain
signals and any rule can be built on top of them.

### Other relays

- **Watch the proposal objects.** A relay with read access in the namespace needs nothing else.
- **An outbound webhook,** for relays outside Kubernetes and hosts whose CI does not run on push:
  a signed hint naming the proposal, its state, branch and base, sent on each state change, at
  least once, and idempotent on proposal UID and state.
- **GitOps Promoter** (argoproj-labs) has, as remembered, a `PullRequest` kind it reconciles against
  GitHub, GitLab and Forgejo. A small controller could turn a proposal into one, keeping the host
  token there. Not checked.

## Why not a revert on the `CommitWindow`

The field test from [where each concept lives](idea-commit-window-records.md#where-each-concept-lives):
a field about when, how or what to finish goes on the `CommitRequest`; a field about what a window
collects goes on the write or the `GitTarget`; a `CommitWindow` only reports. "Revert this unless it
is accepted" is none of the three. It is about what happens to a change **after** it was published.

| | `CommitWindow` | A proposal |
| --- | --- | --- |
| Lifetime | Seconds to a minute open, deleted 48 hours after its outcome | Days, until accepted, rejected or expired |
| Size | One window: a 5-second idle timeout splits a UI session into several | One change: everything a person did before saying "done" |
| Who writes it | The operator only; nothing reads it back | The operator, and its decisions depend on it |
| Restarts | Assumed away ([commit-window-use-cases.md](commit-window-use-cases.md)) | Certain over days, so it must be rebuilt from Git and its object |
| Ends | Once | Accepted, rejected or expired |

The concept table gains a row:

| Concept | Lives in | Answers |
|---|---|---|
| A change offered for review | A proposal | Which objects, whose, which branch, and whether `main` took it |

## Why not a branch per window

1. **Commits hold whole objects.** A later window on the same object writes the whole object,
   including the earlier, unreviewed edit. The second branch carries the first one's change.
2. **The worker is keyed by repository branch.** Branch claims, `GitBranch` objects and grants all
   assume a `GitTarget` writes one branch it holds.
3. **Under option A, the test environment applies one branch.** With a branch per window, none of
   them is what the cluster runs.

So the write branch stays as it is, and proposals are **derived** branches: the operator builds them,
force-pushes them, and deletes them. A `GitProvider` grant allows them by pattern, such as
`proposals/{consumer.namespace}/*`. A pending write's actions already replay onto a newer tip
([definitions.md](../definitions.md#write-side)), and a proposal branch is those actions on `main`'s
tip.

## The proposal

### What it holds

- **Objects:** the Kubernetes objects its windows wrote, by UID and path, with the content each has
  on the write branch now.
- **Authors:** established from the windows' audit facts, never asserted.
- **Base:** the `main` commit the proposal branch was last built on.
- **Branch:** its proposal branch, and that branch's tip.
- **Deadline**, and its **state**.

### How windows join

- **A committed window joins its author's open proposal on that `GitTarget`,** or opens one. A
  proposal stays within one `GitTarget`, as a window does
  ([decision-commit-windows-per-gittarget.md](decision-commit-windows-per-gittarget.md)). Windows by
  an applier (Argo CD syncing `main`, Flux) never join one.
- **An object belongs to at most one open proposal.** Another author's write to it joins that
  proposal and adds the author. The pull request then carries a second person's change under the
  first one's title; the alternative, marking the proposal `Conflicted`, blocks the first author
  for something they did not do.
- **A save seals it.** A `CommitRequest` ends the change and its message becomes the proposal's
  commit message, so the pull request's title and body. Without one, a quiet period (`sealAfter`,
  say 15 minutes) seals it. After the seal, the author's next window opens a new proposal. With
  change keys, a key names a proposal, and a save with that key seals it.

### Its branch

The proposal branch is `main`'s tip with each of the proposal's objects at its write-branch content
(or removed, for a deletion), in one commit. The operator rebuilds it when a window joins and when
`main` moves.

**A conflict stops the rebuild.** If `main` changed one of the objects since the proposal's base,
the rebuild would silently undo that change on `main`. The proposal reports `Conflicted` instead and
keeps its branch as it was.

### Its states

```mermaid
stateDiagram-v2
    [*] --> Open: a window commits
    Open --> Sealed: save, or sealAfter
    Open --> Conflicted: main changed an object
    Sealed --> Conflicted: main changed an object
    Sealed --> Accepted: main holds the content
    Sealed --> Rejected: branch deleted, not accepted
    Sealed --> Expired: deadline passed
    Conflicted --> Expired: deadline passed
    Accepted --> [*]
    Rejected --> [*]
    Expired --> [*]
```

### One action at the end, whatever the outcome

When a proposal ends, its objects go back to **`main`'s current content**. That one rule is right
for every ending, so the operator never has to be sure which ending it was:

- **Merged as proposed:** `main` already holds the content, so nothing changes.
- **Merged after a reviewer changed it:** the test environment takes the reviewed version.
- **Merged, and `main` changed the object again before the operator fetched:** the content check
  misses the moment and the branch is gone, so the proposal reads `Rejected`. Going back to `main`
  is still correct; only the reported state is wrong.
- **Closed or expired:** the edit is gone.

Under option B this action is Argo CD's next sync of `main`; on expiry the operator only deletes
the proposal branch. Under option A it is a commit:

1. **Wait for the objects to be quiet.** No open window may hold one of them; flush, then revert,
   as an apply already does ([bi-directional.md](../bi-directional.md#flush-then-apply)).
2. **Restore each object on `env/test` to `main`'s content,** or remove its file when `main` has
   none.
3. **Commit, with trailers naming the proposal,** and push.
4. **Ask the applier to apply,** with a new reason `Revert`, next to `ForeignCommit`. The applier's
   writes are [applier echoes](../design/applier-echoes.md) and open no window.

A create in the folder was adopted by a `CatchUp` apply, so it carries Argo CD's tracking
annotation, and a sync that prunes removes it. Syncs prune only when the `Application` sets
`automated.prune: true` ([bi-directional-argocd.md](../bi-directional-argocd.md)); without it, a
reverted create stays running and the proposal says so.

### Where it is configured

A policy on the `GitTarget`, beside its commit settings, since it says how the target's changes are
offered:

```yaml
spec:
  proposals:
    baseBranch: main
    branchPrefix: proposals/test-env
    sealAfter: 15m
    expireAfter: 72h        # from the seal
    onUnaccepted: Revert    # option A only; or Keep
```

And the object, one per proposal, in the `GitTarget`'s namespace (working name `ChangeProposal`):

```yaml
kind: ChangeProposal
spec:
  gitTargetRef: {name: test-env}
status:
  state: Sealed
  authors: [{username: jane@example.com}]
  title: "Raise web replicas for the load test"   # from the save
  branch: proposals/test-env/7k2xq
  branchCommit: 3a1f...
  baseCommit: 9e0c...        # main
  deadline: "2026-12-04T10:15:00Z"
  objects:
    - {group: apps, resource: deployments, namespace: shop, name: web, uid: 1c2d..., path: shop/deployments/web.yaml}
  commitWindows: [test-env-7k2xq, test-env-p9d3m]   # while the records last
```

## The two gaps

### Who the Argo CD user is

Every UI write is made by `argocd-server` with its own credentials, so the audit log names the
server and not the person ([idea-argocd-ui-user-attribution.md](idea-argocd-ui-user-attribution.md)).
Windows are cut per author, so everyone using the UI is one author: their edits share windows, and
would share proposals. This holds for both options.

- **Today:** fine for one person at a time, and for anyone editing as themselves (`kubectl`,
  Headlamp, k9s, any OIDC client).
- **With modest work:** the approximate tier from Argo CD's own audit Events, reported as "Argo CD
  says alice", never mixed into the audit match.
- **Exact:** the small upstream change that puts uid and resourceVersion on Argo CD's audit Event.

Until one of those exists, proposals by `argocd-server` should be marked as shared, not silently
credited.

### The environment branch following `main` (option A only)

Without it, other people's merges never reach the test environment, and `env/test` drifts further
from `main` every week.

- **A bot merges `main` into `env/test`.** Works today: the push reaches the `GitReceiver`, and a
  `ForeignCommit` apply brings it to the cluster. A merge conflict is the `Conflicted` case seen
  from the bot's side; the bot has to leave the proposal's version in place and report it.
- **The operator rebuilds `env/test` as `main` plus the open proposals.** Acceptance then needs no
  separate step. This is a new kind of write: the operator publishing content that did not come
  from the cluster. It changes a settled rule, that the parent branch is not followed once the
  write branch exists ([gittarget-parent-branch.md](../design/gittarget-parent-branch.md)), so it
  needs its own decision.

Option B has no such gap: Argo CD follows `main` itself.

## What is in reach

| Piece | Today | With records and keyed saves | Still new |
| --- | --- | --- | --- |
| UI edits land in Git | Yes: a one-way `GitTarget` (B), or an `ArgoCDClaim` (A) | | |
| See which objects a window wrote, its author and commit | Commit trailers only | `CommitWindow` | |
| "I am done", with a message | `CommitRequest` | Per change key | |
| Group several windows into one change | | Change key; author plus quiet time as a fallback | The proposal |
| Per-person grouping for Argo CD UI users | | | Argo CD Event tier |
| A branch with one change on `main`'s tip | | Replay of pending-write actions exists | Publishing it |
| A pull request | | | Push options, or a workflow on push |
| Accepted, rejected, expired | | | Content check, ref check, deadline |
| Back to `main` | B: Argo CD's sync of `main` | | A: revert commit, apply reason `Revert` |
| Test follows `main` | B: Argo CD; A: a bot | | A: the operator rebuild, if wanted |

## Phases

### Phase 0: the demo with no operator change

Option B, on GitHub or Gitea:

- The test `Application` syncs `main`, `selfHeal: false`, automated sync off.
- A `GitTarget` writing `reverser/test`, with `main` as its parent branch.
- A workflow on push to `reverser/test`: for each commit by GitOps Reverser whose author is not an
  applier, branch from `main`, take the commit's files, push `proposals/test/<commit>`, and open a
  pull request titled from the commit (the `CommitRequest`'s message, when there was one).
- The [GitHub workflow above](#on-github-the-push-is-the-webhook) closing the loop, and a scheduled
  job running `argocd app sync` nightly as the reset.

What it shows, end to end: an edit in the Argo CD UI, the `Application` going `OutOfSync`, a pull
request appearing with the save's message, a merge turning the `Application` `Synced`, and an
unmerged edit disappearing at the reset.

Its limits are the reasons for the later phases: one pull request per window (too many), every UI
user as `argocd-server`, and a pull request that stays open after the reset took its edit away.

### Phase 1: proposals in the bot

The same bot, now watching `CommitWindow` records instead of commits: group windows per author until
a save or a quiet period, one pull request per group, title from the save's message. Still no
operator change. This is where the grouping is tried before the operator commits to it.

### Phase 2: proposals in the operator

The kind, the `GitTarget` policy, proposal branches, the three signals, push options for the hosts
that take them, and deleting the branch at the deadline. Build it only if phase 1 shows the
grouping holds up.

### Phase 3: an environment branch

Option A: the environment branch, the revert with its apply reason, and following `main`, after
its own decision. Only if edits must survive other people's merges.

## What this is not

- **Not a merge bot.** The operator never merges, approves or reads a pull request.
- **Not a Git host client.** No GitHub, GitLab or Azure DevOps API in the operator; only pushes,
  their options, and branch deletes.
- **Not on the `CommitWindow`.** The record stays read-only and short-lived.
- **Not a branch per window.**
- **Not promotion.** Acceptance takes a change into `main`'s test folder; carrying it to another
  environment is the product layer's job
  ([idea-application-editing.md](idea-application-editing.md#open-design-questions)).
- **Not a transaction.** The edit is live from the moment it is made; going back restores declared
  state, not side effects (a deleted volume, a Job that ran).
- **Not across `GitTarget`s.** A relay may bundle two proposals into one pull request.
- **Not a lock.** Nothing stops a write to an object under review; there is no admission webhook. A
  write joins the proposal instead.

## Open questions

1. **What a sync resets.** A sync sets every field Git declares. A field the edit added that Git
   does not declare (a new label, an extra env var) is kept by a client-side apply that never held
   it, and by a server-side apply while the edit's field manager owns it. Under option B such an
   addition can survive the reset; under A it depends on whether Argo CD applied it in between.
   Measure both apply modes before promising "back to what it was".
2. **A pull request outliving its edit (option B).** After the reset, the open pull request still
   proposes the change, and merging it brings the change back. Proposed: keep it open until the
   deadline, and let the relay comment that the live edit was reset.
3. **The name.** `ChangeProposal` reads well and keeps "change" for the logical change a key
   names. Not `PullRequest` or `MergeRequest` (host words), `Review` (the act, not the object), or
   anything with "staging" ([why](decision-commitrequest-and-commitwindow.md#and-the-names)).
4. **Edits on the proposal branch.** A reviewer may push a fix to it. Proposed: once a commit the
   operator did not make is on the branch, the operator stops rewriting it, and acceptance compares
   `main` with that tip. [One action at the end](#one-action-at-the-end-whatever-the-outcome) brings
   the reviewed version to test either way.
5. **What cannot be reset.** Under B, objects the edit created (Argo CD never tracked them). Under
   A, objects no applier applies, and creates when the sync does not prune. Under both, fields kept
   out of Git by sanitizing. The proposal should list them, so its end state never claims more than
   happened.
6. **Restarts.** Proposals outlive any process, so every decision must be rebuilt from Git and the
   object, never from memory. The decisions still enter the branch queue as named facts
   (`ProposalAccepted`, `ProposalExpired`, `RevertWritten`), as design statement 1 asks.
7. **Facts to measure before phase 2:** that deleting a head branch closes a GitHub pull request;
   that go-git accepts Gitea's and Forgejo's reply to a `refs/for/` push; GitLab's push options as
   they are today; and whether GitOps Promoter's `PullRequest` kind can serve as the relay.
