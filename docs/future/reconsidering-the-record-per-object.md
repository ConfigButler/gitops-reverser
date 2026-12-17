# Should the branch worker remember every object?

**Yes, but as an ordered line of versions, and not as one version that every event changes.** With that, the random test
finds no lost edit and no lost push, where it failed 13 of 3,000 runs before. How it works now is in
[the spec](../spec/merge-edits-by-field.md#what-the-branch-worker-remembers).

## What was wrong

The worker kept the last version that Git and the cluster had in common, to tell an edit from a pushed value. Keeping it
was right. But edits, snapshots, answers of folder-apply and commits all changed that one version, and they arrive in any
order. So each bug that was fixed made room for the next one.

| Now | Before |
|---|---|
| Git's side moves only when a commit is pushed, or when folder-apply says that it applied a push | Every event could move it |
| The cluster's side moves only with what the watch shows | The same version held both |
| `resourceVersion` says what came first | The order of arrival did |
| folder-apply answers what Git and the cluster agree on. It is the one place that had both in hand | The worker worked it out afterwards, from events |

## What was found on the way

| What happens | What went wrong |
|---|---|
| **An apply fails halfway, and somebody reverts the push** | The cluster kept running the reverted push, and nothing said so. The files were the same as before the push, so nothing seemed to have changed |
| Alice and Bob edit one object during an apply, and the watch starts again | Bob's edit was in Alice's commit |
| Somebody makes an object while a push creates the same one | Their fields never reached Git. The API server puts the two together without a conflict |
| Somebody makes an object, and its file is taken away before any apply wrote a name on it | It kept running for ever |
| Somebody pushes a new file for an object whose old file was about to come back | An edit was written over |

The first one is the most ordinary of all, and no random run could find it: the test only ever pushed new values.

## Why not remember one commit for each folder

The idea was to keep one commit, and to ask the API server with a dry run what the old file looked like. It does not work:

- **After an apply that failed halfway, the cluster is at no single commit.** Some objects have the push and others do
  not.
- **The API server does not answer the question.** It refuses to create an object that is there, also in a dry run. And
  a dry run of an update starts from the object as it is now, edits and all.
- **The worker still needs the version before an edit,** to write only what was edited.

## What the tests say

| Test | Result |
|---|---|
| Random runs, on the fake cluster | See [the pull request](https://github.com/ConfigButler/gitops-reverser/pull/578) for the last numbers. At first 13 of 3,000 failed, under fewer rules |
| [Scenarios](../../internal/git/testdata/folder-apply), on the fake cluster and with the real folder-apply on a real API server | All pass |
| Histories of one object, heard in any order ([`version_line_test.go`](../../internal/git/version_line_test.go)) | All 3,000 end with the same belief |

The random test is stricter than it was. It now also goes back to old content, removes fields, shows the worker a part of
the events, and has a default value that the API server fills in. And it checks each commit, not only the end: one may
not take out what the cluster runs, or hold what somebody else edited.

## What stays possible

- **Two edits cancel each other out in two commits, beside a push.** For a moment Git can hold the first edit and the push
  together, which no API server saw. The next commit corrects it.
- **Some orders have no right answer.** When a push takes a file away, somebody deletes the object, and a new file
  comes, the object is made again.
- **An edit whose event was lost has no author.** It gets a commit by an unknown author.

## What is next

Flux and Argo CD still use [the merge in Git](merge-while-applying-plan.md#flux-and-argo-cd), about 1,000 lines. Removing
it is step 3 of the plan, and does not have to wait for anything here.
