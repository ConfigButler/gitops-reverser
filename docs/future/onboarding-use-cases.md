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

## The journey

**Discover, then generate, then edit, then check.** A team new to the product walks all four in
order. Each step also stands alone: a team that already knows its folder starts at the second, and
one that wrote its own configuration only checks it.

## The use cases

### O1. Find a starting point

> "Which folder of my repository should I try first?"

A team has a repository of several applications and environments, built and applied in more than
one way, and no idea which folder suits GitOps Reverser best.

A useful answer lists the folders worth trying, and for each:

- what applies it to a cluster, where the repository says so;
- what else it depends on, such as a shared base or a file another folder reads;
- what would stop GitOps Reverser from adopting it, in words the team can act on;
- what could not be judged from the repository alone, such as an applier defined somewhere else.

The answer ranks nothing as "the" folder: the team knows its own priorities. It makes the choice an
informed one.

### O2. Create my first target

> "I chose this folder. Help me configure it."

The team has picked a folder, and the platform team has given it a branch and a cluster connection
to use. It wants a configuration it can apply, not a list of fields to look up.

A useful answer is a complete draft: every required setting filled in from what the team supplied
and what the repository shows, nothing optional added for its own sake, and nothing invented that
the team did not give. Alongside it:

- the exclusions the folder needs, as suggestions (O3);
- the next steps a `GitTarget` alone does not cover: choosing what to mirror, and, when Flux or
  Argo CD applies the same folder, coordinating with it.

### O3. Decide what to leave alone

> "This folder also holds scripts, examples and configuration. What should GitOps Reverser leave
> alone?"

Many folders hold more than manifests. Some of it GitOps Reverser cannot manage; some of it the
team wants to keep editing by hand.

A useful answer suggests exclusions for the team to review, never decides them:

- each suggestion says why it is made, and which files in the folder it matches today;
- a suggestion that would also match files added later says so;
- it suggests nothing it cannot back up, such as excluding a file it found something reading;
- where the right answer depends on what the team means, such as a manifest nothing seems to
  apply, it asks instead of suggesting.

A complete list is not the goal. A short list the team understands, and can change, is.

### O4. Check my choices

> "I edited the generated configuration. Does it still work?"

The team changed the draft: renamed it, dropped a suggestion, added a pattern of its own. Or it
wrote the configuration by hand. Before applying it, it wants to know where it stands.

A useful answer checks the configuration the team will apply, and says:

- what each exclusion matches now, including one that matches nothing;
- whether the folder passes the checks the repository allows, for this version of it;
- what is left: each remaining blocker with its fix, what the repository could not tell, and the
  checks that only the cluster can make, such as whether a watched object is already declared in
  a file the team excluded.

Run again after every edit, this is the loop that gets a team to a configuration it trusts.

## What every answer holds to

- **Say what the repository shows, and no more.** "No reader was found in this repository" is a
  finding; "nothing reads this file" is a guess, since a script or a deployer elsewhere may read
  it.
- **Suggest for review.** The team decides what is managed. Every suggestion can be edited, and
  the next check uses the edit.
- **Name what remains.** A passing check covers the folder as the repository shows it. The
  decisions left to the team and the checks left to the cluster are listed, not implied away.
- **Need no cluster, change nothing.** Every step reads the repository and prints its answer.
  Applying it is the team's step.

## How we will know it serves them

- A team new to the product gets from a repository to an applied `GitTarget` without a refusal it
  could have seen beforehand.
- Every blocker the tool reports comes with a fix the team can carry out, and every check left to
  the cluster is one the operator then makes.
- A suggestion the team accepts never excludes a file the folder's build or applier needs.
