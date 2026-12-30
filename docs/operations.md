# RelayMe Postmaster V2 · Operations

[Project overview](../README.md) · [简体中文](operations.zh-CN.md)

Run commands from the repository root in Bash. Use a dedicated test volume. Do not point this preview at a V1 installation or share a live Gateway identity.

## Local tests

Use Go 1.26.1, Python 3 and OpenSSL with `-addext`. The race detector needs a supported platform and C toolchain.

```bash
mkdir -p bin
CGO_ENABLED=0 go build -o bin/postmaster-v2 ./cmd/postmaster
go test -race ./...
go vet ./...
python3 tests/smoke.py
```

The Python tests use temporary data and loopback ports. They cover LMTP delivery, IMAPS reads, stable UIDs across restarts, SMTP authentication, access revocation and restore. Go tests use a simulated Gateway for registration, signed requests, submission and tunneled delivery. No public mail delivery is involved.

For a persistent native instance, supply `data/tls/fullchain.pem` and `data/tls/privkey.pem` for your hostname. This example uses unprivileged ports:

```bash
export PM_HOSTNAME=mail.example.com PM_DATA=$PWD/data
export PM_IMAPS=127.0.0.1:1993 PM_SMTPS=127.0.0.1:1465 PM_SUBMISSION=127.0.0.1:1587
read -rs -p 'Mailbox password: ' pw; echo
printf '%s\n' "$pw" | bin/postmaster-v2 mailbox-set sales@example.com
unset pw
bin/postmaster-v2 serve
```

The default direct LMTP listener is `127.0.0.1:10024` with implicit TLS. Use the full mailbox address for IMAP and SMTP. Both the envelope sender and the single `From` header must match the authenticated mailbox. Clients save their own Sent copies via IMAP.

## Mailbox administration

Management is disabled by default. First create a mailbox and prepare TLS as described below. Stop the service and run `bin/postmaster-v2 admin-init` with the same `PM_DATA`, then start with `PM_ADMIN_ADDR=127.0.0.1:12600`. For Compose, with `PM_HOSTNAME` set:

```bash
docker compose stop postmaster
docker compose run --rm -T postmaster admin-init
PM_ADMIN_ADDR=:12600 docker compose up -d postmaster
```

Connect to HTTPS on port 12600 using a hostname matching the certificate and resolving to loopback. Use SSH forwarding for remote access. Never expose management publicly. Enter the token from `./data/admin.token` in the console. It grants full administrative access. Keep it out of URLs, logs and source control. To rotate it, stop the service, move the old token to a secure location and repeat initialization.

## Management API

Use `Authorization: Bearer <token>`. JSON request bodies are limited to 8 KiB.

| Method and path | Example body | Success |
| --- | --- | --- |
| GET `/api/v2/mailboxes` | — | 200, mailbox list |
| POST `/api/v2/mailboxes` | `{"address":"sales@example.com","password":"<new password>","quota_bytes":1073741824}` | 201 |
| PATCH `/api/v2/mailboxes/{address}` | `{"enabled":false}` or `{"quota_bytes":0}` | 200 |
| PUT `/api/v2/mailboxes/{address}/password` | `{"password":"<new password>"}` | 204 |

Zero quota means unlimited. Lowering the quota or disabling a mailbox does not delete mail. Disabling blocks new logins, delivery and submission. Disabling or changing the password closes that mailbox’s IMAP and SMTP sessions, but cannot recall accepted mail. There is no permanent mailbox deletion endpoint.

## Manual deployment and Gateway registration

This alternative assumes the default `./data` mount and a stopped service. Give container UID/GID 1000 read/write access to the directory. Supply `tls/fullchain.pem` and `tls/privkey.pem` matching `PM_HOSTNAME`. Restrict private keys to the service user. For Gateway use, add the instance’s `registration.json` and internal certificate and key under `lmtp-tls/` with the same filenames. The certificate SAN must match the LMTP name configured upstream. Configure inbound routes and sender authorization separately on the Gateway.

```bash
export PM_HOSTNAME=mail.example.com
docker compose build
read -rs -p 'Mailbox password: ' pw; echo
printf '%s\n' "$pw" | docker compose run --rm -T postmaster mailbox-set sales@example.com
unset pw
# Optional: register once with a compatible Gateway. For a tunnel, also set PM_MODE=tunnel in .env.
# docker compose run --rm -T postmaster register
docker compose up -d
docker compose logs -f postmaster
```

