<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="../assets/logo-train-dark.png">
    <img src="../assets/logo-train.png" alt="SwitchTender" width="140">
  </picture>
</p>

# Compliance mapping

This maps what SwitchTender records to the change-management and audit-control clauses an assessor
asks about. It is a reference for the person answering the audit, not a claim of certification: the
tool produces the evidence, and your assessor decides whether your program satisfies the control.

Every mapping below points at the tamper-evident chain, which is free in every install: the
chain, RFC 3161 anchoring, signed per-run receipts, and offline verification with the open
verifier are Community features and always will be. The period change register that
`switchtender audit report` renders over a date range is a Team feature, so the evidence is
yours for nothing and the report that assembles it for an auditor is what a license pays for. Enterprise evidence operations add
control-mapped evidence packs and auditor-facing attestation reports, assembled for you on the same
cadence the `--evidence-dir` registers run on, which is itself a Team feature: the server refuses
to start with `--evidence-cadence` set on a Community license rather than quietly writing a paid
artifact every period.

## What the record holds

Every authenticated change is one entry in a SHA-256 hash chain. Each entry commits to:

| Field | What it is |
|-------|------------|
| Actor | Who acted, and beside it `actor_type`: how they authenticated, a session, a token, an AI agent's token, or the command line. |
| On behalf of | For a token bound to an account, the account whose authority it used, so an agent's change is attributable to both the token and the operator behind it. |
| Method and path | The operation performed. |
| Content digest | A hash of the change payload with secret fields redacted, so the record proves what a change contained, not only that a call was made, without exposing the secret. |
| Time, sequence, link | When it happened and its tamper-evident position in the chain. |
| Install | Which install wrote the entry, so a signed record cannot be presented as another install's history. Entries written before this existed carry no install and are unaffected. So does an entry written by a process that could not load this install's key, which says so when it writes it. |

The change register (`switchtender audit report --from --to`) renders these per change with the
run's actor, the approval decision recorded over it, the risk grade, and the outcome. The run dossier
(`switchtender audit run <id>`) is the per-change deep view: spec, approvals, per-host results, and
the chain receipts and anchors behind them.

## SOC 2 CC8.1 (change management)

CC8.1 asks that changes are authorized, tested, and tracked before they reach production.

| The control expects | Where SwitchTender shows it |
|---------------------|-----------------------------|
| Changes are authorized before they take effect | The approval decision on each register row, recorded in the chain; an empty approval policy holds every run for a person, every run an agent token asks for is held for a person by default unless a rule with `effect: exempt` covers it, as [agent runs are held by default](policy.md#agent-runs-are-held-by-default) describes, and approve is admin-only so an operator or agent cannot release its own change. |
| Change activity is tracked and attributable | The actor on every entry, with `actor_type` saying whether a person, an agent, or the system acted and `on_behalf_of` naming whose authority it used, all committed by the entry hash; the change register lists every change in the period. |
| The rules in force are known for every change | Every run records the approval rule set that was in force when it was submitted: a digest over the set, how many rules it covered, and how each read. That is what lets a review tell "no rule applied to this change" from "there were no rules", so a gate deleted or loosened shortly before a change is visible afterward rather than leaving the same trace as a change nothing gated. It appears in the run's dossier and in the signed receipt, so a relying party reads it offline. |
| The change record is complete and unaltered | The hash chain: a change that cannot be recorded is refused rather than made, and altering or deleting an entry breaks verification, provable offline from a signed bundle with the open `loomseal` verifier. |
| A dry run or test preceded the change | A run's dossier records whether it ran in the tool's no-change mode; drift is shown from a dry run before the fix is built. |
| Segregation between requester and approver | Approve and reject are admin-only, and the dispatcher refuses an agent's approval even past the route, so an operator or agent can never release its own change. For an agent's change the evidence records the agent, the account it is bound to, who provisioned it, who approved it, and how separation of duties was evaluated, with the bound account counting as the requester. For admins, set `require_distinct_approver` on the approval rule and the server refuses a decision made by the account that asked for the change. The rule compares accounts, and an admin can act as another account by minting a token for it or resetting its password. Each of those is recorded in the audit trail under the admin who made it, so a review sees an admin who requested through another account and approved as themselves. The requirement is copied onto each run the rule holds, so editing or deleting the rule afterward cannot weaken a decision already pending, and the run's dossier records that it applied. |

## ISO/IEC 27001:2022 A.8.32 (change management)

A.8.32 asks that changes to information processing facilities are controlled through a formal process.

| The control expects | Where SwitchTender shows it |
|---------------------|-----------------------------|
| Changes follow a defined, enforced procedure | Policy-as-code gates changes on tool, command, or target; a gated change holds automatically. |
| Changes are documented | The change register for the period and the per-change dossier, both self-contained and re-verifiable. |
| Changes are approved by an appropriate authority | The chain-recorded approve or reject decision, with the approver's identity, on each change. An approver can record why, and a rule can require it (`require_reason`). The reason is masked for known secrets, stored as audit evidence beside the decision, and committed to the chain as a hiding commitment that the dossier and the receipt open offline. It is subject to your retention policy and can be redacted as a recorded privacy action. |
| Changes can be traced and, where needed, reversed | Each run records what fired it and what it was a rerun or drift-fix of; the register and dossier trace the lineage. |
| The change log is protected from tampering | The hash chain, its offline verification, and an RFC 3161 anchor that bounds how much history could vanish unnoticed. `switchtender verify` reads the anchor's timestamp token and refuses a receipt whose token commits to a different link, so the anchor is the authority's statement rather than another of ours. Which authorities to believe is the relying party's decision: the token travels with the receipt for their own tooling to check against their own trust store. |

## HIPAA 45 CFR 164.312(b) (audit controls)

164.312(b) requires mechanisms that record and examine activity in systems that handle electronic
protected health information.

| The control expects | Where SwitchTender shows it |
|---------------------|-----------------------------|
| Activity in the system is recorded | Every authenticated mutation is an entry in the chain, over the API and the command line alike. |
| The record cannot be silently altered | The SHA-256 chain and its offline verification; a change that cannot be recorded is refused. |
| The record can be examined | The change register and per-change dossier render as self-contained HTML a reviewer reads without tooling. |
| The record is retained and its integrity demonstrable over a period | Scheduled evidence packs write a register per period to an archive, and an anchor fixes the chain in time so a lost tail is detectable. |
| Access to the audit trail is itself controlled | Reading the trail is an admin-role operation. A run's evidence and its signed receipt are readable by an admin and by the actor who launched that run, and by no one else. |

## The boundary, stated plainly

The chain proves the record was not altered, and the content digest on each entry commits what the
change contained. An approval additionally commits the digest of the exact spec it released, so the
record ties the decision to the content decided on.
It does not prove that every change to your infrastructure went through SwitchTender: a person or a
process holding its own SSH key can change a host behind the controller, and no audit system records
what it never saw. For an AI agent the gap closes, because an agent that holds only a SwitchTender
token has no path around the gate. State this boundary to an assessor rather than implying the record
is exhaustive; it is the honest and defensible position. The same statement is in
[Concepts](concepts.md#provable-audit).

## Producing the evidence

- One change, in depth: `switchtender audit run <id>`, or the Evidence button on a run.
- A period's change register: `switchtender audit report --from 2026-07-01 --to 2026-08-01`.
- A signed, offline-verifiable bundle of the whole chain: `switchtender audit bundle`.
- On a cadence, unattended: `--evidence-dir` with `--evidence-cadence`, so the sample a review asks
  for already exists.

A redacted example the reader can hold is in [the sample evidence pack](sample-evidence-pack.md).
