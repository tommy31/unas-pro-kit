#!/bin/bash
# Put back the key of the secrets vault and the token of the Secrets API from the backup that the Secrets page
# of Drive uploaded. The Secrets API only leaves the file in its restore directory: this script, run as root by
# unas-secrets-restore.service as soon as the file appears, checks it again and writes the two files.
# Usage: none by hand; to run it again: systemctl start unas-secrets-restore.service
# A key in place is never replaced. A backup that does not open the vault of this pool is undone: its key is
# removed and the former token comes back. The uploaded file is removed whatever happens.
# Requires the vault installed by secrets-install.sh.
set -euo pipefail

SECRETS=/persistent/unas-secrets
BUNDLE=$SECRETS/restore/bundle.json
VAULT=$SECRETS/vault
SEAL_KEY=$VAULT/unseal.key
TOKEN=$SECRETS/secretsd-token
# The token this restore replaces, kept until the vault has opened.
FORMER_TOKEN=$TOKEN.former
BAO=$SECRETS/bin/bao
VAULT_UNIT=unas-bao.service
API_UNIT=unas-secretsd.service
VAULT_USER=unas-bao
API_USER=unas-secrets
export BAO_ADDR=http://127.0.0.1:8200
# Seconds given to the vault to open with the key of the backup.
OPEN_TIMEOUT=60

# Print an informational line.
log() { echo "unas-secrets-restore: $*"; }

# Print an error with its remediation and stop.
fail() { echo "unas-secrets-restore: ERROR: $*" >&2; exit 1; }

# Remove the uploaded file and what was not put in place, whatever the way the script ends.
cleanup() { rm -f -- "$BUNDLE" "$SEAL_KEY.new" "$TOKEN.new"; }

# Check the uploaded file and write its key and its token next to their final places. The file comes from a
# service that does not run as root: it is read without following a link, and nothing of it is trusted.
extract_bundle() {
    python3 -I - "$BUNDLE" "$SEAL_KEY.new" "$TOKEN.new" <<'CHECK'
import base64, json, os, re, stat, sys

bundle, key_path, token_path = sys.argv[1:4]
fd = os.open(bundle, os.O_RDONLY | os.O_NOFOLLOW)
with os.fdopen(fd, "rb") as source:
    info = os.fstat(source.fileno())
    if not stat.S_ISREG(info.st_mode) or info.st_size > 8192:
        sys.exit("not a regular file of at most 8 KiB")
    content = json.loads(source.read())
if not isinstance(content, dict) or content.get("format") != "unas-secrets-backup/1":
    sys.exit("not a backup of the secrets vault")
key = base64.b64decode(str(content.get("unseal_key", "")), validate=True)
token = str(content.get("api_token", ""))
if len(key) != 32:
    sys.exit("the key is not 32 bytes long")
if not re.fullmatch(r"[A-Za-z0-9._-]{20,200}", token):
    sys.exit("the token holds characters a token cannot hold")
for path, data in ((key_path, key), (token_path, token.encode())):
    with os.fdopen(os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "wb") as target:
        target.write(data)
CHECK
}

# Put the key and the token of the backup in place, for the users that read them. The former token is kept aside.
install_files() {
    # Both files were just created by root, in directories only root writes to; -h keeps a link from being followed all the same.
    chown -h "$VAULT_USER:$API_USER" "$SEAL_KEY.new"
    chmod 0440 "$SEAL_KEY.new"
    chown -h "$API_USER:$API_USER" "$TOKEN.new"
    if [ -e "$TOKEN" ]; then
        mv -f "$TOKEN" "$FORMER_TOKEN"
    fi
    mv "$SEAL_KEY.new" "$SEAL_KEY"
    mv "$TOKEN.new" "$TOKEN"
}

# Undo the restore: the key of the backup does not open this vault, so nothing of the backup is kept.
undo() {
    systemctl stop "$VAULT_UNIT" || true
    rm -f -- "$SEAL_KEY" "$TOKEN"
    if [ -e "$FORMER_TOKEN" ]; then
        mv "$FORMER_TOKEN" "$TOKEN"
    fi
}

# Tell whether the vault opens with the key in place and takes requests, within the timeout: its health
# address answers 200 only once it is open and active.
vault_opens() {
    local tries=0
    until curl -sf -o /dev/null --max-time 5 "$BAO_ADDR/v1/sys/health"; do
        tries=$((tries + 1))
        [ "$tries" -lt "$OPEN_TIMEOUT" ] || return 1
        sleep 1
    done
}

# Check the uploaded backup, put its key and its token in place, and start the vault and the Secrets API with them.
main() {
    [ $# -eq 0 ] || fail "usage: secrets-restore.sh (no argument)"
    [ "$(id -u)" -eq 0 ] || fail "must run as root"
    if [ ! -e "$BUNDLE" ] && [ ! -L "$BUNDLE" ]; then
        log "no backup to restore"
        return 0
    fi
    trap cleanup EXIT
    [ -d "$VAULT" ] && [ -x "$BAO" ] || fail "the vault is not installed; run: bash /persistent/unas-kit/secrets-install.sh, then upload the backup again"
    [ ! -e "$SEAL_KEY" ] || fail "the vault has its key ($SEAL_KEY); a restore never replaces it, the uploaded backup was dropped"
    extract_bundle || fail "the uploaded file is not a valid backup; nothing was changed, upload the backup of this vault again"
    install_files
    if ! systemctl restart "$VAULT_UNIT" || ! vault_opens; then
        undo
        fail "the key of the backup does not open the vault of this pool; nothing of it was kept. Upload the backup made from this vault, or read: journalctl -u $VAULT_UNIT -n 30"
    fi
    rm -f -- "$FORMER_TOKEN"
    if ! BAO_TOKEN=$(cat "$TOKEN") "$BAO" token lookup >/dev/null 2>&1; then
        log "WARNING: the vault is open, but it refuses the token of the backup; remove $TOKEN, put init.json back in $SECRETS, then run secrets-install.sh to create a new token"
    fi
    systemctl restart "$API_UNIT" || fail "the vault is open, but the Secrets API did not start; check: systemctl status $API_UNIT"
    log "key and token restored from the backup; the vault is open"
}

main "$@"
