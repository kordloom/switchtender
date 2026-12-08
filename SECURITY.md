# Security Policy

## Reporting a vulnerability

Report suspected vulnerabilities privately to security@switchtender.com. Do not open a public issue
for a security problem.

Include as much as you can:

- A description of the issue and its impact.
- Steps to reproduce, or a proof of concept.
- The affected version, commit, or configuration.

You will get an acknowledgment within two business days, and that window is a commitment made
in the SwitchTender terms, not a goal. Once a fix is ready, a patched release goes out and the
release notes describe it plainly: fixes are not held back to be batched, because a
known-vulnerable install that believes it is current is the worst state a security tool can put
a customer in. The report is credited unless you prefer to stay anonymous.

Severity is judged by what the flaw lets an attacker do in a real deployment: reaching
credentials, bypassing an approval, forging or hiding audit evidence, and crossing tenant
boundaries sit at the top. Hardening suggestions without a concrete bypass are welcome and
handled as ordinary issues.

## Supported versions

Security fixes land on the latest 1.x release. Older versions are not patched.

## Scope

The server, the CLI, the SDK, the Docker Compose build, and the Helm chart are in scope, and so
is the public demo environment. Other people's installs are not: testing against an install you
do not own is not authorized by this policy. Report issues in third-party dependencies upstream,
though a heads-up here is welcome.

## Verifying a release

A release built by this repository's `release.yml` workflow ships a `SHA256SUMS` file signed with
[cosign](https://docs.sigstore.dev) using keyless signing tied to that workflow's GitHub Actions
identity. There is no long-lived key to steal, and the signature is recorded in the public Rekor
transparency log.

**A release built any other way is not signed, and its assets carry no `SHA256SUMS.sigstore.json`,
`SHA256SUMS.sig`, or `SHA256SUMS.pem`.** Check for those files before relying on the commands below:
from v1.107.0 on, their absence means the release was assembled by hand and the signature chain
described here does not apply to it. Verify such a release against the checksums alone, and treat
the checksums as unattested. Every release published from this repository is signed, and from
v1.107.0 on its signature files are attached to it. Releases before v1.101.0 were published from an
earlier repository that is no longer public, and their assets went with it. The binaries, packages,
and manifests attached to v1.101.0 through v1.106.5 and every container image older than 1.107.0
have since been removed, so `switchtender version --verify` on a build older than v1.107.0 cannot
find its manifest. Upgrade to verify. This product's claim is that you can check what it tells you,
so the honest form of that claim includes saying when a check is not available.

Verify the signature over the checksums, then the archive against them. The sigstore bundle
carries the signature, the signing certificate, and the transparency log entry in one file, and
cosign v3 verifies it with no deprecation notice:

    cosign verify-blob SHA256SUMS \
      --bundle SHA256SUMS.sigstore.json \
      --certificate-identity-regexp '^https://github.com/kordloom/switchtender/\.github/workflows/release\.yml@refs/tags/v' \
      --certificate-oidc-issuer https://token.actions.githubusercontent.com

    grep -q '  BINARY_SHA256SUMS$' SHA256SUMS
    shasum -a 256 -c SHA256SUMS --ignore-missing

The identity has to name a release tag, so a signature made by the workflow on a branch does not
pass. The `grep` asserts the signed checksums actually cover `BINARY_SHA256SUMS`, the manifest that
`switchtender version --verify` reads. If it fails, the manifest is outside the signature: the
self-check then establishes nothing beyond TLS to GitHub, and the release should be treated as
incompletely published. When it holds, the checks above establish the manifest too, which matters
because `--verify` fetches it over HTTPS and compares the running executable against it: on its own
that trusts whoever can write the release assets. Checking the signature once, out of band, is what
turns it into a check on the build rather than a check on GitHub.

The install script at https://switchtender.com/install.sh runs this signature check itself when
cosign is on PATH, and says plainly when it is not, so a one-line install on a machine with cosign
gets the same assurance as the commands above.

### With cosign v2

Every release from v1.107.0 on also publishes the detached signature and certificate, which every
cosign v2 release verifies with the flags below.

    cosign verify-blob SHA256SUMS \
      --signature SHA256SUMS.sig \
      --certificate SHA256SUMS.pem \
      --certificate-identity-regexp '^https://github.com/kordloom/switchtender/\.github/workflows/release\.yml@refs/tags/v' \
      --certificate-oidc-issuer https://token.actions.githubusercontent.com

cosign v3 prints two notices that `--signature` and `--certificate` are deprecated in favor of the
bundle, and verifies all the same.

### Without a network

The bundle holds the Rekor entry, so the check needs nothing from the network beyond a copy of the
Sigstore trusted root. cosign v3 keeps that file at
`~/.sigstore/root/tuf-repo-cdn.sigstore.dev/targets/trusted_root.json` on any machine where it has
verified something online. Carry it across with the release assets and name it:

    cosign verify-blob SHA256SUMS \
      --bundle SHA256SUMS.sigstore.json \
      --trusted-root trusted_root.json \
      --certificate-identity-regexp '^https://github.com/kordloom/switchtender/\.github/workflows/release\.yml@refs/tags/v' \
      --certificate-oidc-issuer https://token.actions.githubusercontent.com

### The Linux packages

The `deb`, `rpm`, and `apk` packages are not signed with a package manager key. Their integrity comes
from the signed `SHA256SUMS` above, so verify the checksums first, then install:

    sudo dpkg -i switchtender_1.109.0_linux_amd64.deb
    sudo rpm -i switchtender_1.109.0_linux_amd64.rpm
    apk add --allow-untrusted switchtender_1.109.0_linux_amd64.apk

apk refuses a package with no trusted signature, and `--allow-untrusted` tells it to go ahead, which
is why the checksum comes first.

### The container image

The images on ghcr.io are signed by the same workflow, keylessly, and carry build provenance. Verify
one from outside it:

    cosign verify ghcr.io/kordloom/switchtender:1.109.0 \
      --certificate-identity-regexp '^https://github.com/kordloom/switchtender/\.github/workflows/release\.yml@refs/tags/v' \
      --certificate-oidc-issuer https://token.actions.githubusercontent.com

`switchtender version --verify` does not apply inside the image. The image compiles its binary from
the tagged source rather than copying the release archive's file, so its bytes differ from the
published hashes. The command says so inside an image and names the check above.

It does not apply to the paid build either. The public release does not list the paid binary, so
the command says so and points at the signed `SHA256SUMS` that comes with the paid download links.
Check that signature and the archive with the commands in the delivery email.

## Security posture

- Secrets are encrypted at rest with AES-GCM under an Argon2id-derived key, decrypt only inside the
  executing process, never serialize into API responses, and are masked out of run logs.
- Every run's changes are linked into a tamper-evident SHA-256 hash chain that verifies offline
  without trusting the server.
- Container execution environments run under memory, CPU, process, and network caps, refuse to mount
  sensitive host paths or the container socket, and are off by default.
- govulncheck runs in CI on every change, the fuzz corpus runs on a weekly schedule, and each
  release from v1.107.0 on ships an SPDX software bill of materials.
