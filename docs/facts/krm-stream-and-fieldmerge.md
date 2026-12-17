# Fact: krm-stream and GitOps Reverser have the same three-way merge

> **reference**: durable background, measured on 2026-12-17 with krm-stream 0.10.0. Index: [`../INDEX.md`](../INDEX.md)

[krm-stream](https://github.com/ConfigButler/krm-stream) merges what somebody types in a form with what happens to the
object meanwhile. GitOps Reverser merges an edit in the cluster with a push to Git
([`fieldmerge`](../../internal/fieldmerge/change.go)). Both compare two versions with a common base.

**The merge in krm-stream is TypeScript, and runs in the browser.** Its Go part streams objects and checks patches, and
does not merge. So there is no code to share, but the rules are the same, and each side has something the other lacks.

| | krm-stream | `fieldmerge` |
|---|---|---|
| Language | TypeScript, no dependencies | Go |
| Takes | Base, draft and server version, in one call | The same (`Merge`), or the change between two versions and then the object to put it on |
| Returns | The merged object and the conflicts | The same from `Merge`, and otherwise the merged object |
| Both sides changed one field | The draft stays, and a person decides | The API wins |
| How lists merge | By the schema that the application passes | By the schema that the cluster serves |

## The same input gives the same result

Both got 5,000 random changes of a `Deployment`. The roles in krm-stream were swapped, so that in both the live object
wins.

| Result | Cases |
|---|---|
| The same | 3,890 |
| The same content, with items of a list in another order | 1,099 |
| An empty list against no list | 10 |
| Both sides added an item with the same name: krm-stream takes one of them, and `fieldmerge` merges the two | 1 |

## What GitOps Reverser can take from krm-stream

folder-apply now does all four, for [a request that says what the push changed](../future/folder-apply-protocol.md#what-the-push-changed):

- **The merge says where the conflicts are.** Beside the merged object it returns each field that both sides changed to
  another value, with the value that lost. `fieldmerge.Kept` answers another question: which other values Git holds.
- **A save is bound to a `uid` as well as a version.** The API server checks the version first, so an object that was
  deleted and made again also answers `409`. Compare the `uid` before merging again.
- **After a `409`, start again from what the person wanted.** Never send the old result with a newer version.
- **A version that moved is not a conflict.** A status update causes a `409` too.

## What krm-stream can take from GitOps Reverser

The first two were confirmed with its `LiveResourceStore`. Neither is reported as a conflict, so the person does not see
it:

| Case | What the draft holds |
|---|---|
| Somebody replaces `emptyDir` by a `configMap`, and the server sets `emptyDir.sizeLimit` | Both, which the API server refuses |
| Somebody changes the `name` of a `secretKeyRef`, and the server its `key` | Half of each. Kubernetes declares this map as one value (`x-kubernetes-map-type: atomic`) |
| A list item leaves out a key that has a default, such as `protocol: TCP` | No merge by item: the list is one value |
| A list is a set, such as finalizers, or one side has no list | The same |
| Somebody adds an item between two others, and the server changes the list | The new item is last. For init containers, that changes what runs first |

The schema is a difference too. An application copies it by hand into krm-stream, as the voter app does, and nothing says
so when it is missing. GitOps Reverser reads it from `/openapi/v3`.

## Share the cases, not the code

| | Share the test cases (proposed) | Share the code |
|---|---|---|
| How | One list of cases: the base, both sides, the schema, the result and the conflicts. Both test suites run it | The browser runs the Go merge as WebAssembly, or a server merges for the browser |
| Pro | The two cannot drift apart. krm-stream already has such [fixtures](https://github.com/ConfigButler/krm-stream/tree/main/conformance) for its Go and TypeScript parts | One merge |
| Con | Two merges to maintain | krm-stream gets a dependency, and a form has to wait for a module or a server |

The winner is not part of a case. A case names the two sides, and says which fields are in conflict.

Not compared: how both follow a watch.