Registration writes `gateway-identity.json` and removes the one-time registration file. If interrupted, preserve `.pending` and check upstream before retrying. Never commit these files or the data directory. To add a simple ASCII mailbox or reset its password, stop the service before repeating `mailbox-set`, then start it again.

Compose maps host ports 993/465/587 to 1993/1465/1587 on loopback. Port 465 uses implicit TLS; 587 requires STARTTLS. Remote staff need a separate secure access path.

- `PM_MODE=direct` (default): LMTP is not published. For cross-host delivery, explicitly configure `PM_LMTP=:10024` and `PM_GATEWAY_IP` with the single trusted source IP in the Compose service, publish port 10024 only on a private interface and restrict it by firewall. TLS authenticates Postmaster, not the sender. If NAT obscures the source, use a tunnel. If `lmtp-tls/` is absent, the client-facing certificate must pass Gateway validation.
- `PM_MODE=tunnel`: a registered instance opens an outbound WSS connection to `/v1/instances/lmtp-tunnel` and handles TLS LMTP over Yamux streams without a local LMTP listener. Registered instances send heartbeats. Tunnel mode sends SHA-256 hashes of enabled addresses at startup, on address changes and every five minutes. These hashes are not anonymization.

## Storage and delivery guarantees

One process must own `PM_DATA`. SQLite (`postmaster.db`, WAL mode) stores mailbox settings and quotas. Mox manages mailbox authentication, indexes and messages under `mail/`. The old V2 `mailboxes.json` is imported only on database creation. Do not edit generated `mox.conf` or `domains.conf` or access a running store from another process.

Allow space for temporary files as well as stored mail. The limit is 150 MiB per encoded message. An HTTP 202 from the Gateway confirms acceptance, not final delivery. For trusted LMTP ENVIDs consisting of `rm1-` plus 64 lowercase hexadecimal characters, receipts commit with message metadata per account and are retained at least 30 days. Keep upstream retries within that window and use new IDs for intentional resends. Ordinary LMTP does not guarantee exactly-once delivery; `Message-ID` is not a deduplication key.

[IMAP adaptation notes](../internal/moximap/README.md) describe the Mox changes. `tests/faults.sh` uses Docker, a dedicated 400 MiB tmpfs and a test image with Python 3 and OpenSSL to exercise forced termination, disk exhaustion and message size limits. This does not simulate hardware power loss.

## Offline image transfer

Build on a connected machine for the target CPU (`amd64` or `arm64`).

```bash
mkdir -p bin
arch=amd64
docker build --platform linux/$arch -t relayme-postmaster-v2:dev .
docker save -o bin/relayme-$arch.tar relayme-postmaster-v2:dev
```

Transfer the image archive and `compose.yaml`. On the target, run `docker load -i relayme-amd64.tar` (adjust the filename for arm64), then `docker compose up -d --no-build --pull never` with the intended volume. Registration, tunneling and outbound submission still require connectivity to the Gateway.

## Offline backup and restore

**Archives are unencrypted.** They contain mail, credentials, TLS private keys and Gateway identity. Encrypt them separately for storage and transfer. Checksums detect corruption, not authenticity. Restore only trusted archives. Record the software version, environment and deployment configuration separately; external services and upstream queues are not included.

Stop the native service first:

```bash
mkdir -p backups
PM_DATA="$PWD/data" bin/postmaster-v2 backup "$PWD/backups/mail.pmb"
PM_DATA="$PWD/recovered" bin/postmaster-v2 restore "$PWD/backups/mail.pmb"
```

For Compose, verify the original `./data` mount before stopping. Both output directories must be writable by UID 1000. The final restore target must not exist.

```bash
docker compose stop postmaster
mkdir -p backups ../postmaster-recovery
docker compose run --rm -T -v "$PWD/backups:/archives" postmaster backup /archives/mail.pmb
docker compose run --rm -T -v "$PWD/backups:/archives:ro" -v "$PWD/../postmaster-recovery:/restore" \
  -e PM_DATA=/restore/data postmaster restore /archives/mail.pmb
```

Use the restored `../postmaster-recovery/data` as the new host directory mounted at `/data` in Compose and protect it as live data. Retain the old volume for rollback. Use the same version, hostname and ports. Keep the original service offline while verifying logins, messages and attachments. Never run two instances with the same Gateway identity.

Write archives outside the data directory on a trusted filesystem supporting hard links. Existing archives are not overwritten. The volume must not contain symlinks or device files. Locks and interrupted temporary transfers are excluded. Restore verifies the archive in a temporary directory before moving it to the new path.
