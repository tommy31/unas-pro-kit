# Kubernetes volumes

A PersistentVolumeClaim that gives a LUN on the iSCSI of a UNAS Pro. Optional, off by default. Status: alpha. It needs the kit and [iSCSI](../iscsi/README.md) installed first: see [docs/installation.md](../../docs/installation.md).

## What it does

- **Volume API.** `unas-kitd` creates one LUN and one iSCSI target per volume, without a UniFi OS session, for callers that hold a token. A volume appears in Drive like any LUN.
- **CSI driver** `iscsi.csi.unas.lan`. Its controller asks the NAS for the volume and allows one node at a time on it. Its node plugin opens the iSCSI session with the `iscsiadm` of the host, formats a blank disk and mounts it.
- **Snapshots.** A `VolumeSnapshot` takes a snapshot of the LUN on the NAS, where Drive lists it as "(Kubernetes)". A claim with that snapshot as `dataSource` gets a new LUN with its data. Off by default.
- **Helm chart.** Controller, node plugin, `CSIDriver`, a `StorageClass` named `unas-iscsi`, which is never the default class, and with snapshots a `VolumeSnapshotClass` of the same name.

## How to use it

### 1. NAS: enable the volume API

As root on the NAS. Create the token:

```bash
umask 077 && openssl rand -hex 32 > /persistent/unas-kit/csi-token
```

Create `/etc/systemd/system/unas-kitd.service.d/10-csi.conf`. It repeats the command of `unas-kitd.service`, with the pool identifier of the NAS, and adds the last two lines:

```ini
[Service]
ExecStart=
ExecStart=/persistent/unas-kit/ui/unas-kitd \
    -listen 127.0.0.1:16090 \
    -pool-id <pool-uuid> \
    -write-roles owner \
    -lun-dir /mnt/iscsi \
    -helper /persistent/unas-kit/ui/lio_apply.py \
    -throughput-file /persistent/unas-kit/state/throughput.json \
    -csi-listen 127.0.0.1:16091 \
    -csi-token-file /persistent/unas-kit/csi-token
```

Restart the service and apply the nginx rules again: the rule of the volume API is in place while the service has `-csi-listen`. Check that its state is `active` and that a call without the token answers `401`:

```bash
systemctl daemon-reload && systemctl restart unas-kitd unas-kit-nginx
grep kubernetes /run/unas-kit-nginx.state
curl -sk -o /dev/null -w '%{http_code}\n' https://127.0.0.1/unas-iscsi/csi/v1/volumes/pvc-check
```

### 2. Cluster: prepare

Each node needs `iscsid` and `iscsiadm`. The defaults of the chart are those of Talos with the `iscsi-tools` extension.

```bash
# A namespace that accepts privileged pods
kubectl create namespace unas-csi
kubectl label namespace unas-csi pod-security.kubernetes.io/enforce=privileged

# The token of the NAS and its certificate, which is self-signed for the name unifi.local
openssl s_client -connect 192.168.1.106:443 -servername unifi.local </dev/null 2>/dev/null | openssl x509 -outform PEM > ca.crt
kubectl -n unas-csi create secret generic unas-csi --from-file=token=./token --from-file=ca.crt=./ca.crt

# The image of the driver: published by a release tag (step 3), or built by hand and pushed to a registry the cluster can read
docker build --platform linux/amd64 --build-arg VERSION=0.2.0 -t ghcr.io/tommy31/unas-csi-driver-iscsi:0.2.0 features/kubernetes/driver/
```

### 3. Cluster: install the chart

A tag `csi-driver-v<version>` on a commit of `main`, with the version of `chart/Chart.yaml`, publishes the image `ghcr.io/tommy31/unas-csi-driver-iscsi:<version>` and the chart `oci://ghcr.io/tommy31/charts/unas-csi-driver-iscsi:<version>`. Install the published chart:

```bash
helm upgrade --install unas-csi-driver-iscsi oci://ghcr.io/tommy31/charts/unas-csi-driver-iscsi --version 0.2.0 \
  --namespace unas-csi \
  --set nas.url=https://192.168.1.106/unas-iscsi/csi/v1 \
  --set nas.existingSecret=unas-csi \
  --set storageClass.portal=192.168.1.106:3260
```

Or install the chart of the repository, with the image built by hand in step 2:

