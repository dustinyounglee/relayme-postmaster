# RelayMe Postmaster

English · [简体中文](README.zh-CN.md) · [Mail routing](docs/mail-routing.md) · [Operations](docs/operations.md) · [Contributing](CONTRIBUTING.md)

**A self-hosted mailbox server for teams behind NAT or on networks that restrict port 25.** Keep messages on your own NAS or server, read them with an IMAP client, and let one public mail server receive mail for several domains.

> **V2 · Development preview.** You can run Postmaster and receive mail from a trusted relay without a RelayMe account. Send via a [custom SMTP relay](docs/smtp-relay.md) or a compatible Gateway (not included). Use test data for now.

## Why separate the mailbox from the mail server on the Internet?

Suppose your team uses two domains and keeps its files on an office NAS. You want to keep mail there too, but the NAS sits behind a router and cannot accept Internet mail on TCP port 25.

Only the public mail exchanger needs to accept those connections. Point both domains’ MX records at that server. It receives mail on behalf of the office and passes it to Postmaster. A branch office can use the same public listener and keep its own mail on a different machine.

```mermaid
flowchart LR
    MX["Public SMTP · port 25"] --> G["RelayMe Gateway"]
    G -->|example.com + example.org| HQ["Office Postmaster"]
    G -->|example.net| B["Branch Postmaster"]
    HQ -->|IMAPS| C["Office mail clients"]
    B -->|IMAPS| D["Branch mail clients"]
```

The Gateway routes by the envelope recipient’s domain. Several domains can share one destination, but each domain has only one destination. For a private network, Postmaster can open a reverse tunnel to the Gateway. No inbound port forwarding is needed for delivery. The tunnel does not provide remote access for mail clients.

## What runs on your server?

- **Mailboxes.** One Go process uses Mox for message storage, indexing and IMAP, and SQLite for account settings and team permissions. You do not need separate Dovecot or MySQL services.
- **Team access.** Give colleagues individual web access to the latest 50 entries in `sales@example.com` and let them download original messages without sharing the mailbox password. Transfer ownership when someone leaves. This is read-only inbox access, not full webmail or delegated sending.
- **Backup and restore.** Stop the service and back up the complete data volume. Archives include messages, credentials and private keys in plaintext. Encrypt them separately and test a restore before upgrading.

## Try it locally

For a **new installation**, run the following from the repository root with Docker Compose on Linux amd64 or arm64. If you already have data, [check your volume settings](docs/operations.md#first-boot-and-administrator-recovery) before running these commands.

```bash
export PM_VOLUME=postmaster-data
docker compose up -d --build
docker compose logs postmaster
docker compose exec -T postmaster /postmaster-v2 setup-code
```

1. Open `https://localhost:12600/` on the Docker host. Verify the self-signed certificate’s SHA-256 fingerprint against the local log before entering credentials.
2. Enter the one-time code. Create an administrator and a test mailbox with different passwords. Keep `PM_VOLUME` consistent across restarts, for example in a local `.env`.
3. Connect an IMAP client to `localhost:993` using TLS, the full mailbox address and the mailbox password. Verify the certificate before trusting it. You should see an empty inbox.

To see a message arrive **without a Gateway**, run the [isolated delivery and retrieval tests](docs/operations.md#local-tests). They use temporary mailboxes, not the one you just created. Without either outbound route, submission returns `451`.

## Connecting to the Internet

**Receiving:** Use a compatible Gateway or bring your own trusted relay that speaks LMTP with implicit TLS over a private network. Do not point an MX record at Postmaster or forward port 25 to its LMTP listener. Keep LMTP and the admin console off the public Internet.

**Sending:** Clients submit authenticated mail on 465 (TLS) or 587 (STARTTLS). Postmaster forwards it to the selected SMTP relay or over HTTPS to an authorized Gateway, never directly to destination MX servers. Receiving a domain does not grant permission to send for it.

**Privacy:** Messages pass through the relay you choose. Local storage does not make that relay blind to message contents. In tunnel mode the Gateway also receives hashes of active recipient addresses; these are not anonymous.

## Roadmap

The next goal is to receive and reply to Internet mail without a RelayMe account. The [standalone HTTPS receiver](docs/ingress-v1.md) is available for local testing with a signed producer. The [Cloudflare Worker and Tunnel example](deploy/cloudflare/README.md) has only been tested locally. Custom outbound SMTP has passed loopback testing. The hosted Gateway would also accept Cloudflare as an input alongside SMTP, reusing its domain routes. **The full Cloudflare path is not available yet.**

[R2 pull preview](deploy/cloudflare/PULL.md): receive through a private bucket without an inbound HTTPS endpoint or tunnel.

[Compare deployment options and read the roadmap](docs/mail-routing.md) · [Configure team access](docs/operations.md#employees-and-shared-inboxes) · [Back up and restore](docs/operations.md#offline-backup-and-restore)

## Contributing and licensing

Client compatibility reports are welcome. Include the client version, operating system and steps to reproduce using synthetic mail. [Open an issue before submitting a patch](CONTRIBUTING.md). Report vulnerabilities [privately](SECURITY.md).

Original code is available under [AGPL-3.0-only](LICENSE), without warranty. Commercial use is permitted. If you modify the program and make it available over a network, see Section 13 for source-sharing requirements. [Commercial licensing](COMMERCIAL.md) · [Third-party notices](THIRD_PARTY_NOTICES.txt) · [Brand policy](TRADEMARK.md)

Copyright © 2026 RelayMe Postmaster contributors.
