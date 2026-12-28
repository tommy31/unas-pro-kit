# iSCSI

LUNs and Host Groups on a UNAS Pro, managed from the iSCSI screens of UniFi Drive, with CHAP and snapshots. It is installed with the kit: see [docs/installation.md](../../docs/installation.md).

![The iSCSI screen of UniFi Drive, listing five LUNs served by LIO](../../docs/images/drive-iscsi-luns.png)

## What it does

- Makes Drive show the iSCSI screens it already ships, and answers them with LIO, the iSCSI target of Linux.
- Adds to the screens of Drive, with its own components: CHAP in the editor of a Host Group, snapshots in the panel of a LUN, iSCSI figures on the dashboard.
- Writes to the System Logs of Drive (`/drive/syslog`) what changes a LUN or a host group, under the type "iSCSI Activity".

| In Drive | On the NAS |
|---|---|
| Host Group | one iSCSI target, on port 3260 |
| Host Initiator IQN | one host allowed on the target |
| LUN | one image file in `/mnt/iscsi`, exported by the chosen targets |
| Sync `standard` / `disabled` | write cache off / on |
| Thin / Thick | sparse file / allocated file |

Record Size and Compression are ZFS settings: they are ignored.

## How to use it

**LUNs and Host Groups.** In Drive, open iSCSI. Create a Host Group with the IQN of each host, then a LUN mapped to it. Port 3260 opens with the first Host Group.

**CHAP.** Open a Host Group. Open its field "CHAP Authentication", choose "Required", give a user name (1 to 63 characters) and a secret (12 to 32), then save. Every host of the group uses the same credentials. Hosts that are connected stay connected and present them at their next login.

![The editor of a Host Group in Drive, with the field "CHAP Authentication" open](../../docs/images/drive-iscsi-chap.png)

**Identifier.** The panel of a LUN starts with its "ID" and a copy button. A Kubernetes volume names its LUN by this identifier.

**Snapshots.** Open a LUN. Its panel has two more cards, "Snapshots" and "Snapshot List":

- "Take Snapshot" keeps the state of the LUN at that instant. No data is copied: it is immediate and takes no space at first.
- "Restore" creates a new LUN from a snapshot. The original is not touched.
- "Revert" gives the LUN itself the data of a snapshot. The LUN keeps its identifier, its Host Groups, its snapshots and its schedule: a host finds the same disk, and a Kubernetes volume keeps its claim. Unmount the LUN and disconnect it on every host first, or stop the pods of a Kubernetes volume, and reconnect only once the revert is done: the revert is refused while a host is connected. What the LUN held is kept as a new snapshot, so a revert can be undone by another one.
- "Schedule" takes one every hour, day or week, on the clock of the NAS, and keeps the last 1 to 100. A snapshot taken by hand is never deleted by a schedule.
- "Space Used" is what deleting the snapshots of the LUN would free.

![The panel of a LUN in Drive, with the cards "Snapshots" and "Snapshot List" under "Remove LUN"](../../docs/images/drive-iscsi-lun-snapshots.png)

**Backup.** The menu of Drive has one more entry, "LUN Backup", under its own "Backup". Its page lists the backup tasks, as the Backup page of Drive lists its own:

- "Create Backup Task" opens a screen of three columns, laid out as the one of the Backup page of Drive: the name and the type with its schedule (the box "Schedule", then hourly, daily or weekly, on the clock of the NAS), the LUN to copy, and the destination, chosen in a tree of the shared drives and their folders, with the number of copies to keep. "Off-Site Backup" and "Protected Cloud Backup" are pale: a LUN is only copied to this NAS. The tree lists the folders named with letters, digits, ".", "_" or "-", down to 4 levels; a shared drive itself can be the destination.
- A task copies the LUN, as it is when the task runs, to `<folder>/<LUN name>/<date>.img` in the shared drive. The LUN stays in use during the copy.
- Every run adds one dated file to the directory of the LUN. Two tasks that copy the same LUN to the same folder share that directory, and each deletes the oldest copies beyond its own number to keep, whichever task made them: give them different folders.
- Open a task for its state, "Run Now", "Edit", its copies and "Delete Task", which keeps the copies.
- "Delete", on a copy, deletes it from the shared drive after a confirmation. It is refused while a backup or a restore runs.
- "Restore", on a copy, makes a new LUN of it, mapped to no Host Group. The page tells how far the restore is.
- "Restore from Folder" lists the copies of any folder of a shared drive, chosen in the tree, whether a task names it or not: for a copy brought back to the NAS, or kept after its task was deleted. A copy is a file `<folder>/<LUN name>/<date>.img`, as a task writes it.
- A copy holds the LUN alone: its snapshots stay with the LUN they were taken of, and the LUN made of a copy starts with none. A LUN is not put back in place from a copy; for that, revert it to a snapshot.
- To take the copies out of the NAS, add the folder to a backup task of Drive ("Backup" in the menu).

