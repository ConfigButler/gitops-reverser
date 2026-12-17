# Idea: a version that moves only when the content does

> **Status: decided and built on 2026-12-17.** No webhook: folder-apply solves it in the write itself
> ([`contentPatch`](../../internal/folderapply/push.go)), as a part of
> [step 2 of the live merge](merge-while-applying-plan.md#steps). Measured with Kubernetes 1.37, and tried with kcp.

**`resourceVersion` moves with every write, also when only the status changed.** For us that cost three things:

| Where | What it costs |
|---|---|
| folder-apply wrote at the version it read | A status update in between gave a `409`. It read and merged again, and gave up after three retries. Not any more |
| folder-apply deletes an object | The same, and it still does |
| The watch sends every status update | GitOps Reverser has to look at each one, to see that nothing changed |

The idea: a webhook puts a number in an annotation, and raises it only when the content changes. Anybody can then see
whether an object was edited, by comparing two numbers.

## Kubernetes has half of it

`metadata.generation` is such a number, kept by the API server itself. But not for every type, and not for labels:

| Type | The spec or data changes | A label changes | The status changes |
|---|---|---|---|
| `Deployment`, `CronJob`, `HorizontalPodAutoscaler`, `Ingress`, `NetworkPolicy`, `PodDisruptionBudget` | +1 | Stays | Stays |
| `ConfigMap`, `Secret`, `Service`, `ServiceAccount`, `Role` | Has none | Has none | |

## What our own number would do

It does not need a webhook server: a `MutatingAdmissionPolicy` runs inside the API server, and can compare the old object
with the new one. I tried one that raises the number when the `spec` of a `Deployment` changes:

| What happens | Our number | `generation` |
|---|---|---|
| Created | 1 | 1 |
| Somebody edits the spec | 2 | 2 |
| A status update | 2 | 2 |
| Somebody writes `99` in the annotation | 2 | 2 |
| **`kubectl scale`, or an autoscaler** | **2: missed** | 3 |
| **A status update that also writes `77` in the annotation** | **77** | 3 |
| **200 edits after the policy was removed** | **Did not move** | +200 |

It is fast: about half a millisecond for each write. **But it is not always right,** and it is wrong in the bad
direction: it says that nothing changed when something did. We would then write over an edit, which is what we are
trying to prevent.

- **`kubectl scale` writes another object,** a `Scale`, and a policy cannot put an annotation on the `Deployment` there.
- **A policy that is gone or fails is silent.** The choice is between missing edits and refusing every write in the
  cluster while it fails.
- **Another webhook can change the object after ours.** This was not tried.

Some of this can be repaired with more rules. Every cluster we follow would still have to install it, and GitOps
Reverser [ships no webhook today](../spec/where-validation-lives.md), on purpose.

## Would it make the merge faster?

**No, the merge is not what takes time.** For a `Deployment` with 8 containers and 80 environment variables:

| Step | Time |
|---|---|
| Compare two versions | 0.1 ms |
| Merge three versions | 0.4 ms |
| Read how the lists of a type merge, once for each run | 7 to 17 ms |

A number says **that** something changed, and a merge has to know **what** changed. So it still needs both versions. What
does cost time is reading and writing again after a `409`, and a number cannot prevent that: the API server only checks
`resourceVersion`.

## What we do: the write says what it depends on

A JSON patch can hold a `test`. The API server runs it against the object as it is at that moment, and refuses the whole
patch when the value is another one:

```json
[
  {"op": "test", "path": "/metadata/uid", "value": "6d0c…"},
  {"op": "test", "path": "/spec", "value": {"replicas": 1, "template": {}}},
  {"op": "replace", "path": "/spec/replicas", "value": 3}
]
```

**That is "write only when the content is still what I read", without a new number.** A status update no longer matters,
and an edit still stops the write. I let something update the status of a `Deployment` all the time, and wrote to it 200
times:

| The write is sent | Of 200 writes, how many landed the first time |
|---|---|
| At the `resourceVersion` that was read, as now | 1 |
| As a patch that tests the `spec` | 200 |

When the `spec` had changed, the patch was refused. The API server does this for every type, nothing has to be
installed, and `kubectl scale` is seen too, since it changes the `spec`.

In folder-apply this is how a merged object is sent:

- Test the `uid`, and everything that folder-apply merges: the labels, the annotations, and all but the status.
- Test a field that is not there for `null`. That passes while it is missing, and fails once somebody adds it.
- A failed test is answered with `422`, as is an object that is not valid. After a `422`, read the object again. Did the
  content change, then merge again. Is it the same, then the object was refused.
- A field that a push sets to `null` is written. The merge patch that was used before reads `null` as "remove".
- The API server compares the JSON as text, so both sides have to write a value in the same way. They do, also for
  characters that JSON escapes.
- A deletion cannot hold a test. It keeps checking the `uid` and the `resourceVersion`, and is tried again.

**It works the same for a custom resource and in kcp.** The tests of folder-apply's merge, run against a kcp workspace,
all did the same there, as far as kcp has the types.

## And a number inside GitOps Reverser?

**It has the useful part already.** For each object it keeps [a hash of the cleaned
content](../../internal/watch/desired_state_change_filter.go), and drops an update whose hash is the same. That is how it
ignores status updates.

| | A hash | A rising number |
|---|---|---|
| The same content gives the same value | Yes, also after a restart | No: going to `a2` and back to `a1` is two steps |
| Says which of two versions is newer | No | Yes |
| Has to be kept | No, it can be computed again | Yes, and it starts again after a restart |

The branch worker also numbers the versions it sees, in the order of the watch. So both exist, each where it is
needed. A number of our own would not help folder-apply, which does not see our memory, and cannot have the API server
check it.

**Sorting is not needed for either.** JSON from Go always has its fields in the same order. Lists may not be sorted: the
order of init containers decides what runs first.

## Decided

1. **No webhook and no policy.**
2. **A patch with tests in folder-apply: built.** An object whose status changes all the time no longer makes an apply
   fail.
3. **Keep the hash** for what the watch delivers.
