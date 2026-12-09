# Getting a repository started: what people need

Status, 2026-12-09: **the needs the onboarding tool serves.** Each use case says who has the need,
what they ask, and what a useful answer gives them. How the tool meets them is
[the onboarding CLI design](../design/onboarding-cli-improvements.md); what the operator does with
a folder once a `GitTarget` points at it is [adopting a repository](adopting-a-repository-use-cases.md).

## Who has the need

- **The application team** owns a repository and wants its live changes saved there. It knows its
  folders, but not what GitOps Reverser makes of them.
- **The platform team** runs GitOps Reverser and hands out the branch and the cluster connection.
  It wants teams to start on their own, without a negotiation per repository.

Neither should have to apply something to a cluster to learn whether it would work.

## Two ways to hold a folder

- **The cluster is the truth.** The folder is exactly what runs: every manifest in it is a watched
  object, a manifest whose object is gone is removed, and nothing is kept there by hand. This is the
  direction GitOps Reverser is built for, and a plain folder of manifests fits it best: every file
  is one the operator owns.
- **Git and the cluster share the folder.** Mirrored objects sit beside files the team keeps by
  hand, and a removal is mirrored only when the operator sees it happen.

GitOps Reverser advises the first, where it fits. The Kubernetes API is where changes are made,
and Git follows it completely: that is why keeping the folder fully in sync, pruning included, is
the best way to hold a folder. It is also why the advice needs care. Switched on carelessly,
pruning removes files a team still wanted: every manifest whose object the cluster does not have,
in the first commit. It is the best way when:

- the folder can mirror the cluster in full, which a plain folder of manifests always can;
- everything the folder holds is something GitOps Reverser watches;
- the team has seen what the first sync will do, and expects it;
- nothing in the folder is kept by hand in Git alone.

Until then, the safe default stays: nothing is removed on a guess, only when a removal is seen.

A team chooses one per folder. The tool tells it about the direction and the advice where the
choice is made, says which folders fit the first, and makes the consequences of the choice visible
before anything is switched on.

## The journey

**Discover, then generate, then edit, then check.** A team new to the product walks all four in
order. Each step also stands alone: a team that already knows its folder starts at the second, and
one that wrote its own configuration only checks it.

> "I have never done this. Ask me what you need, and tell me what each choice means."

A person starting out is best served by a conversation, as a project generator holds one: a
question at a time, each with a sensible answer to accept, and an explanation where a choice has a
consequence. The direction, the advice to keep the folder in sync, and what pruning can remove are
explained at the question that turns it on. Every answer can also be
given up front, so the same setup can be scripted, and the conversation ends by showing that
script.

## The use cases

### O1. Find a starting point

> "Which folder of my repository should I try first?"

A team has a repository of several applications and environments, built and applied in more than
one way, and no idea which folder suits GitOps Reverser best.

A useful answer lists the folders worth trying, and for each:

- what applies it to a cluster, where the repository says so;
- what else it depends on, such as a shared base or a file another folder reads;
- whether it can be a mirror of the cluster, or only shares its contents with one;
- what would stop GitOps Reverser from adopting it, in words the team can act on;
- what could not be judged from the repository alone, such as an applier defined somewhere else.

The answer ranks nothing as "the" folder: the team knows its own priorities. It makes the choice an
informed one.

### O2. Create my first target

> "I chose this folder. Help me configure it, and what it watches."

The team has picked a folder, and the platform team has given it a branch and a cluster connection
to use. It wants a configuration it can apply as it stands.

A useful answer is a complete draft of both halves: where the changes go, and which objects are
mirrored. Every required setting is filled in from what the team supplied and what the repository
shows, nothing optional is added for its own sake, and nothing is invented that the team did not
give.

- **What it watches starts from what the folder holds.** Every kind of object in the folder, in
  every namespace it uses, is covered, so no manifest is left outside the mirror by accident. The
  team adds what it wants mirrored beyond that.
- **How far that reaches is stated.** Watching a kind of object in a namespace means every object
  of that kind there, including ones another folder or team keeps. The draft says so, shows how
  many more that is when it can see the cluster, and lets the team narrow it with a choice of its
  own. It never guesses that choice from the labels it happens to find.