```bash
helm upgrade --install unas-csi-driver-iscsi features/kubernetes/chart \
  --namespace unas-csi \
  --set nas.url=https://192.168.1.106/unas-iscsi/csi/v1 \
  --set nas.existingSecret=unas-csi \
  --set storageClass.portal=192.168.1.106:3260
```

These three values have no default. Every value is described in [`chart/values.yaml`](chart/values.yaml); the ones most often changed:

| Value | Default | Role |
|---|---|---|
| `image.repository`, `image.tag` | `ghcr.io/tommy31/unas-csi-driver-iscsi`, appVersion of the chart | image of the driver |
| `nas.tlsServerName` | `unifi.local` | name expected in the certificate of the NAS |
| `node.iscsiadmPath` | `/usr/local/sbin/iscsiadm` | `iscsiadm` of the host |
| `node.tolerations` | `[]` | empty: the plugin does not run on the control-plane nodes |
| `storageClass.reclaimPolicy` | `Retain` | `Delete` erases the LUN with its claim |
| `storageClass.provisioning` | `thin` | `thin`: sparse file; `thick`: allocated file |
| `storageClass.fsType` | `ext4` | `ext4` or `xfs` |
| `snapshots.enabled` | `false` | `true` adds the snapshotter and the `VolumeSnapshotClass` |
| `snapshots.class.deletionPolicy` | `Delete` | `Retain` keeps the snapshot on the NAS when its `VolumeSnapshot` is deleted |

### 4. Claim a volume

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: data
spec:
  accessModes: ["ReadWriteOnce"]
  storageClassName: unas-iscsi
  resources:
    requests:
      storage: 10Gi
```

### 5. Snapshot a volume

The cluster must already have the `snapshot.storage.k8s.io/v1` CRDs and a `snapshot-controller`: the chart installs neither. Install or upgrade the chart with `--set snapshots.enabled=true`, and keep `sidecars.snapshotter.image` at the release of that controller. The NAS needs the kit at a version that has the snapshot routes of the [reference](#reference).

```yaml
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: data-before-upgrade
spec:
  volumeSnapshotClassName: unas-iscsi
  source:
    persistentVolumeClaimName: data
```

A new volume with the data of that snapshot, of the same size:

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: data-restored
spec:
  accessModes: ["ReadWriteOnce"]
  storageClassName: unas-iscsi
  resources:
    requests:
      storage: 10Gi
  dataSource:
    apiGroup: snapshot.storage.k8s.io
    kind: VolumeSnapshot
    name: data-before-upgrade
```

A snapshot the NAS took by itself, by hand in Drive, by a schedule or before a stop, becomes the source of a claim through a `VolumeSnapshotContent` written by hand. Its handle is `<volume>@<snapshot identifier>`, the identifier being the one `ext/luns/{id}/snapshots` lists. Kubernetes never deletes such a snapshot: keep `deletionPolicy: Retain`.

```yaml
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshotContent
metadata:
  name: data-nightly
spec:
  driver: iscsi.csi.unas.lan
  deletionPolicy: Retain
  source:
    snapshotHandle: pvc-0a1b2c3d-1111-2222-3333-444455556666@20261224T020000Z-auto
  volumeSnapshotRef:
    namespace: default
    name: data-nightly
---
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: data-nightly
  namespace: default
spec:
  source:
    volumeSnapshotContentName: data-nightly
```

### Name the LUN of a claim

A LUN is named after its volume, `pvc-<uid>`. A claim can ask for another name with the annotation `iscsi.csi.unas.lan/lun-name`: the LUN is then `pvc-` followed by that name.

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: sonarr-config
  annotations:
    iscsi.csi.unas.lan/lun-name: sonarr-config   # LUN pvc-sonarr-config
spec:
  accessModes: ["ReadWriteOnce"]
  storageClassName: unas-iscsi
  resources:
    requests:
      storage: 10Gi