![The page "LUN Backup" in Drive, at /drive/lun-backups: the backup tasks of five LUNs, with the group "Status" on the left](../../docs/images/drive-lun-backups.png)

![The side panel of a backup task: its LUN, destination and schedule, "Run Now" and "Edit", its copies with "Restore", and "Delete Task"](../../docs/images/drive-lun-backup-task.png)

**Dashboard.** The dashboard of Drive shows the hosts connected out of those expected, the iSCSI read and write throughput of the last hour, day or week (`1H`, `1D`, `1W`, as the card "Disk Throughput" of Drive; one point is the mean over 30 seconds, 10 minutes or 1 hour), and the space of the LUNs and of their snapshots.

![The dashboard of Drive: the line "iSCSI Hosts", the card "iSCSI Throughput" with its ranges, the lines "S3" and "iSCSI" of "File Services"](../../docs/images/drive-dashboard-iscsi.png)

![The card "LUNs & Snapshots" of the dashboard, under "Drives & Snapshots"](../../docs/images/drive-dashboard-luns-snapshots.png)

**Something missing after the installation?** `cat /run/unas-kit-nginx.state` on the NAS must say `extension active` (see [After an update of Drive](../../docs/installation.md#after-an-update-of-drive)). In the browser, `console.table(unasProKit.files)` gives the state of each addition (see [Drive interface override](../../docs/drive-ui.md)).

## Warnings and recommendations

Security:

- Without CHAP, a host is recognised by its IQN only, and the portal listens on every network interface. Turn CHAP on and keep iSCSI on a trusted network.
- CHAP is one-way. Its secret is stored in clear on the NAS, readable by root only.
- `unas-kitd` holds `CAP_SYS_ADMIN`: consider it a root service.

Data:

- A snapshot is not a backup. It stays on the same volume as its LUN: it protects from a mistake, not from the loss of the pool or of the NAS.
- A snapshot holds what the disk held at that instant, as after a power cut. Flush an application that keeps data in memory before taking one.
- A revert is refused while a host is connected to a Host Group of the LUN, even for another LUN of that group: a host that still has the LUN mounted would write what it remembers of the old data over the snapshot. The kit disconnects no host and closes no Host Group: keeping the hosts away until the revert is done is yours to do.
- A restored LUN keeps the file system identifier (UUID) of the original. Do not mount both on the same host without changing it.
- Deleting a LUN erases its image file, with no recycle bin. Its snapshots and its snapshot schedule are deleted with it: restore a snapshot as a new LUN first to keep its data.
- Thin LUNs and snapshots share the pool with Drive and can fill it. A snapshot is refused when the free space is lower than the data it shares, but nothing is reserved.
- A reserve of free space guards the volume of the LUNs and the one of the shared drives. Under 15% free, the "LUN Backup" page and the card "Snapshots" of a LUN warn. Under 10% free, snapshots (by hand or scheduled), backups, and restores as a new LUN are refused, and a refused scheduled snapshot shows as "Last Scheduled Snapshot". Nothing is deleted to make room: delete snapshots, copies or files yourself.
- Under 10% free a revert still goes through, because it is how a volume that fills up gets its space back, but it keeps no snapshot of what the LUN held: it cannot be undone. The confirmation says so.
- The reserve stops the copies the kit makes, not the writes of the hosts or of Drive: a thin LUN can still fill the pool.
- `unas-kitd` takes the two thresholds as `-space-warn-percent` (15) and `-space-block-percent` (10); 0 for the second refuses nothing.
- When the NAS stops (shutdown, restart, firmware update), the kit takes a snapshot of every LUN, listed as "Before a Stop of the NAS", and keeps the last three per LUN: a restart or an update that breaks something leaves the data as it was just before. The hosts are not told, so it holds what a power cut would leave, and it is refused under the reserve of free space like any snapshot. A restart of the service alone takes none.
- A snapshot that a Kubernetes cluster took through the [CSI driver](../kubernetes/README.md) is listed as "(Kubernetes)". It can be restored or reverted to in Drive, but only its `VolumeSnapshot` deletes it: "Delete All" leaves it, and its LUN cannot be deleted while it exists.
- At a boot, the targets are not restored when a saved LUN has no image file, for example with the volume not mounted: LIO would create the image empty and a host would get an empty disk. `journalctl -u rtslib-fb-targetctl` names the missing images; see [Recovery](../../docs/installation.md#recovery).
- The kit tells the owner of the NAS, by a push in the UniFi mobile app, when a backup task fails, when a scheduled snapshot is not taken, when the volume of the LUNs goes under 15% then under 10% free (once per threshold crossed, and again after a restart of the service while the volume is still under it), and when the [health check](../../docs/installation.md#health-check) finds something that is not ok after a start ("unas-pro-kit Needs Attention").
- The alarms are in the Alarm Manager page of Drive (`/drive/alarm-manager`), among those of Drive, with the category "iSCSI LUNs (unas-pro-kit)": one per event, created for the owner at the first start. Pause or delete one there to stop its pushes, or change who receives it; a deleted alarm is not created again. Only pushes are sent, not e-mails.
- A reset of the alarms of Drive deletes these five too. To get them back, delete the file `/mnt/iscsi/.snapshots/.alarms-in-drive` and restart `unas-kitd`. That file lists the events whose alarm was created: an event added by a later version of the kit gets its alarm at the next start.
- This uses two internal, undocumented APIs of UniFi OS on the loopback, the Alarm Manager (`127.0.0.1:11010`) and the push relay (`127.0.0.1:11081`), and the push goes through the cloud of Ubiquiti: an update of UniFi OS can break it. A notification that cannot be sent is logged and stops nothing. `-alarm-manager ""` turns the notifications off.
- The System Logs get nine events, the ones Drive already knows how to show: a LUN created, removed or resized, a LUN mapped to a host group or unmapped from it, a host group created, removed, enabled or disabled. The kit reads LIO before and after each change and writes what differs, so a change of the Kubernetes CSI driver is logged too, with "Kubernetes CSI driver" as its author. CHAP, snapshots and backups have no event in Drive: they are not logged there.
- A LUN created with host groups gives one line for the LUN and one per host group. A LUN or a host group that is removed gives one line: its mappings are not listed.
- The lines are rows the kit adds with `psql` to the table `system_events` of the database of Drive, as the role of Drive, which UniFi OS trusts on the loopback. The kit only adds rows: it never changes nor removes one, and the rows stay when the kit is uninstalled. The form of a row was read in Drive 4.7.13 and is internal to Drive: before its first row, `unas-kitd` asks Drive how it shows the nine events, and writes nothing when one of them differs. The [health check](../../docs/installation.md#health-check) then warns, and the LUNs are not affected. A row that cannot be written is told in the journal (`journalctl -u unas-kitd | grep 'System Logs'`) and never stops a change. `-psql ""` writes nothing.
- The label "iSCSI Activity" and its filter come from an nginx rule, `shared-runnable-iscsi-logs.conf`, that rewrites what Drive tells its page: Drive labels the type "iSCSI" and lists it in no category on a UNAS Pro.
- A backup task copies a LUN, as it is when the task runs, to a folder of a Drive shared drive: `<folder>/<LUN name>/<date>.img`, a raw image that any Linux host mounts, with a `.json` file that describes it. The copy is a full one: it takes the space the LUN uses, and stays on the same pool until Drive, or you, copy the folder elsewhere. The oldest copies beyond those the task keeps are deleted.
- A copy is restored as a new LUN, with a new identifier: a host sees a different disk, and a Kubernetes volume does not follow. An image alone, without its `.json` file, is restored too, with the write cache off. A copy that is a link is refused.
- The service writes in the shared drives as a member of the group of Drive. One copy runs at a time; a copy that is cancelled, or cut by a restart, leaves no file.
- A LUN with snapshots fragments: each block it shares is written elsewhere at its first overwrite.

Limits:

- The name, size, provisioning type and Sync of a LUN are fixed when it is created.
- One btrfs pool. Pool operations in Drive (eject, RAID change) while iSCSI runs are not supported.
- One schedule per LUN. A scheduled snapshot that fails is tried again at the next instant of the schedule only.
- After an update of Drive, the iSCSI menu or what the kit adds to its screens may disappear when the new version is not supported. The targets keep serving.
- The additions need the addition module of nginx and the manifest of Drive, which names its main script. Without one of them they are absent and the iSCSI screens stay.
- The throughput is kept for one week, in `/persistent/unas-kit/state/throughput.json`, written every 10 minutes and when the service stops. A restart loses the points in progress, an hour of the week view at most, and the chart draws one line across the time the service was stopped. A history file the service cannot read is logged and the throughput starts again from nothing.
- Known issue: Drive cuts long Host Group names in the LUN panel.

## Reference

API, under `/proxy/drive/api/v2/iscsi/`. Every call needs the UniFi OS session; a change also needs an allowed role and the CSRF token.

| Route | Methods | Body of a change |
|---|---|---|
| `luns`, `host-groups` | the calls of the Drive screens | |
| `ext/host-groups/{id}/chap` | `GET`, `PATCH` | `{"enabled", "username", "secret"}`; the secret is never sent back |
| `ext/luns/{id}/snapshots` | `GET`, `POST`, `DELETE` (all of them) | |
| `ext/luns/{id}/snapshots/{snapshot}` | `DELETE` | |
| `ext/luns/{id}/snapshots/{snapshot}/restore` | `POST` | `{"name", "hostGroupIds"}` |
| `ext/luns/{id}/snapshots/{snapshot}/revert` | `POST` | none; answers `{"kept"}`, the snapshot of what the LUN held, or `null` on a volume under its reserve |
| `ext/snapshots/before-stop` | `POST` | none; takes the snapshot "Before a Stop of the NAS" of every LUN and answers `{"taken", "failed"}`. `unas-kit-stop-snapshot.service` calls it when the NAS stops |
| `ext/health` | `GET` | `{"state", "checks"}`: what an update of UniFi OS or of Drive broke, one `{id, state, detail, remedy}` per check (see [Health check](../../docs/installation.md#health-check)) |
| `ext/space` | `GET` | `{"luns", "sharedDrives"}`: for each volume `freeBytes`, `totalBytes`, `warnPercent`, `blockPercent` and `state` (`ok`, `low` or `blocked`) |
| `ext/kit/version` | `GET` | `{"installed", "latest", "url", "publishedAt", "checkedAt", "updateAvailable", "error"}`: the release of the kit that runs, and the latest one published. The service asks GitHub for it every 6 hours, with the name of the kit as its only identity; `-releases-url ""` asks nothing and the route answers 501. The Updates page of UniFi OS (`/drive/settings/updates`) shows it in a row "unas-pro-kit" under the row of Drive |
| `ext/kit/update` | `GET`, `POST` | `GET` answers `{"version", "state", "step", "error", "at"}`: how far the update of the kit is, `state` being empty, `running`, `done` or `failed`. `POST {"version": "v1.2.3"}` asks for the update to the latest release published, and is refused for any other release or while an update runs. The service only leaves the request: see [Update the kit](../../docs/installation.md#update-the-kit) |
| `ext/kit/revert` | `POST` | `{"version": "v1.2.3"}` asks to go back to the release before, and is refused when that release is not the one named or while an update runs. `GET ext/kit/update` gives it as `revertTo`, empty when there is none, and tells a way back with `"revert": true`. See [Go back to the release before](../../docs/installation.md#go-back-to-the-release-before) |
| `ext/luns/{id}/snapshot-schedule` | `GET`, `PATCH` | `{"enabled", "frequency", "weekday", "hour", "minute", "keep"}` |
| `ext/luns/{id}/snapshot-usage` | `GET` | |
| `ext/backup-destinations` | `GET` | the Drive shared drives a backup task can copy to |
| `ext/backup-folders?share=&folder=` | `GET` | the folders directly inside a folder of a shared drive (the drive itself when `folder` is empty) that a backup task can copy to |
| `ext/backup-tasks` | `GET`, `POST` | `{"name", "lunId", "share", "folder", "enabled", "frequency", "weekday", "hour", "minute", "keep"}` |
| `ext/backup-tasks/{id}` | `PATCH` (the whole task again), `DELETE` (the copies stay) | as above |
| `ext/backup-tasks/{id}/run`, `ext/backup-tasks/{id}/cancel` | `POST` | none; `run` answers at once, the list tells the progress and the result |
| `ext/backup-copies?share=&folder=` | `GET` | the copies found in a folder of a shared drive, with or without a task |
| `ext/backup-copies/restore` | `POST` | `{"share", "folder", "lun", "copy", "name", "hostGroupIds"}`: a new LUN made of a copy; answers at once, the list of the tasks tells the progress and the result |
| `ext/backup-copies/restore/cancel` | `POST` | none |
| `ext/backup-copies/delete` | `POST` | deletes one copy and what describes it: `{"share", "folder", "lun", "copy"}` |
| `ext/metrics?range=1h\|1d\|1w` | `GET` | `range` chooses the throughput and defaults to `1h` |

Tests, in disposable containers, from the root of the repository:

```bash
# The LIO helper
docker run --rm -v "$PWD/features/iscsi:/iscsi:ro" debian:trixie bash -c 'apt-get update -qq && apt-get install -y -qq --no-install-recommends python3 >/dev/null && cd /tmp && cp /iscsi/nas/ui/lio_apply.py /iscsi/tests/test_lio_apply.py . && python3 -m unittest -q test_lio_apply'

# The reader of firmware images
python3 -m unittest discover -s features/iscsi/tests -p "test_firmware_check.py"

# create-lun-storage.sh, against a real btrfs pool on a loop device
docker run --rm --privileged -v "$PWD:/repo:ro" debian:trixie bash /repo/features/iscsi/tests/test-create-lun-storage.sh
```
