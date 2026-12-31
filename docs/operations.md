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
python3 tests/setup.py
python3 tests/smoke.py
```

The Python tests use temporary data and loopback ports. They cover first boot, administrator recovery, LMTP delivery, IMAPS reads, stable UIDs across restarts, SMTP authentication, access revocation and restore. Go tests use a simulated Gateway for registration, signed requests, submission and tunneled delivery. No public mail delivery is involved.

For a persistent native instance, supply `data/tls/fullchain.pem` and `data/tls/privkey.pem` for your hostname. This example uses unprivileged ports:

```bash
export PM_HOSTNAME=mail.example.com PM_DATA=$PWD/data
export PM_IMAPS=127.0.0.1:1993 PM_SMTPS=127.0.0.1:1465 PM_SUBMISSION=127.0.0.1:1587
read -rs -p 'Mailbox password: ' pw; echo
printf '%s\n' "$pw" | bin/postmaster-v2 mailbox-set sales@example.com
unset pw
bin/postmaster-v2 serve
```

The default direct LMTP listener is `127.0.0.1:10024` with implicit TLS. Use the full mailbox address for IMAP and SMTP. Both the envelope sender and the single `From` header must match the authenticated mailbox. Clients save their own Sent copies via IMAP. See [custom outbound SMTP](smtp-relay.md) for independent sending.

## First boot and administrator recovery

For a new Docker installation, keep `PM_VOLUME` consistent across commands and restarts. Save it in a local `.env` if needed. Existing bind mounts should stay unchanged.

```bash
export PM_VOLUME=postmaster-data
docker compose up -d --build
docker compose exec -T postmaster /postmaster-v2 setup-code
```

Open `https://localhost:12600/` on the host or via SSH forwarding. For a new volume, verify the three-month bootstrap certificate against the SHA-256 fingerprint in `docker compose logs postmaster` before entering credentials. Replace it with a trusted certificate. Never publish the console on the Internet.

Enter the one-time code, administrator name (3–64 ASCII letters, digits, dots, hyphens or underscores, starting with a letter or digit), administrator password (12–72 bytes) and, on an empty installation, a first mailbox with a distinct password (8–72 bytes). Mail services start after setup. If interrupted, restart with the same volume and follow the prompts.

The old bearer API has been replaced by sessions. Update scripts before upgrading. `admin.token` is now only a setup secret, not a recovery key. Keep it and `administrator.json` private. Native builds enable the wizard with `PM_ADMIN_ADDR=127.0.0.1:12600`; run `bin/postmaster-v2 setup-code` in another terminal with the same `PM_DATA`. Native management is off by default. Set `PM_ADMIN_ADDR` to an empty string to disable it in Compose.

Reset a forgotten administrator password from a trusted host with the service stopped. This does not reset mailbox passwords. The native equivalent is `bin/postmaster-v2 admin-reset` with the new password on stdin.

```bash
docker compose stop postmaster
read -rs -p 'New admin password: ' pw; echo
printf '%s\n' "$pw" | docker compose run --rm -T postmaster admin-reset
unset pw
docker compose up -d
```

## Employees and shared inboxes

Each volume represents one company. Back up before upgrading. Existing mailboxes start unassigned. The system administrator creates departments and employees, assigns mailboxes, manages sharing and handles departures. That role alone does not grant web access to message contents.

Company administrators manage the company, departments and employees other than company administrators. Department administrators see staff in their own department and its descendants. Both can share only their own mailboxes with visible staff. A department transfer clears shares received by that employee and shares on their mailboxes.

Employees sign in separately on the same HTTPS page. They can see receipt times and sizes for the latest 50 messages in enabled inboxes they own or have been granted, and download `.eml` without marking mail as read. This does not grant IMAP sharing, access to other folders or permission to send. Downloads already started cannot be recalled.

On departure, choose an active successor. The departing employee is disabled, their incoming grants are removed and ownership transfers while messages and other readers remain. Reassignment and departure invalidate old mailbox passwords and client connections. Set fresh passwords for clients. First assignment does not rotate an existing password; reset it if previously shared. Mox rotates credentials before the SQLite ownership transaction. If interrupted, check ownership, retry the transfer and reset affected passwords.

## Management API

All writes require `X-Postmaster: 1`. JSON bodies are limited to 8 KiB. See `org_test` in [the smoke tests](../tests/smoke.py) for examples.

- `GET /api/v2/session` reports `setup`, `first_mailbox` and `authenticated`.
- `POST /api/v2/setup` accepts `token`, `username`, `password` and, for an empty installation, `address` and `mail_password`. `POST /api/v2/login` accepts `username` and `password`. Prefix employee usernames with `@` (automatic in the UI). Both endpoints return 204 and a Secure, HttpOnly, SameSite=Strict cookie on success. Send it with subsequent requests.
- `POST /api/v2/logout` revokes the session. Sessions expire after 30 idle minutes, eight hours total or a restart. Five failures in five minutes per connecting IP trigger rate limiting (429); proxies can cause users to share a limit.
- `GET /api/v2/org` returns the permitted organization view. `POST /api/v2/org` accepts actions `company`, `department`, `employee`, `assign`, `share`, `unshare`, `depart`. `GET /api/v2/inbox?address=...` lists messages; append `&message=ID` to download one.

System administrator only:

