# Installation

Builds the kit on a workstation, copies it to a UNAS Pro and installs it, with [iSCSI](../features/iscsi/README.md). [S3](../features/s3/README.md), [Kubernetes volumes](../features/kubernetes/README.md) and the [secrets vault](../features/secrets/README.md) are added afterwards, from their own guide. What ends up on the NAS is listed in the [README](../README.md#what-it-deploys-on-the-nas).

## Compatibility

A UNAS Pro with one btrfs storage pool, on these versions. Anything else is not supported.

| UniFi OS | UniFi Drive | Kernel |
|---|---|---|
| 6.0.20 | 4.6.4, 4.7.13 | `5.10.216-alpine-unas` |
| 6.1.12 | 4.7.13 | `5.10.216-alpine-unas` |
| 6.2.6 | 4.7.13, 4.7.16 | `6.12.100-alpine-unas` |
| 6.2.7 | 4.7.16 | `6.12.100-alpine-unas` |

## Requirements

- SSH enabled in UniFi OS (Control Plane > Console), with a key installed for `root`.
- A workstation with Docker able to run `linux/arm64` containers, plus `bash`, `ssh` and `tar`. On x86 the build runs emulated and is slow.
- Internet access from the NAS to the Debian mirrors, for one package.

## Install

Steps 1 to 5 only read the NAS. Step 6 copies files to it and starts nothing. Steps 7 to 9 install and start.

**1. Workstation: get the code and name the NAS.** Every later command uses `$NAS`.

```bash
git clone https://github.com/tommy31/unas-pro-kit.git && cd unas-pro-kit
export NAS=root@192.168.1.106
```

**2. Workstation: copy the kernel headers and configuration from the NAS.** The last command must answer a kernel of the table above: `5.10.216-alpine-unas` or `6.12.100-alpine-unas`.

```bash
mkdir -p from-unas
ssh "$NAS" 'cat /sys/kernel/kheaders.tar.xz' > from-unas/kheaders.tar.xz
ssh "$NAS" 'cat /proc/config.gz' > from-unas/config.gz
ssh "$NAS" 'uname -r'
```

**3. Workstation: build the kernel modules.** The script reads the kernel release in the headers copied at step 2 and downloads the sources of that kernel. The modules are written to `out/modules/<kernel release>/`.

```bash
docker run --rm --platform linux/arm64 -v "$PWD/from-unas:/in:ro" -v "$PWD/out:/out" -v unas-iscsi-work:/work -v "$PWD/features/iscsi/modules/build.sh:/build.sh:ro" debian:trixie bash /build.sh
```

**4. Workstation: build the service and the interface override.** Both are written to `out/ui/`. The build of the service downloads its Go modules, whose versions and checksums are fixed in `platform/server/go.mod` and `go.sum`.

```bash
mkdir -p out/ui && docker run --rm -v "$PWD/platform/server:/src:ro" -v "$PWD/out/ui:/out" -e VERSION="$(git describe --tags --always --dirty)" golang:1 sh -c 'cp -r /src /tmp/s && cd /tmp/s && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w -X main.version=$VERSION" -o /out/unas-kitd ./cmd/unas-kitd'
docker run --rm -v "$PWD:/repo" node:22-alpine node /repo/platform/ui/build.js
```

**5. Workstation: write the settings.** The first command answers a line such as `/volume/11111111-2222-3333-4444-555555555555`: its last part is the pool identifier. Set `POOL_UUID` to it in `platform/nas/settings.env`.

```bash
ssh "$NAS" "findmnt -rn -t btrfs -o TARGET | grep '^/volume/'"
cp platform/nas/settings.env.example platform/nas/settings.env
```

**6. Workstation: copy the files to the NAS.** It can be run again at any time, also while the service runs. Further arguments are passed to `ssh`, for example `-i ~/.ssh/unas`.

```bash
./deploy.sh "$NAS"
```

**7. NAS: load the kernel modules, then install the LIO command-line package.** The package starts its service at once, and that start fails, with a `dpkg` error, while the modules are not loaded.

```bash
ssh "$NAS" 'bash /persistent/unas-kit/load-modules.sh && apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends targetcli-fb'
```

**8. NAS: create the LUN storage, once.** It creates the subvolume `@iscsi` and does not touch the one Drive uses.

```bash
ssh "$NAS" 'bash /persistent/unas-kit/create-lun-storage.sh'
```

**9. NAS: install and start.** The script checks its preconditions before it changes anything.

```bash
ssh "$NAS" 'bash /persistent/unas-kit/install.sh'
```

**10. Check.** Expected: six times `active`, then `/volume/<pool identifier>` and `/mnt/iscsi`, then the nginx rules by group: `screens active`, `extension active` with the main script of Drive, `kubernetes off`, `secrets off`. If the `/volume/` line is missing, see [Recovery](#recovery).

```bash
ssh "$NAS" 'systemctl is-active usd unifi-drive unas-iscsi-modules rtslib-fb-targetctl unas-kitd unas-kit-nginx; findmnt -rn -t btrfs -o TARGET; cat /run/unas-kit-nginx.state'
```

Reload Drive in the browser: an iSCSI entry appears in its menu. Then reboot the NAS once and run the check again. After a boot, the iSCSI menu can take about a minute and a half to come back.

## Maintain

### Update the kit

Settings > Updates, in Drive, has a row for unas-pro-kit: the release that runs and, when a newer one is published, a link **Update to** with its version. The service looks for a release every 6 hours.

Nothing is installed without that link: the kit has no automatic update, and the Auto-Update column of its row stays empty. The owner of the NAS decides when a release is installed.

The link asks for a confirmation, which gives the address of the release notes, then the NAS:

1. downloads the release from GitHub, over HTTPS: its archive, `SHA256SUMS` and `SHA256SUMS.sig`;
2. verifies the signature of the sums with `/persistent/unas-kit/release-key.pub`, then the SHA-256 of the archive. A release that is not signed by the key of the releases, that is not newer than the one installed, or that is not the one asked for, is refused and nothing changes;
3. replaces the files of the kit, keeps those it replaces in `/persistent/unas-kit/previous/`, and runs `install.sh`. The iSCSI targets keep serving; the pages of the kit stop answering for a few seconds;
4. runs the [health check](#health-check). When `install.sh` fails, or the kit is broken and was not before, the files of the release before come back and `install.sh` runs again.

The row shows "Updating…", then **Reload**. When the update fails it shows **Retry Update**, whose title gives the reason. The reason is also in the journal:

```bash
ssh "$NAS" 'cat /run/unas-kit-update.state; journalctl -u unas-kit-update -n 30 --no-pager'
```

What it removes is told in [What a version leaves behind](#what-a-version-leaves-behind).

What an update does not do:

- It keeps `settings.env`, the kernel modules and the saved targets as they are. A release that needs new modules is installed by hand: steps 2, 3 and 6.
- It runs `install.sh` only. With S3 or the secrets vault, run `s3-install.sh` or `secrets-install.sh` afterwards when the notes of the release say so. A release brings the binary of the Secrets API to `/persistent/unas-kit/ui/`; the vault keeps running the one `secrets-install.sh` copied, until that script runs again.
- It installs the latest release only, never a pre-release. The only older release it installs is the one before, when its owner asks: see [Go back to the release before](#go-back-to-the-release-before).

The service that answers the pages cannot install anything: it leaves the name of the release in `/run/unas-kitd/update-request`, and `unas-kit-update.service` does the rest, after its own checks.

Which release a NAS runs decides how it gets the next one:

| Release on the NAS | Next release |
|---|---|
| v0.3.0 or older | `deploy.sh` and `install.sh` once more: they bring the key and the units of the update |
| v0.3.1 | `deploy.sh` and `install.sh` once more: its row cuts the link of the update, which cannot be clicked |
| v0.3.2 or newer | the link **Update to** |

### Go back to the release before

When an update replaced a release, the row of unas-pro-kit has a link **Revert Options**. It opens a panel with the release that runs and the release before it, and **Revert Now** goes back to that one.

The way back is an update to an older release, with the same steps: the NAS downloads the release before from GitHub, verifies its signature and the SHA-256 of its archive, replaces the files, runs `install.sh` and the health check, and puts the newer release back when the older one does not install or breaks the kit. The files of `previous/` are not installed: they only name the release.

What limits it:

- One step only. The release is the one the last update replaced, which that update named in `/persistent/unas-kit/previous/VERSION`. After a way back, the row offers the update again, not a second step back.
- The page does not choose the release. Its request names none: `unas-kit-update.service` reads the release before itself, in a file the service of the pages cannot write. Only the role `owner` asks for it.
- Not before v0.3.3, the first release whose archive lists its files, and only to a published release: a build copied with `deploy.sh` is not one the kit goes back to.
- An older release does not get the fixes of the newer one, security fixes included. It may also not read what the newer one wrote: the notes of a release say so when it is the case. The LUNs and their images are not touched.
- It needs GitHub, as an update does.

### What a version leaves behind

A version of the kit says which files it holds, and `install.sh` keeps what it put on the NAS. The next version removes what it no longer has, whether it comes from the Updates page or from `deploy.sh`.

| List, in `/persistent/unas-kit/` | Written by | Holds |
|---|---|---|
| `ui/MANIFEST` | `package.sh` and `deploy.sh` | the files of the kit this version holds |
| `MANIFEST.installed` | `install.sh` | the files of the kit at the last install |
| `installed-units.platform`, `installed-units.s3`, `installed-units.secrets` | `install.sh`, `s3-install.sh`, `secrets-install.sh` | the systemd units each of them installed |

`install.sh` removes the files of `MANIFEST.installed` that `ui/MANIFEST` no longer names, then stops, disables and removes the units of `installed-units.platform` that it no longer installs. `s3-install.sh` and `secrets-install.sh` do the same for their units. The three uninstall scripts also remove the units an older version installed and that they no longer name.

A list is never trusted for a name. A file must be a script, `VERSION` or `release-key.pub` at the root of the kit, or be under `units/`, `nginx/` or `ui/`; a unit must be named `unas-*` or `mnt-*` and end with `.service`, `.path` or `.mount`. Any other line stops the script before it removes anything, and the error names the line. So the settings, the kernel modules, the saved targets, the state of the service, the credentials of S3 and the units of UniFi OS are never removed this way.

The first `install.sh` of a NAS that has no `MANIFEST.installed` removes nothing and writes the lists. When an update is taken back, the files the new release had removed come back with the others, and the `install.sh` of the release before installs its units again.

The nginx rules need no list: nginx empties their directory each time it starts, and only the rules of the version in place are put back.

### After an update of Drive

The kit depends on two answers of Drive, on the calls of its iSCSI screens, on the table of its System Logs and on its manifest, which names its main script. A new name for that script needs nothing: the nginx rules are applied again when the manifest changes. When an update changes something else, the iSCSI menu or what the kit adds to the screens disappears, or the screens show errors. The targets keep serving. For what the kit adds, the console of the browser names the file concerned: see [Drive interface override](drive-ui.md#how-to-change-it).

`/run/unas-kit-nginx.state` holds one line per group of rules (`screens`, `extension`, `kubernetes`, `secrets`):

| State | Meaning |
|---|---|
| `active` | in place |
| `off` | not asked for: the volume API is not enabled, or the secrets vault is not installed |
| `refused` | `nginx -t` refused it. It was withdrawn alone and kept in `/persistent/unas-kit/rejected/` |
| `failed` | something it needs is missing; the line says what |
| `skipped` | it needs a group that is not in place |

With a group `refused` or `failed`, `unas-kit-nginx.service` is failed: `journalctl -u unas-kit-nginx` gives the answer of nginx. `systemctl restart unas-kit-nginx` applies the rules again.

### Health check

`unas-kitd` checks what an update of UniFi OS or of Drive can break: the LIO modules against the running kernel, LIO loaded, the package `targetcli-fb`, the volume of the LUNs, every saved LUN served with its image, the nginx rules, the versions of UniFi OS and of Drive against those the kit was tried with, and, once a LUN or a host group has changed, that Drive still shows the iSCSI events of its System Logs as the kit writes them.

```bash
ssh "$NAS" '/persistent/unas-kit/ui/unas-kitd -check'
```

It prints one line per check (`ok`, `warning` or `broken`) with what to do, and exits with 1 when something is broken. It works with the service stopped. The same report is at `GET ext/health`, and the "LUN Backup" page of Drive shows an alert per check that is not ok.

Before the targets are restored at a boot, `unas-kitd -check-images` reads the saved targets and exits with 1 when a LUN has no image file. The targets then stay down, because LIO creates a missing image empty and a host would get an empty disk; `journalctl -u rtslib-fb-targetctl` names the images.

`unas-kitd -validate`, with the options of the unit, checks them and exits with 1 when the service would refuse to start. `unas-kitd -version` prints the release of the kit the binary was built from, which the service also writes to its journal when it starts.

Three minutes after each start, the service runs the checks, writes what is not ok in its journal, and sends the push "unas-pro-kit Needs Attention" to the owner. A version of UniFi OS or of Drive that changed since the last start is told once, as a warning.

### Before a firmware update

The LIO modules of the kit are built for one kernel release. `features/iscsi/modules/firmware_check.py` reads the firmware image before the NAS installs it, and tells whether they still load. It runs on the workstation, with `python3` alone, and changes nothing.

1. On the NAS, `/data/unifi-core/config/firmware.yaml` names the update UniFi OS knows of: its `url`, its `sha256_checksum`, the version of Drive it holds. Download the image on the workstation and compare its SHA-256.
2. Run the script. `--config` is the kernel configuration copied from the NAS at step 2; `--release` is the kernel release the modules were built for, `5.10.216-alpine-unas` by default.

```bash
python3 features/iscsi/modules/firmware_check.py UNASPRO-6.1.12.bin --config from-unas/config.gz
```

It prints the firmware, the line of the kernel, whether Ubiquiti now builds LIO itself, the packages the kit leans on, the kernel options that changed, and a verdict.

| Exit status | Meaning | What to do |
|---|---|---|
| 0 | the modules of the kit load on this kernel | update, then follow "After a firmware update" |
| 1 | another kernel release, or a kernel that refuses a module built elsewhere | build the modules for it first: steps 2, 3 and 6 |
| 2 | the image cannot be read | do not conclude: check the file and its SHA-256 |

The script reads the kernel only. It does not tell whether the pages of Drive, its database or the nginx of UniFi OS changed: the health check tells that after the update.

Read in the image of UniFi OS 6.1.12 (`UNASPRO.al324.v6.1.12.8afe4c5.261217.2049`), then seen on a NAS updated from 6.0.20:

- Kernel `5.10.216-alpine-unas`, built again by the same compiler. Two options added, `CONFIG_WQ_WATCHDOG` and `CONFIG_DEBUG_NOTIFIERS`. No `CONFIG_MODVERSIONS`, no `CONFIG_MODULE_SIG`, and LIO still absent: the modules of the kit are needed, and load.
- `unifi-core` 6.1.43, `unifi-drive` 4.6.8, older than the 4.7.13 a NAS on 6.0.20 can run. `nginx`, `postgresql-14` and `python3` keep their versions.
- The update kept Drive 4.7.13: UniFi OS puts back the newer package it keeps in `/persistent/dpkg`.
- Drive 4.6.8 holds the nine iSCSI events of System Logs with the same sentences, and the table `system_events`.

### After a firmware update

Seen on UniFi OS 6.0.20 and on the update to 6.1.12: a firmware update keeps `/etc`, so the units of the kit and the saved targets, and `/persistent`; it removes the packages installed since, so `targetcli-fb`, and no target is restored at the next boot. The LIO modules, the service, S3 and the vault start by themselves. UniFi OS installs its updates by itself, weekly by default: turn that off in its settings to choose when. Run the health check first: it names the steps to redo.

1. Run the `uname -r` of step 2. If the kernel release changed, redo steps 2, 3 and 6: the build follows the kernel of the headers. The old modules refuse to load on another kernel, and the repair below waits for the new ones. Seen on the update from 6.1.12 to 6.2.6, which brings the kernel `6.12.100-alpine-unas`.
2. Redo steps 7 and 9. `install.sh` brings back the saved targets.
3. With S3 or the secrets vault, run `s3-install.sh` or `secrets-install.sh` again: each keeps what it created.

Step 2 is done by the NAS itself when it can be. `install.sh` keeps the packages of the LIO command line in `/persistent/unas-kit/packages`, with their sums, and enables `unas-kit-repair.service`. At each boot that unit does nothing while `targetctl` is there. After a firmware update it waits for the Drive volume, loads the modules, installs the packages kept with `dpkg`, without the network, then runs `install.sh`: the targets come back a few minutes after the reboot.

| What the repair meets | What it does |
|---|---|
| no modules for the running kernel | stops: build them, step 1 above |
| no packages kept, or one that no longer matches its sum | stops, and names the `apt-get` command of step 7 |
| the Drive volume not mounted after five minutes | stops before it installs anything |
| `dpkg` refuses the packages, as after a firmware on another Debian | stops: step 7, with the network |

Its result is in the journal, and it runs by hand the same way:

```bash
journalctl -u unas-kit-repair.service -b --no-pager
bash /persistent/unas-kit/kit-repair.sh
```

A repair that stopped leaves the check `lio-tools` failing: the service sends its push "unas-pro-kit Needs Attention" three minutes after the start. The repair does not run `s3-install.sh` nor `secrets-install.sh`: seen on the update to UniFi OS 6.1.12, S3 and the vault start by themselves. The sums guard against a damaged file, not against someone who can write in `/persistent/unas-kit`, which only root can.

### Recovery

If the Drive volume is not mounted after a reboot, keep the iSCSI stack from starting and reboot. The LUN images and the saved targets stay on disk.

```bash
ssh "$NAS" 'systemctl disable rtslib-fb-targetctl.service unas-kitd.service unas-kit-nginx.service unas-kit-drive-watch.path && reboot'
```

### Uninstall

Disconnect every iSCSI host first, and remove the [S3 server](../features/s3/README.md) and the [secrets vault](../features/secrets/README.md) if they are installed. Then choose what happens to the LUN images:

```bash
ssh "$NAS" 'bash /persistent/unas-kit/uninstall.sh --keep-luns'     # the subvolume @iscsi and its images stay
ssh "$NAS" 'bash /persistent/unas-kit/uninstall.sh --delete-luns'   # every LUN image is lost, with no way back
```

The script checks that no host is connected and that removing the packages removes nothing else, and changes nothing if a check fails. It removes the nginx rules, the service, the targets, the mount, the kernel modules, the units, the packages and `/persistent/unas-kit/`. It does not touch Drive, SMB, NFS or the SSH access.

On a NAS where the files were never copied, send the script over SSH. This form only supports `--keep-luns`:

```bash
ssh "$NAS" 'bash -s -- --keep-luns' < platform/nas/uninstall.sh
```

## Warnings and recommendations

- Back up the data of the NAS before the installation.
- Never run `apt upgrade` on the NAS: it would replace packages that Ubiquiti provides.
- Do not stop `rtslib-fb-targetctl.service` on a NAS in service: it removes every target from the kernel and cuts the connected hosts.
- `uninstall.sh --delete-luns` cannot be undone.
- From the Drive screens, only the UniFi OS role `owner` makes changes (`-write-roles` in `platform/nas/units/unas-kitd.service`).
- Only the role `owner` reads the service from Drive too (`-read-roles`, which defaults to `owner`): the LUNs, the hosts, the snapshots, the dashboard figures and the S3 page. Another user of Drive sees "Unavailable" where the kit adds figures.
- Each change made from Drive is in the journal of the service, with its user, its method and its path, never its content: `journalctl -u unas-kitd | grep 'msg=applied'`. A line of the journal is a level, a message, then named values: `level=INFO msg=applied method=POST path=/api/v2/iscsi/luns user=…`.

## Settings

`platform/nas/settings.env` is read as text and never executed.

| Setting | Role |
|---|---|
| `POOL_UUID` | identifier of the storage pool that holds the LUN images: the name of its directory under `/volume` |
| `S3_SHARE` | S3 only: name of the Drive shared drive whose folder `buckets` holds the buckets |
| `S3_PORT` | S3 only: TCP port of the server, 1024 to 65535; `9000` in the example file |
| `S3_HOSTS` | S3 only: IPv4 addresses and DNS names in lower case the clients use, separated by commas; the certificate is made for them |
| `SECRETS_HOSTS` | secrets vault only: IPv4 addresses and DNS names in lower case the clients of the network use, separated by commas, the address the vault listens on first; empty for the loopback only |
| `SECRETS_PORT` | secrets vault only: TCP port of its HTTPS listener, 1024 to 65535, read only with `SECRETS_HOSTS`; `8200` in the example file |