```

| Case | What the claim gets |
|---|---|
| No LUN has that name | a new LUN |
| A LUN has that name and the size asked | that LUN, with its data: this is how a claim takes back a LUN kept by `reclaimPolicy: Retain` |
| A LUN has that name and another size | nothing: the claim waits, its events say why |
| Another PersistentVolume of the cluster points to that LUN | nothing, until that volume is deleted: two volumes on one LUN would write over each other |

- The name is lowercase letters, digits and `-`, 59 characters at most with what follows `pvc-`.
- The annotation is read when the volume is created. Changing it afterwards renames nothing.
- A claim made from a snapshot that names a LUN that exists gets that LUN as it is, not the data of the snapshot. Delete the LUN first.

## Warnings and recommendations

Security:

- Whoever holds the token creates and deletes volumes from the network, without a UniFi OS account. The API only reaches objects named `pvc-…`: it cannot touch what was created in Drive.
- Whoever can create a claim on the `StorageClass` can read and write a LUN named `pvc-…` that no PersistentVolume holds, from any namespace: it only takes its name and its size. Delete the LUNs you do not keep, and give the right to create claims to those you trust with them.
- The targets of the volumes have no CHAP: a host of the network that takes the IQN of an allowed node can attach the volume. Keep iSCSI on a trusted network.
- The node plugin runs privileged, with the root of the host mounted.

Data:

- With `reclaimPolicy: Delete`, deleting a claim erases the image file of the LUN, with no recycle bin. The default is `Retain`.
- The NAS accepts several hosts on one target: only the driver keeps a volume on one node at a time.
- A node that stops abruptly keeps its permission on the NAS until Kubernetes detaches the volume. The pod restarts elsewhere only after that.
- The address of the NAS is written in each PersistentVolume: changing it makes the existing volumes unreachable.

Limits:

- `ReadWriteOnce` and filesystem only. No expansion, and no copy of a volume to another without a snapshot.
- A snapshot holds what the disk held at that instant, as after a power cut: the pod is not told. Flush an application that keeps data in memory first.
- A snapshot stays on the NAS, on the same pool as its volume: it is not a backup. It is refused under the reserve of free space of the NAS, like any snapshot.
- Only Kubernetes deletes a snapshot it took: Drive lists it without "Delete", "Delete All" leaves it, and its volume cannot be deleted, in Drive or by its claim, while it exists. Delete the `VolumeSnapshot` first.
- A volume made from a snapshot has the size of that snapshot, is thin whatever the `StorageClass` says, and keeps the file system identifier of its source. The driver mounts XFS with `nouuid` for that reason.
- A volume cannot be returned to a snapshot in place by Kubernetes: scale its pods to 0, then use "Revert" in Drive.
- A volume carries no topology: keep the pods on the nodes that run the plugin.
- To close the volume API, remove `10-csi.conf` and run the restart of step 1 again: the rule is withdrawn. A firmware update removes that file too: redo step 1 afterwards.
- `uninstall.sh` removes the rule, the token and `10-csi.conf`: redo step 1 after a new installation.
- The certificate `ca.crt` is read when the controller starts: restart its `Deployment` after changing it.
- Next to another iSCSI driver, such as `synology-csi`: the two share the `iscsid` of each node. This driver only opens and closes its own sessions. Its health port (`node.livenessPort`, 29761) must be free on the loopback of each node.

## Reference

Volume API, under `https://<NAS>/unas-iscsi/csi/v1/`, with `Authorization: Bearer <token>`:

| Route | Methods |
|---|---|
| `volumes/{name}` | `GET`; `PUT` with `{"sizeBytes", "thick", "writeCache"}`, safe to repeat, and `"source": {"volume", "snapshot"}` to start with the data of a snapshot of that size; `DELETE`, refused while a host is connected or Kubernetes holds a snapshot of the volume |
| `volumes/{name}/snapshots/{snapshot}` | `PUT` takes the snapshot `snapshot-…` and answers `{"name", "volume", "createdAt", "sizeBytes"}`, safe to repeat; `DELETE` deletes it |
| `volumes/{name}/initiators/{iqn}` | `PUT` allows one more host; `DELETE` stops allowing it and closes its session |

`examples/test-iscsi.yaml` is a static iSCSI volume without the driver, with a pod that writes to it and reads it back. `examples/test-snapshot.yaml` then `examples/test-snapshot-restore.yaml` take a snapshot of a volume of the driver and read it back from a new volume.

Tests, in disposable containers, from the root of the repository:

```bash
docker run --rm -v "$PWD/features/kubernetes/driver:/src:ro" golang:1 sh -c 'cp -r /src /tmp/s && cd /tmp/s && go vet ./... && go test -cover ./...'
docker run --rm -v "$PWD/features/kubernetes:/k:ro" alpine/helm:3.16.4 lint /k/chart --set nas.url=https://192.168.1.106/unas-iscsi/csi/v1 --set nas.existingSecret=unas-csi --set storageClass.portal=192.168.1.106:3260
```