- **Where the repository cannot tell, the draft says so.** Naming a type of object for the cluster
  needs to know the cluster's types, custom ones included. A draft made without the cluster
  resolves what the repository and the standard types allow, and names the rest instead of
  guessing. A configuration is either complete, or an incomplete draft that lists what it still
  needs: never an empty part presented as finished.
- **Alongside it:** the exclusions the folder needs, as suggestions (O3), and the next steps the
  draft cannot cover, such as access the platform team must grant, or coordinating with Flux or
  Argo CD when one applies the same folder.

### O3. Decide what to leave alone

> "This folder also holds scripts, examples and configuration. What should GitOps Reverser leave
> alone?"

Many folders hold more than manifests. Some of it GitOps Reverser cannot manage; some of it the
team wants to keep editing by hand.

A useful answer suggests exclusions for the team to review, never decides them:

- each suggestion says why it is made, and which files in the folder it matches today;
- a suggestion that would also match files added later says so;
- it suggests nothing it cannot back up, such as excluding a file it found something reading;
- a manifest is never suggested: in a folder that mirrors the cluster, a manifest's fate is the
  cluster's, and keeping one by hand is a choice the team makes about both the folder and what it
  watches.

A complete list is not the goal. A short list the team understands, and can change, is.

### O4. Check my choices

> "I edited the generated configuration. Does it still work?"

The team changed the draft: renamed it, dropped a suggestion, narrowed what it watches. Or it wrote
the configuration by hand. Before applying it, it wants to know where it stands.

A useful answer checks the configuration the team will apply, and says:

- what each exclusion matches now, including one that matches nothing;
- for each manifest, what is set to happen to it: mirrored; excluded by how the team narrowed what
  it watches, and so at risk of removal in a folder kept in sync, which only the cluster's own
  copy of the object can settle; or outside everything it watches, and so left untouched, never
  updated; or not known yet;
- each configuration error, as an error: a setting the cluster would refuse is not an open
  question;
- whether the folder passes the checks the repository allows, for this version of it;
- what is left: each remaining blocker with its fix, what the repository could not tell, and the
  checks only the cluster can make.

Run again after every edit, this is the loop that gets a team to a configuration it trusts.

### O5. Know what switching it on will do

> "If the cluster is the truth for this folder, what happens to Git when I switch it on?"

A team that chooses the mirror wants to see its first commit before it happens: which manifests
will be removed because their objects do not exist, which will change, and which objects will be
added. A surprise here is a deleted file in a team's repository.

A useful answer is an estimate of that first sync, made with read access to the cluster and the
configuration the team will apply, and made for the folder kept in sync even when the
configuration does not ask for it yet: a sync that removes nothing on a guess shows nothing about
the one that does. The team reviews the removals itself; a count of them is not a review. Without
that access, the answer says what cannot be known yet, and offers the other safe way to see it: a
first commit on a branch nothing deploys, read like any change before the folder that runs is
switched over.

An estimate holds for the repository, the configuration, the cluster and the access it was made
with. It says so, because any of them can change before the configuration is applied. It names
whose access it used: what the team can read may differ from what GitOps Reverser's own
connection reads.

## What every answer holds to

- **Say what the repository shows, and no more.** "No reader was found in this repository" is a
  finding; "nothing reads this file" is a guess, since a script or a deployer elsewhere may read
  it.
- **Suggest for review.** The team decides what is managed and what is watched. Every suggestion
  can be edited, and the next check uses the edit.
- **Name what remains.** A passing check covers the folder as the repository shows it. The
  decisions left to the team and the checks left to the cluster are listed.
- **Advise, and say what the advice costs.** A recommended answer comes with its reason and its
  risk, at the point where it is chosen. A choice that can remove files is never made for a person
  who did not read the question.
- **Read, never change.** Every step reads the repository, and the cluster only when given access.
  It prints its answer, or writes it to the one file the person names. Applying it is the team's
  step.

## How we will know it serves them

- A team new to the product gets from a repository to an applied `GitTarget` without a refusal it
  could have seen beforehand.
- A team that chooses the mirror finds no manifest removed in its first commit that the estimate
  did not show, as long as the repository, the configuration and the cluster are as they were when
  it was made; and no manifest left outside what it watches without being told.
- Every blocker the tool reports comes with a fix the team can carry out, and every check left to
  the cluster is one the operator then makes.
- A suggestion the team accepts never excludes a file the folder's build or applier needs.