| Method and path | Example body | Success |
| --- | --- | --- |
| GET `/api/v2/mailboxes` | — | 200, mailbox list |
| GET `/api/v2/mailboxes/details` | — | 200, usage and aliases |
| GET `/api/v2/mailboxes/audit` | — | 200, latest 100 mailbox events |
| PUT `/api/v2/mailboxes/{address}/alias` | `{"alias":"team@example.com","active":true}` | 204 |
| POST `/api/v2/mailboxes` | `{"address":"sales@example.com","password":"<new password>","quota_bytes":1073741824}` | 201 |
| PATCH `/api/v2/mailboxes/{address}` | `{"enabled":false}` or `{"quota_bytes":0}` | 200 |
| PUT `/api/v2/mailboxes/{address}/password` | `{"password":"<new password>"}` | 204 |

Usage is Mox quota accounting, not filesystem usage. A missing measurement is `null`. Same-domain aliases receive only, cannot log in or send, and follow the primary mailbox's enabled state. Set `active:false` to remove an alias; only its original mailbox can reclaim it. One LMTP transaction targeting both names stores one copy. Active aliases appear in Gateway snapshots; update static ingress and Worker allowlists separately.

The root-only log shows the latest 100 mailbox creation, quota, status, password reset and alias events, never passwords or message bodies. Verify pending password resets manually. Organization and login events are outside this log. Back up the stopped volume before the schema v3 migration. Restore that backup to roll back; older binaries cannot open v3.

Zero quota means unlimited. Lowering the quota or disabling a mailbox does not delete mail. Disabling blocks new logins, delivery and submission. Disabling or changing the password closes that mailbox’s IMAP and SMTP sessions, but cannot recall accepted mail. There is no permanent mailbox deletion endpoint.

## System overview (root administrator only)

At login and on refresh, `GET /api/v2/overview` reports the selected routes, live tunnel connection state and free space on the mailbox filesystem. An independent host does not need a Gateway identity. An outbound configuration is not a connectivity test.

The ingress overlay uses a separate status volume mounted read-only by Postmaster. For native installations set `PM_STATUS_DIR` on both services to a dedicated directory accessible to the same service UID. Never share configuration or queue data this way. Ingress atomically replaces `ingress-status.json` every ten seconds. Snapshots older than 45 seconds are marked stale on read, never reported as empty. Without this directory only the local LMTP or tunnel transport is known.

Pending (including in-flight), quarantine counts and the latest 20 jobs describe only the local ingress queue, not R2, hosted Gateway or SMTP. No message addresses, subjects, bodies or credentials are included.

In pull mode, the separate R2 metric counts objects that failed processing or deletion during the latest complete scan of each route. It is not a live bucket count. Totals are hidden if a listing failed, has not completed, or is more than 120 seconds overdue. A failed deletion may already have a local queue entry; do not add the two figures together.

Root administrators can check TLS and authentication for the configured SMTP relay with an empty `POST /api/v2/overview/smtp-test` and `X-Postmaster: 1`. No mail is sent, no arbitrary host is accepted, and a successful check does not verify sender permissions. The check takes at most 15 seconds and has a ten-second cooldown.

The last 20 DATA-stage submission results are held in memory until restart. The trace, time, local SMTP code and reply write failure flag do not describe final delivery. Authentication and envelope-stage rejections are not included. Check the upstream before resending after a lost reply.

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

One process must own `PM_DATA`. SQLite (`postmaster.db`, WAL mode) stores mailbox settings, organization records and employee password hashes. Mox manages mailbox authentication, indexes and messages under `mail/`. The old V2 `mailboxes.json` is imported only on database creation. Do not edit generated `mox.conf` or `domains.conf` or access a running store from another process.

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

Transfer the image archive and `compose.yaml`. On the target, run `docker load -i relayme-amd64.tar` (adjust the filename for arm64), then `docker compose up -d --no-build --pull never` with the intended volume. Registration, Gateway tunneling and Gateway submission need Gateway connectivity. Independent SMTP needs access to its configured relay.

## Offline backup and restore

**Archives are unencrypted.** They contain mail, credentials, TLS private keys and Gateway identity. Encrypt them separately for storage and transfer. Checksums detect corruption, not authenticity. Restore only trusted archives. Record the software version, environment and deployment configuration separately; external services and upstream queues are not included.

Stop the native service first:

```bash
mkdir -p backups
PM_DATA="$PWD/data" bin/postmaster-v2 backup "$PWD/backups/mail.pmb"
PM_DATA="$PWD/recovered" bin/postmaster-v2 restore "$PWD/backups/mail.pmb"
```

For Compose, confirm the original `PM_VOLUME` before stopping. Both output directories must be writable by UID 1000. The final restore target must not exist.

```bash
docker compose stop postmaster
mkdir -p backups ../postmaster-recovery
docker compose run --rm -T -v "$PWD/backups:/archives" postmaster backup /archives/mail.pmb
docker compose run --rm -T -v "$PWD/backups:/archives:ro" -v "$PWD/../postmaster-recovery:/restore" \
  -e PM_DATA=/restore/data postmaster restore /archives/mail.pmb
```

Use the restored `../postmaster-recovery/data` as the new `PM_VOLUME` and protect it as live data. Retain the old volume for rollback. Use the same version, hostname and ports. Keep the original service offline while verifying logins, messages and attachments. Never run two instances with the same Gateway identity.

Write archives outside the data directory on a trusted filesystem supporting hard links. Existing archives are not overwritten. The volume must not contain symlinks or device files. Locks and interrupted temporary transfers are excluded. Restore verifies the archive in a temporary directory before moving it to the new path.
