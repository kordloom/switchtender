# Vendor risk review

The answers a security questionnaire asks about SwitchTender and about KordLoom, in the order
reviews usually ask them. Each answer links to the page that carries the detail, and every claim
here is checkable against the source, the signed releases, or your own running install.

## The vendor

KordLoom LLC, a United States company. SwitchTender is source-available under BSL 1.1: read,
modify, self-host, and run it in production for your own organization, free. Each release of the public core
converts to Apache 2.0 two years after it ships. What happens to your install if KordLoom stops is
answered in full on the [continuity page](continuity.md): the install keeps running, the evidence stays verifiable
offline forever, and every release from v1.107.0 on carries its own source tarball inside the signed manifest. The paid module is not published. Its source stays private, the way Semaphore's and Grafana's paid code does, and a paid license keeps working offline until its own expiry whatever happens to KordLoom.

## Where it runs and what data leaves

Self-hosted, one binary, your infrastructure. There is no SaaS control plane, no telemetry, no
usage reporting, no license server, and no update phone-home. Outbound connections happen only
when you configure them, and each is optional:

| Connection | When | Where |
| --- | --- | --- |
| Timestamp anchoring | You run `switchtender audit anchor` | The RFC 3161 timestamp authority you name; the default is freetsa.org |
| Demo anchoring | You run `switchtender demo`. This one is on by default | freetsa.org, which is sent hashes of the seeded chain's head and none of its entries. When it does not answer, timestamp.digicert.com and then timestamp.sectigo.com are sent the same hashes. `--anchor-tsa` names one other RFC 3161 authority to ask instead, and `--anchor-tsa ""` skips it |
| Witness countersignatures | You enroll the install with `switchtender witness enroll` | The [hosted witness](witness.md) at witness.switchtender.com, or a push witness you run yourself with this binary. It receives the producer public key, the install id, and the license file at enrollment, then each span beat's number, time, position, entry hash, tree root, and consistency proof. No run content, host names, credentials, or personal data |
| Advisory AI | You configure a provider | Your provider, including local Ollama; read-only, executes nothing |
| Project sync | You add a git project | Your repository host |
| Notifications and webhooks | You configure them | Your endpoints |
| Terraform and OpenTofu modules | A plan's configuration calls registry or remote modules | The module sources the configuration names, from where the plan runs. The approval gate's download carries no credential and none of the server's environment but `PATH`, the proxy variables, `SSL_CERT_FILE`, and `SSL_CERT_DIR`, and runs for no plan an agent asked for. A run downloading at execution carries the run's own credentials |

The tools SwitchTender starts are held to the same promise. Terraform checks for a newer version of
itself against HashiCorp's checkpoint service on every command unless `CHECKPOINT_DISABLE` is set,
so every Terraform and OpenTofu process SwitchTender starts, the module download, the init, and the
plan or apply, runs with `CHECKPOINT_DISABLE=1`. A run whose own environment sets
`CHECKPOINT_DISABLE`, through an env credential, keeps the value it sets.

## Authentication and access

SSO over OIDC, SAML, LDAP, and JWT on Pro and above, with JIT provisioning, and group-to-role
mapping on SAML, LDAP, and JWT. Role-based
access control with per-object grants, organizations, and teams. API access is bearer tokens; an
agent's token can be bound to an account so its actions attribute to both. Details in
[configuration](configuration.md).

## Secrets

Secrets are stored sealed, masked in run logs, and injectable from external managers: Vault
(static and dynamic), AWS Secrets Manager, Google Secret Manager, Azure Key Vault, Conjur,
CyberArk CCP, and 1Password, plus AWS STS and generic command and HTTP connectors. The
[secrets page](secrets.md) covers masking rules and injection boundaries.

## Change control and audit

Every change lands on a tamper-evident hash chain or is refused: an entry that cannot be
recorded blocks the change rather than proceeding unrecorded. Approvals bind the exact content
digest and pinned commit the approver saw, separation of duties is enforced at two layers, AI
agents pass the same gates under their own policy rules, and every run can produce a signed
receipt a relying party verifies offline with the open verifier. The [threat model](threat-model.md)
states the claims and their mechanisms, including what the record cannot prove. The
[compliance mapping](compliance.md) walks SOC 2 CC8.1, change-management ITGCs, and log-integrity
controls row by row, and the [sample evidence pack](sample-evidence-pack.md) shows the artifact
itself.

## Supply chain

Releases are built in CI from a tagged public tree. The checksums manifest is signed with
cosign (keyless, verifiable against the repository identity), artifacts carry SLSA build
provenance verifiable with `gh attestation verify`, archives include SBOMs, and the binary
verifies itself against the signed manifest with `switchtender version --verify`. The paid
build is not on the public release, so it is checked against the signed checksums its download
comes with instead. GitHub Actions
are SHA-pinned. CI runs the full suite on every push, against both database backends and every
supported engine, and the release refuses to publish unless that run and the Kubernetes supertest
are green on the exact commit being released.

## Vulnerability management

`govulncheck` runs in CI on every change, and the Go toolchain floor is raised when a stdlib
CVE lands in the dependency path. Reports go to the address on the [security policy](https://github.com/kordloom/switchtender/security).
There is no auto-update: you choose when to upgrade, and `switchtender version --verify` proves
what you are running afterward.

## Data retention and portability

Your data sits in your SQLite file or Postgres database, covered by your own backups
([backup and restore](backup.md)). Everything exports: runs, hosts, audit bundles, receipts,
evidence registers, CSV from every table in the UI. Exported evidence verifies offline forever,
without this vendor.

## Subprocessors

None in the self-hosted product. If you use the hosted witness, KordLoom operates that single
service on two sub-processors. DigitalOcean hosts the machine it runs on. Cloudflare carries every
connection to it through a Cloudflare Tunnel, terminates TLS, and holds the snapshots of its state,
so Cloudflare's edge logs hold the address your server connects from for Cloudflare's retention
period. The witness itself writes no address and stores no URL, organization, or run content. The
anchor default, freetsa.org, is a third party you can replace with any RFC 3161 authority,
including your own.
