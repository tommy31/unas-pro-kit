# unas-pro-kit

Adds what a Ubiquiti UNAS Pro lacks, next to UniFi Drive: iSCSI, an S3 server, volumes for Kubernetes, and a secrets vault. No file shipped by Ubiquiti is modified.

Status: experimental. Supported hardware and versions: [Compatibility](docs/installation.md#compatibility).

> **Warning.** This project is not supported by Ubiquiti. It loads out-of-tree kernel modules on a NAS that holds data, and it adds a root service. Ubiquiti's SSH banner states that this kind of modification voids the warranty. Back up your data first.

## What it adds

| Feature | What you get | Installed | Guide |
|---|---|---|---|
| iSCSI | LUNs and Host Groups managed from the iSCSI screens of Drive, with CHAP, scheduled snapshots, backup tasks to a shared drive and figures on the dashboard | always | [features/iscsi](features/iscsi/README.md) |
| S3 | a Drive shared drive served over S3 and HTTPS, and an S3 page in Drive | on request | [features/s3](features/s3/README.md) |
| Kubernetes | one LUN per PersistentVolume, through a CSI driver and its Helm chart | on request | [features/kubernetes](features/kubernetes/README.md) |
| Secrets | a key/value vault (OpenBao) with a Secrets page in Drive, readable from Kubernetes. Prototype | on request | [features/secrets](features/secrets/README.md) |

![The iSCSI screen of UniFi Drive, listing five LUNs served by LIO](docs/images/drive-iscsi-luns.png)

![The page "LUN Backup" in Drive, at /drive/lun-backups: the backup tasks of five LUNs and the side panel of one of them](docs/images/drive-lun-backup-task.png)

![The S3 page in Drive, at /drive/s3: the list of the buckets](docs/images/drive-s3-buckets.png)

![The page of a bucket in Drive: its objects in a table and its connection details](docs/images/drive-s3-bucket-files.png)

![The Secrets page in Drive, at /drive/secrets: the list of the secrets and the side panel of one of them](docs/images/drive-secrets.png)

## How it hooks into UniFi OS

UniFi OS and Drive stay as Ubiquiti ships them. The kit adds its own files beside theirs, in four places.

1. **Kernel.** The UNAS Pro kernel has no iSCSI target. The kit builds the three LIO modules for the exact kernel of the NAS and loads them at boot.
2. **nginx.** The nginx of UniFi OS includes every `shared-runnable-*.conf` of `/data/unifi-core/config/http/`. The kit puts three rules there:
   - one rewrites a single value in an answer of Drive (`"supported":false` becomes `true`), so that the Drive interface shows the iSCSI screens it already ships;
   - one sends the calls of these screens (`/proxy/drive/api/v2/iscsi/`) to the service of the kit instead of the server of Drive, after the UniFi OS session check;
   - one appends the override script of the kit to the main script of Drive when nginx serves it. The script changes what Drive draws, with the components of Drive: CHAP and snapshots in the iSCSI panels, iSCSI figures on the dashboard, the S3 page. See [Drive interface override](docs/drive-ui.md).

   nginx empties this directory each time it starts. A unit puts the rules back, by group: the iSCSI screens, the extension, and the Kubernetes API when it is on. A group that `nginx -t` refuses is withdrawn alone; the others stay. The extension rule is written for the script that the manifest of Drive names, and written again when an update of Drive changes that manifest. `/run/unas-kit-nginx.state` gives the state of each group.
3. **Service.** `unas-kitd` runs as root and listens on the loopback only: it answers what nginx passes on. It drives LIO, takes the snapshots and talks to the S3 server.
4. **Storage.** The LUN images are in a btrfs subvolume of their own, `@iscsi`, beside the one Drive uses and mounted after the storage daemon of Ubiquiti. The S3 objects are plain files in the folder `buckets` of a Drive shared drive.

`uninstall.sh` removes all of it and leaves Drive, SMB and NFS untouched.

## What it deploys on the NAS

| Where | What |
|---|---|
| `/persistent/unas-kit/` | scripts, units, nginx rules, settings, kernel modules, the service binary, the interface override, the public key that verifies a release, the lists of what this version holds and installed, and `state/`, the only directory of the kit the service writes in |
| `/etc/systemd/system/` | twelve units and one drop-in: module loading, mount of `@iscsi`, the service, the nginx rules, a watch on the updates of Drive, a copy of the saved targets, a snapshot of every LUN when the NAS stops, the update of the kit and its watch, the repair after a firmware update |
| `/data/unifi-core/config/http/` | two rules `shared-runnable-iscsi-*.conf`, the rule `shared-runnable-kit-override.conf` and the override script `unas-kit-override.js` it appends |
| storage pool | the subvolume `@iscsi`, mounted on `/mnt/iscsi` |
| `/etc/rtslib-fb-target/` | the saved target configuration |
| packages | `targetcli-fb` and five Python dependencies, from Debian |
| network | port 3260 (iSCSI), open once a Host Group exists |
| with S3 | `unas-s3.service`, a certificate and key pairs, one port (9000 by default) |
| with Kubernetes | a token, one more nginx rule, an API under `/unas-iscsi/csi/v1/` |
| with Secrets | the subvolume `@secrets` of the pool (data of the vault), `/persistent/unas-secrets/` (OpenBao and the key of the vault), five units, two users, one more nginx rule; on request, one HTTPS port (8200 by default) |

## Get started

1. [Install the kit](docs/installation.md): build on a workstation, copy to the NAS, install. iSCSI comes with it.
2. Reload Drive: an iSCSI entry appears in its menu.
3. Optional: add [S3](features/s3/README.md), [Kubernetes volumes](features/kubernetes/README.md) or the [secrets vault](features/secrets/README.md).

## Repository

| Path | Content |
|---|---|
| `platform/` | what every feature needs: installation scripts, units, the rule that appends the interface override |
| `features/<name>/` | one feature: `nas/` is copied to the NAS, `tests/` holds its tests |
| `platform/server/` | `unas-kitd`, in Go: the API the screens of Drive and the override call. The command is in `cmd/unas-kitd`, its packages in `internal/` ([guide](docs/development.md)) |
| `platform/ui/` | the override of the Drive interface: one file per place of a screen of Drive ([guide](docs/drive-ui.md)) |
| `deploy.sh` | copies `platform/nas` and every `features/*/nas` to the NAS |
| `package.sh` | builds the archive of a release from the same files ([guide](docs/release.md)) |
| `docs/` | guides: installation, interface override, development of the service, releases; screenshots |

## Tests

Everything runs in disposable containers, from the root of the repository. The tests of a feature are in its guide.

```bash
# The service
docker run --rm -v "$PWD/platform/server:/src:ro" golang:1 sh -c 'cp -r /src /tmp/s && cd /tmp/s && go vet ./... && go test -cover ./...'

# The interface override, with the real React 18
docker run --rm -v "$PWD/platform/ui:/src:ro" node:22-alpine sh -c 'mkdir /deps && cd /deps && npm install --silent --no-audit --no-fund react@18.3.1 react-test-renderer@18.3.1 jsdom@24.1.3 && NODE_PATH=/deps/node_modules node --test "/src/tests/**/*.test.js"'

# The installation scripts, one suite each
for suite in install deploy uninstall; do
    docker run --rm --privileged -v "$PWD:/repo:ro" debian:trixie bash "/repo/platform/tests/test-$suite.sh"
done

# The nginx rules: against a fake nginx, then in a real one
docker build -q -t unas-nginx-test -f platform/tests/nginx.Dockerfile platform/tests
for suite in nginx-apply nginx-rules; do
    docker run --rm -v "$PWD:/repo:ro" unas-nginx-test bash "/repo/platform/tests/test-$suite.sh"
done
```
