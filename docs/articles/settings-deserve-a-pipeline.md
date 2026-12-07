# Your settings deserve a pipeline too

The EU's new rules for software and digital services hold a configuration change to the same
standard as a code change. This article gives developers a short map of those rules with links to
the texts, and a practical answer for the settings that decide who may do what.

It is an overview for developers, not legal advice. Which rules bind you depends on what you build,
who uses it and where you sell it, and that is a question for your legal or compliance team.

## The rules in one table

| Rule | Who it binds | Applies | What it says about configuration |
| --- | --- | --- | --- |
| [Cyber Resilience Act](https://eur-lex.europa.eu/eli/reg/2024/2847/oj) (CRA) | Manufacturers of hardware and software sold in the EU | Reporting since 11 September 2026, the rest from 11 December 2027 | A secure default configuration, protection against unauthorized access, and a record of access to and modification of data, services or functions |
| [NIS2](https://eur-lex.europa.eu/eli/dir/2022/2555/oj) | Essential and important entities in 18 sectors, including cloud, data center and managed service providers | Through national laws, due since 17 October 2024 | Change management, access control and logging; for digital infrastructure, change procedures that cover "changes to the configuration" |
| [DORA](https://eur-lex.europa.eu/eli/reg/2022/2554/oj) | Banks, insurers, investment firms and other financial entities | Since 17 January 2025 | Changes to "security parameters" are recorded, tested, assessed, approved, implemented and verified |
| [AI Act](https://eur-lex.europa.eu/eli/reg/2024/1689/oj) | Providers and deployers of AI systems | In stages; high-risk duties from 2 December 2027 | Automatic logs and human oversight for high-risk systems, which include AI used as a safety component in critical digital infrastructure |
| [Product Liability Directive](https://eur-lex.europa.eu/eli/dir/2024/2853/oj) | Anyone who places a product on the EU market, and software now counts | Products placed on the market from 9 December 2026 | Indirect: when software causes damage, the record of how it was set up is evidence |

## The CRA: the product carries the duty

The CRA is the rule most developers will meet first, because it binds the product rather than the
organization that runs it. Any product with digital elements sold in the EU, from a router to a
desktop application to a commercial software library, has to meet the essential requirements in its
Annex I. Three of them are about configuration and access. Part I, point 2 asks that a product:

- **(b)** is made available with a secure by default configuration, and can be reset to its
  original state;
- **(d)** protects against unauthorized access with appropriate control mechanisms, including
  authentication, identity or access management systems;
- **(l)** provides security information by "recording and monitoring relevant internal activity,
  including the access to or modification of data, services or functions".

So when your product has a settings page where an administrator grants a role, that grant is part
of the product's security, and the product is expected to record it.

The duty to report actively exploited vulnerabilities and severe incidents applies since
11 September 2026, through ENISA's
[Single Reporting Platform](https://www.enisa.europa.eu/cra-srp/), with a first warning due within
24 hours. The essential requirements, including a software bill of materials, apply from
11 December 2027. Free and open-source software developed outside a commercial activity is out of
scope, and open-source stewards, such as foundations, have a lighter set of duties.

Read more: the Commission's [CRA page](https://digital-strategy.ec.europa.eu/en/policies/cyber-resilience-act)
and its [reporting page](https://digital-strategy.ec.europa.eu/en/policies/cra-reporting).

## NIS2: the organization carries the duty

NIS2 binds organizations that run services, in sectors from energy and health to cloud computing,
data centers and managed services. It is a directive, so each Member State writes it into its own
law, and the national law is the one you follow. Article 21(2) lists ten measures, among them
security in development and maintenance (point e), access control policies (point i) and
multi-factor authentication (point j). Article 20 makes management approve those measures and
answer for them.

For digital infrastructure and digital service providers (cloud, data centers, DNS, managed and
managed security services, online marketplaces and others),
[Implementing Regulation (EU) 2024/2690](https://eur-lex.europa.eu/eli/reg_impl/2024/2690/oj) spells
the measures out. Its section 6.4 is change management, and it applies to "releases, modifications
and emergency changes of any software and hardware in operation and changes to the configuration".
An emergency change that skips the procedure still has to be documented, with the reason the
procedure could not be followed.

Auditors often map NIS2 onto ISO/IEC 27001:2022, whose Annex A has separate controls for
configuration management (8.9) and change management (8.32).

Read more: the Commission's [NIS2 page](https://digital-strategy.ec.europa.eu/en/policies/nis2-directive)
and ENISA's
[implementation guidance on the security measures](https://www.enisa.europa.eu/publications/implementation-guidance-on-nis-2-security-measures).

## DORA: the clearest sentence about configuration

DORA covers the financial sector, and its Article 9(4)(e) is the most direct statement of the idea in
any of these rules. A financial entity needs documented ICT change management for "changes to
software, hardware, firmware components, systems or security parameters", so that all changes are
"recorded, tested, assessed, approved, implemented and verified in a controlled manner".

Security parameters are settings: a role binding, an identity provider's issuer, a network policy, a
TLS minimum version. Article 17 of
[Delegated Regulation (EU) 2024/1774](https://eur-lex.europa.eu/eli/reg_del/2024/1774/oj) adds what
that process contains, including checking that security requirements are still met, assessing the
impact on existing security measures, and fallback procedures.

## AI Act: when an agent makes the change

Most coding and operations agents are not high-risk AI systems. Annex III of the AI Act does list
AI used as a safety component in the management and operation of critical digital infrastructure,
and a high-risk system has to keep automatic logs (Article 12) and allow human oversight
(Article 14). The digital omnibus,
[Regulation (EU) 2026/1744](https://eur-lex.europa.eu/eli/reg/2026/1744/oj), moved those duties
for Annex III systems to 2 December 2027.

Inside or outside the AI Act's scope, the question about an agent is the same as the question about
a person: what did it change, on whose behalf, and why.

## Product liability: software is a product

From 9 December 2026, the new Product Liability Directive treats software, including updates, as a
product under no-fault liability. It does not mention configuration. But when a claim arrives, the
history of how the software was set up and who changed it is part of the evidence.

## Configuration is where access is decided

Much of what decides who may do what is configuration, not code:

- Kubernetes `Role`s and `RoleBinding`s, admission policies and network policies;
- the identity provider's issuer, audiences and claim mappings;
- feature flags that turn a protection on or off;
- in your own product: a tenant's roles, an API key's scopes, rate limits, the integrations a
  customer has turned on.

A `ClusterRoleBinding` to `cluster-admin` changes more than most pull requests do. Yet code goes
through a pipeline, with review, tests, signed commits, a deploy job and a revert. A setting goes
through a console, `kubectl edit`, an admin page or a support tool, and its record is whatever that
tool keeps: an audit table, or the API server's audit log, often kept for weeks and recording
requests rather than the state they produced.

The rules make no such distinction. NIS2's implementing act says "changes to the configuration",
DORA says "security parameters" and the CRA says "modification of data, services or functions".

## What a pipeline gives a change

DORA's six verbs describe what a CI/CD pipeline already does for code. Settings can get the same,
and the third column shows how when they live as Kubernetes resources and GitOps Reverser writes
them to Git:

| A change is | For code | For a setting changed through the Kubernetes API |
| --- | --- | --- |
| Recorded | A commit with an author and a message | A commit per change, with the identity the API server authenticated and the reason sent with the write |
| Tested | CI runs the tests | The CRD's schema, its CEL rules and admission policies check every write before the API server accepts it |
| Assessed and approved | A pull request review | The change waits on a review branch and goes live when it is merged; or it is reviewed after the fact, like any commit |
| Implemented | The deploy job | The API server accepts the write, or Flux or Argo CD applies the merged branch |
| Verified | Deploy status and monitoring | The object's own status, and the applier's |
| Undone | `git revert` | `git revert`, which the applier applies |

## Why settings escape the pipeline

The pipeline was built for the people who write the code. A setting changes during an incident at
night, in a customer's own admin page, through a support tool, or by an agent. If each of those has
to become a pull request, the change waits for whoever knows the repository, or it goes around the
pipeline, and the record is whatever the tool around it kept.

So the answer is not to force every setting through a pull request. It is to make sure every
change, however it was made, ends up in the same reviewable, attributed, revertible history.

## Two ways to give settings the same rigor

**Git first.** For platform-wide security parameters, such as cluster RBAC, the API server's
authentication configuration and admission policies, changes are rare and their impact is wide. A
pull request before they take effect is the right process, and Flux or Argo CD applies the merged
result.

**The API first, with Git as the record.** For settings that change often, or that people outside
the repository change, such as a tenant's permissions, feature flags and limits, the change goes
through the Kubernetes API, from `kubectl`, a portal, a CI job or an agent:

1. **RBAC decides who may write which kind,** in which namespace, before anything else happens.
2. **The schema and admission policies test the value** at the moment of the write, so a wrong
   value is refused while its author can still fix it.
3. **GitOps Reverser writes the change to Git** as a commit, within seconds. With
   [author attribution](../attribution-setup-guide.md) the commit names the person or service account
   the API server authenticated, and [a reason sent with the write](explain-your-change.md) becomes
   the commit message.
4. **The commit is protected like any other.** GitOps Reverser can [sign its commits](../commit-signing.md)
   and [encrypt Secrets with SOPS](../sops-age-guide.md), and branch protection applies as usual.

When a kind needs approval before it takes effect, record its changes on a branch, and let a merge
decide what reaches production. The [coffee menu example](../for-application-teams.md#an-example-the-coffee-bar-menu)
shows this: an edit through the API becomes a commit on a branch, a pull request is merged, and
Flux applies the result to production.

Most systems need both ways, chosen per kind of setting. Both end in one Git history that holds
every change, whichever way it came in.

## What GitOps Reverser does not do

- **It does not make anyone compliant.** It produces a record. The rules ask for processes, people
  and decisions around that record.
- **A change through the API is live before it is in Git.** It reaches Git seconds later. A setting
  that must be approved before it takes effect belongs on a review branch or in the Git-first path.
- **Git history records the resulting state, not every event.** Commit windows group a burst of
  edits into one commit, and a restart resyncs rather than replaying each change. Keep the API
  server's audit log for event-level evidence.
- **Author attribution needs the API server's audit settings.** On a managed control plane that hides
  them, commits carry the configured committer instead.
- **Vulnerability handling, software bills of materials and incident reporting** are separate duties.

## Questions to ask about your own settings

Pick the settings that grant access or turn off a protection, and ask for each one:

- Where can it be changed, and by whom?
- Who changed it last, when, and why? Can you answer that in five minutes?
- What was its value last Tuesday?
- Is a wrong value refused when it is written, or found later?
- Can you undo a change without knowing what the previous value was?
- Does an emergency change leave the same record as a planned one?

If an answer depends on someone's memory or on a log that expires, that setting is not yet under the
rigor its code gets.

## Read the texts

The legal texts, on EUR-Lex:

- [Cyber Resilience Act, Regulation (EU) 2024/2847](https://eur-lex.europa.eu/eli/reg/2024/2847/oj)
- [NIS2 Directive, (EU) 2022/2555](https://eur-lex.europa.eu/eli/dir/2022/2555/oj) and its
  [Implementing Regulation (EU) 2024/2690](https://eur-lex.europa.eu/eli/reg_impl/2024/2690/oj)
- [DORA, Regulation (EU) 2022/2554](https://eur-lex.europa.eu/eli/reg/2022/2554/oj) and its
  [Delegated Regulation (EU) 2024/1774](https://eur-lex.europa.eu/eli/reg_del/2024/1774/oj) on the ICT
  risk management framework
- [AI Act, Regulation (EU) 2024/1689](https://eur-lex.europa.eu/eli/reg/2024/1689/oj) and the
  [digital omnibus, Regulation (EU) 2026/1744](https://eur-lex.europa.eu/eli/reg/2026/1744/oj)
- [Product Liability Directive, (EU) 2024/2853](https://eur-lex.europa.eu/eli/dir/2024/2853/oj)

Guidance:

- [The Commission on the CRA](https://digital-strategy.ec.europa.eu/en/policies/cyber-resilience-act)
  and [CRA reporting](https://digital-strategy.ec.europa.eu/en/policies/cra-reporting)
- [ENISA's Single Reporting Platform](https://www.enisa.europa.eu/cra-srp/)
- [The Commission on NIS2](https://digital-strategy.ec.europa.eu/en/policies/nis2-directive)
- [ENISA's implementation guidance on the NIS2 security measures](https://www.enisa.europa.eu/publications/implementation-guidance-on-nis-2-security-measures)
- [The Commission on the AI Act](https://digital-strategy.ec.europa.eu/en/policies/regulatory-framework-ai)

To try the API-first path, start with the [quick start](../quickstart.md), then
[attribute commits to Kubernetes users](../attribution-setup-guide.md).
