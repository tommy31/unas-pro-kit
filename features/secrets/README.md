# Secrets

A key/value secrets vault on a UNAS Pro, with a page for it in Drive. Optional. It needs the kit installed first: see [docs/installation.md](../../docs/installation.md).

Status: prototype.

![The Secrets page in Drive, at /drive/secrets: the list of the secrets, the group "Vault" with "Download Backup", and the side panel of a secret](../../docs/images/drive-secrets.png)

## What it does

- Runs [OpenBao](https://openbao.org) 2.7.4 on the NAS, as a user of its own. The binary is downloaded from the release page of OpenBao and checked against a SHA-256 written in the install script.
- Keeps the data of the vault in a btrfs subvolume of the storage pool, `@secrets`, next to the one Drive uses: the RAID of the pool protects them.
- Keeps the key that opens the vault on the persistent partition of the NAS, outside the pool. The vault opens by itself at each start, and the disks of the pool alone give no secret.
- Gives that key as a backup file from the Secrets page, and takes the file back from the same page when the key is lost.
- Adds a "Secrets" page to Drive, at `/drive/secrets`: one flat list of secrets, each one a name and a value, with its versions. The page talks to `unas-secretsd`, a service on the loopback: the browser never holds a token of the vault.
- On request, serves the vault over HTTPS on the network, for clients such as the External Secrets Operator of a Kubernetes cluster.

## How to use it

### Install

**1. Workstation: build the Secrets API.** It is written to `out/ui/`, next to the service of the kit. This step and the copy of step 2 are for a kit deployed from the sources. A release holds this binary since v0.3.4: a NAS that runs such a release already has it in `/persistent/unas-kit/ui/`, and only needs the settings of step 2, written in `/persistent/unas-kit/settings.env` on the NAS, then step 3.

```bash
mkdir -p out/ui && docker run --rm -v "$PWD/features/secrets/server:/src:ro" -v "$PWD/out/ui:/out" golang:1 sh -c 'cp -r /src /tmp/s && cd /tmp/s && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o /out/unas-secretsd .'
```

**2. Workstation: settings, then copy.** For the Secrets page alone, leave `SECRETS_HOSTS` empty in `platform/nas/settings.env`: the vault then listens on the loopback only. To serve clients of the network, set it to the addresses and names they will use, the IPv4 address of the NAS first, for example `SECRETS_HOSTS=192.168.1.106,unas.lan`. The certificate is made for them. `SECRETS_PORT` is `8200` in the example file.

```bash
./deploy.sh "$NAS"
```

**3. NAS: install and start.** The script checks its preconditions, downloads OpenBao (about 70 MB, from `github.com`), creates the users `unas-bao` and `unas-secrets`, the subvolume `@secrets`, the key of the vault, the vault and the token of the Secrets API, then starts `unas-bao.service` and `unas-secretsd.service`.

```bash
ssh "$NAS" 'bash /persistent/unas-kit/secrets-install.sh'
```

**4. Workstation: take `init.json` off the NAS.** It holds the recovery key and the root token of the vault; the install script needs it again only when the token of the Secrets API is lost. Keep it in a password manager.

```bash
ssh "$NAS" 'cat /persistent/unas-secrets/init.json' > unas-secrets-init.json
ssh "$NAS" 'rm /persistent/unas-secrets/init.json'
```

**5. Check.** Expected: three times `active`, then `secrets active`.

```bash
ssh "$NAS" 'systemctl is-active mnt-secrets.mount unas-bao unas-secretsd; grep "^secrets" /run/unas-kit-nginx.state'
```

Reload Drive in the browser: the Secrets page lists the secrets and shows the state of the vault.

**6. Browser: download the backup.** On the Secrets page, in the group "Vault", press "Download Backup" and keep `unas-secrets-backup.json` in a password manager. Without the key it holds, the data of the vault cannot be opened: that key exists nowhere else.

### Use the page

Only the UniFi OS role `owner` reads and changes secrets (`-read-roles` in `features/secrets/nas/units/unas-secretsd.service`).

| To | Do |
|---|---|
| create a secret | "Create Secret": a name, which may hold `/` (`k8s/app/token`, 8 segments at most), and a value. An existing name is refused, not overwritten |
| read a value | click a secret, then "Show" on its Value line. The value is drawn in a frame the page of Drive cannot read |
| change a value | "Edit" in the panel of the secret. Each change is a new version |
| delete a secret | "Delete Secret" in its panel: every version is removed |

### Read a secret from Kubernetes

Tested with the External Secrets Operator 3.0.0. The vault must be installed with `SECRETS_HOSTS`. The commands below run on the NAS, with the root token of `init.json`, read without an echo:

```bash
export BAO_ADDR=http://127.0.0.1:8200 PATH=/persistent/unas-secrets/bin:$PATH
read -rs BAO_TOKEN && export BAO_TOKEN
```

**1. Trust the service account tokens of the cluster.** `sa.pub` is the public key that signs them, in PEM: the file `sa.pub` of the control plane, or the key of `kubectl get --raw /openid/v1/jwks` converted to PEM. The issuer is the one of `kubectl get --raw /.well-known/openid-configuration`.

```bash
bao auth enable jwt
bao write auth/jwt/config jwt_validation_pubkeys=@sa.pub bound_issuer=https://api.cluster.local:6443
```

**2. Give the operator a read-only access to one folder of the vault.** Without the last line of the policy, the operator answers `invalid vault credentials`: it reads its own token to check the store.

```bash
bao policy write k8s-read - <<'POLICY'
path "kv/data/k8s/*" { capabilities = ["read"] }
path "kv/metadata/k8s/*" { capabilities = ["read", "list"] }
path "auth/token/lookup-self" { capabilities = ["read"] }
POLICY
bao write auth/jwt/role/external-secrets role_type=jwt user_claim=sub bound_audiences=openbao \
    bound_subject=system:serviceaccount:external-secrets:external-secrets \
    token_policies=k8s-read token_no_default_policy=true token_ttl=10m
```

**3. Cluster: declare the store and a secret.** `caBundle` is the output of `ssh "$NAS" 'base64 -w0 /persistent/unas-secrets/vault/tls.crt'`. The secret `k8s/app/token` is created from the Secrets page.

```yaml
apiVersion: external-secrets.io/v1
kind: SecretStore
metadata:
  name: unas
  namespace: external-secrets
spec:
  provider:
    vault:
      server: https://192.168.1.106:8200
      path: kv
      version: v2
      caBundle: <base64 of tls.crt>
      auth:
        jwt:
          path: jwt
          role: external-secrets
          kubernetesServiceAccountToken:
            serviceAccountRef:
              name: external-secrets
            audiences:
              - openbao
            expirationSeconds: 600
---
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: app-token
  namespace: external-secrets
spec:
  refreshInterval: 1m
  secretStoreRef:
    kind: SecretStore
    name: unas
  target:
    name: app-token
  data:
    - secretKey: token
      remoteRef:
        key: k8s/app/token
        property: value
```

The store must become `Valid` and the secret `SecretSynced`:

```bash
kubectl -n external-secrets get secretstore,externalsecret
```

### Maintain

| To | Do |
|---|---|
| back up the key | Secrets page, group "Vault", "Download Backup". The file `unas-secrets-backup.json` holds the key that opens the vault and the token of the Secrets API. It does not change over time: one download is enough, until the token is replaced |
| back up the secrets | on the NAS, with the root token as above: `bao operator raft snapshot save /persistent/unas-secrets/backup.snap`. Keep the snapshot off the NAS, with the backup file of the key: the snapshot cannot be opened without that key |
| bring the key back after the loss of the persistent partition | install the kit again, run `deploy.sh`, then `secrets-install.sh`: it finds the vault of the pool, creates no key, leaves the vault stopped and says so. Reload Drive: the Secrets page shows "Vault Locked" and a file field. Choose `unas-secrets-backup.json` and press "Restore": the NAS checks the file, puts the key and the token back, and starts the vault, within a minute. A file made from another vault is refused and nothing of it is kept. To follow it: `journalctl -u unas-secrets-restore` |
| bring the key back by hand | write the 32 bytes of the key to `/persistent/unas-secrets/vault/unseal.key` (owner `unas-bao`, group `unas-secrets`, mode 640), put `init.json` back in `/persistent/unas-secrets/`, then run `secrets-install.sh`: it creates a new token for the Secrets API |
| replace the token of the Secrets API | put `init.json` back in `/persistent/unas-secrets/`, remove `secretsd-token` there, run `secrets-install.sh` again, then take `init.json` away again. The old token stays valid until it is revoked with `bao token revoke` |
| change the names, or renew the certificate after ten years | remove `tls.crt` and `tls.key` from `/persistent/unas-secrets/vault/`, run `secrets-install.sh` again, give the new certificate to every client |
| update the Secrets API | update the kit, from its [Updates row](../../docs/installation.md#update-the-kit) or with `deploy.sh`, then run `secrets-install.sh` again: the vault keeps running the binary that script copied until then |
| update OpenBao | change `BAO_VERSION` and `BAO_SHA256` in `features/secrets/nas/secrets-install.sh` to those of the new release (`checksums.txt` of its release page), then run `deploy.sh` and `secrets-install.sh` again |
| recover after a firmware update | run `secrets-install.sh` again: it creates the users and the units again and keeps the vault. Experimental |
| know why the vault does not start | `systemctl status mnt-secrets.mount unas-bao`. The vault needs the Drive volume mounted: it does not start while the pool is absent |
| stop the vault and keep everything | `systemctl disable --now unas-secretsd.service unas-bao.service` |
| uninstall and keep the secrets | `ssh "$NAS" 'bash /persistent/unas-kit/secrets-uninstall.sh --keep-data'`: removes the units, the binaries and the nginx rule. The subvolume and the key stay: a later `secrets-install.sh` finds every secret again |
| uninstall and delete the secrets | `ssh "$NAS" 'bash /persistent/unas-kit/secrets-uninstall.sh --delete-data'`: also deletes the subvolume `@secrets`, the key of the vault, its tokens and the two users. It cannot be undone |

## Warnings and recommendations

Security:

- The key that opens the vault is a file of the NAS: the vault opens without anyone after a reboot. The data are on the disks of the pool and the key on the boot device: a disk taken out of the NAS gives no secret, the whole NAS does. The vault does not protect the secrets from `root` on the NAS.
- `init.json` holds the root token: do not leave it on the NAS.
- The backup file holds the key of the vault and the token of the Secrets API: who has it and the disks of the pool, or a network access to the vault, reads every secret. Every UniFi OS user with a role of `-read-roles` (`owner`) can download it; each download is written to the journal with its user: `journalctl -u unas-secretsd | grep 'applied BACKUP'`.
- For that backup, `unas-secretsd` reads the key of the vault. It cannot write it: a restore is checked and applied by a separate unit that runs as root (`unas-secrets-restore.service`), which never replaces a key in place.
- The backup file goes from the service to the browser, and back through a sandboxed frame: the page of Drive never reads it.
- The token of the Secrets API reads, writes and deletes every secret of the mount `kv`. It is valid ten years and is not renewed.
- Every client the vault trusts with a policy on `kv/*` reads every secret: give Kubernetes a folder of its own, as above.
- With `SECRETS_HOSTS`, the certificate is self-signed: give it to each client instead of turning the verification off.
- A value is shown and typed only in a sandboxed frame served by `unas-secretsd`. Drive reports its errors to Ubiquiti: the page itself never holds a value.
- The journal of `unas-secretsd` names the secret and the user of each change, never a value: `journalctl -u unas-secretsd | grep 'INFO applied'`.

Data:

- The key of the vault is on `/persistent`, a partition of the boot device of the NAS that the RAID of the pool does not protect. If that device fails, only the backup file opens the data.
- The RAID is not a backup: take snapshots of the vault, as above.
- Pool operations in Drive (eject, RAID change) while the vault runs are not supported.
- A deleted secret cannot be brought back from the page.

Limits:

- The page lists the first 500 secrets and says so.
- A secret written by another client with other keys than `value` is listed, and refused for view and edit.
- The vault is a single node: no replication.
- The frame of a value is drawn in the light theme.

## Reference

On the NAS:

| Where | What |
|---|---|
| `/persistent/unas-secrets/bin/` | `bao` and `unas-secretsd` |
| `/persistent/unas-secrets/bao.hcl` | configuration of the vault, written by `secrets-install.sh` |
| storage pool | the subvolume `@secrets`, mounted on `/mnt/secrets`; the data of the vault are in `data/`, reserved to `unas-bao` |
| `/persistent/unas-secrets/vault/` | of `unas-bao`: the key that opens the data (`unseal.key`, also read by `unas-secrets` for the backup), the certificate and its key |
| `/persistent/unas-secrets/restore/` | reserved to `unas-secrets`: where an uploaded backup waits, a few seconds, for `unas-secrets-restore.service` |
| `/persistent/unas-secrets/init.json` | recovery key and root token, until moved away |
| `/persistent/unas-secrets/secretsd-token` | token of the Secrets API, reserved to `unas-secrets` |
| `/etc/systemd/system/` | `mnt-secrets.mount`, `unas-bao.service`, `unas-secretsd.service`, `unas-secrets-restore.path`, `unas-secrets-restore.service` |
| `/persistent/unas-kit/` | `secrets-install.sh`, `secrets-uninstall.sh`, `secrets-restore.sh` (run by `unas-secrets-restore.service`) |
| `/data/unifi-core/config/http/` | `shared-runnable-secrets-api.conf`, put back by `unas-kit-nginx.service` at each start of nginx |
| network | `127.0.0.1:8200` and `127.0.0.1:8201` (vault), `127.0.0.1:16092` (Secrets API); with `SECRETS_HOSTS`, one HTTPS port on the first address |

Settings, in `platform/nas/settings.env`:

| Setting | Role |
|---|---|
| `SECRETS_HOSTS` | IPv4 addresses and DNS names in lower case the clients of the network use, separated by commas, the address the vault listens on first; empty for the loopback only |
| `SECRETS_PORT` | TCP port of the HTTPS listener, 1024 to 65535; read only with `SECRETS_HOSTS` |

Tests, in disposable containers, from the root of the repository:

```bash
# unas-secretsd
docker run --rm -v "$PWD/features/secrets/server:/src:ro" golang:1 sh -c 'cp -r /src /tmp/s && cd /tmp/s && go vet ./... && go test -cover ./...'

# secrets-install.sh, secrets-restore.sh and secrets-uninstall.sh, against the OpenBao release the script names
docker run --rm --privileged --platform linux/arm64 -v "$PWD:/repo:ro" debian:trixie bash /repo/features/secrets/tests/test-secrets.sh
```
