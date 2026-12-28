# Releasing the kit

## Purpose

A release of the kit is a tag `v<major>.<minor>.<patch>`. The [release workflow](../.github/workflows/release.yml) builds from that tag the archive a NAS installs, signs its checksums, and attaches three files to the release on GitHub:

| File | Holds |
|---|---|
| `unas-pro-kit-<version>.tar.gz` | what `deploy.sh` copies to a NAS: scripts, units, nginx rules, the service binary, the binary of the Secrets API and the interface override, `VERSION`, and `ui/MANIFEST`, the list of these files |
| `SHA256SUMS` | the SHA-256 of the archive |
| `SHA256SUMS.sig` | the Ed25519 signature of `SHA256SUMS` |

The archive leaves out two things, which stay on the NAS: `settings.env`, the settings of one NAS, and the kernel modules, which are built for one kernel from files that are not published here.

The binary of the Secrets API, `ui/unas-secretsd`, is in every release, also for a NAS that has no vault: the vault is installed on request, by `secrets-install.sh`, from that binary.

`ui/MANIFEST` names every file of the archive, one path a line, itself included. A NAS refuses an archive whose manifest is not exactly its files. It is what lets the release after this one remove what it no longer holds: see [What a version leaves behind](installation.md#what-a-version-leaves-behind). The manifest is under `ui/` because the releases up to v0.3.2 refuse an archive with a file at its root they do not know.

A NAS can go back from a release to the one before it ([Go back to the release before](installation.md#go-back-to-the-release-before)). When a release writes something the release before cannot read, say so in its notes.

The CSI driver has its own releases, on the tags `csi-driver-v*`.

## Usage

### Once: the signing key

The private key lives only in a secret of the repository. The public key is in the repository, at `platform/nas/release-key.pub`: it is what verifies a release.

```bash
# In a directory outside the repository.
openssl genpkey -algorithm ed25519 -out release-key.pem
openssl pkey -in release-key.pem -pubout -out /path/to/unas-pro-kit/platform/nas/release-key.pub
gh secret set RELEASE_SIGNING_KEY --repo tommy31/unas-pro-kit < release-key.pem
```

Commit `platform/nas/release-key.pub`. Keep `release-key.pem` offline, or delete it: whoever holds it can sign a release. To change the key, repeat the three commands; the releases signed with the old key no longer verify with the new public key.

Without the secret or without the public key, the workflow stops before it builds anything.

### Each release

```bash
git tag v0.3.0 origin/main
git push origin v0.3.0
```

The workflow creates the release of the tag when there is none, with generated notes, and attaches the files. A release made first with `gh release create` gets the files the same way.

## Parameters

`package.sh` builds the archive from a checkout where the service and the interface override are built (see [installation](installation.md)). The workflow runs it; it also runs by hand, on Linux.

| Argument | Meaning |
|---|---|
| `<version>` | the release, `v1.2.3` or `v1.2.3-rc.1`; it names the archive and is written in `VERSION` |
| `[output directory]` | where the archive and `SHA256SUMS` are written; `out/release` by default |
| `SOURCE_DATE_EPOCH` (environment) | the date given to every file of the archive; the date of the commit by default |

Two runs on the same commit give the same archive.

## Examples

Verify a release before trusting it, on any machine with OpenSSL 3, from a checkout of the repository:

```bash
gh release download v0.3.0 --repo tommy31/unas-pro-kit
openssl pkeyutl -verify -pubin -inkey platform/nas/release-key.pub -rawin -in SHA256SUMS -sigfile SHA256SUMS.sig
sha256sum -c SHA256SUMS
```

Both commands must succeed: the first proves that the checksums come from the holder of the key, the second that the archive is the one they name.

Build the archive by hand and test the packaging:

```bash
docker run --rm -v "$PWD:/repo" -w /repo golang:1.26 ./package.sh v0.3.0
docker run --rm -v "$PWD:/repo:ro" golang:1.26 bash /repo/platform/tests/test-package.sh
```

## What the signature covers

A NAS verifies the signature itself before it installs a release from its Updates page: see [Update the kit](installation.md#update-the-kit). It also refuses sums that name another archive than the one of the release it asked for, so the signed sums of an older release cannot be served in the place of a newer one. After a change of the key, a NAS that still holds the old public key refuses the next releases: `deploy.sh` and `install.sh` bring it the new one.

The signature proves that the archive was built by the workflow of this repository with the key of its secret. It does not protect against someone who can push a tag to the repository, or change its secrets: such a person gets a signed release, which a NAS installs when its owner asks for the update. Protect the tags `v*` with a ruleset, and keep the write access to the repository narrow.
