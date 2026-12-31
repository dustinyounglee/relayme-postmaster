# HTTPS mail ingress v1 — draft

The standalone `cmd/ingress` adapter implements the receiver side. A [Cloudflare producer](../deploy/cloudflare/README.md) is available for local testing. It requires no hosted account. A producer accepts responsibility for one envelope recipient, stores a durable job, then hands it off to an adapter. Neither HTTP success nor provider acceptance proves mailbox delivery.

## Request

Use a dedicated HTTPS origin with certificate verification. Send `POST /v1/inbound` without query, redirects, compression or content encoding. The body is `message/rfc822`: the original RFC message bytes, including MIME boundaries, transfer encodings and final CRLF. No SMTP dot framing, JSON, header insertion, reserialization or newline conversion. Reject non-CRLF line endings or missing final CRLF rather than silently changing bytes for LMTP DATA. Body size is 1–157286400 bytes inclusive (150 MiB, including attachments after encoding). Apply the lowest configured limit across the path. This is **not** a provider limit. Check declared sizes early and count streamed bytes independently with a hard cap.

Each header below occurs exactly once with prefix `X-RM-` (e.g. `X-RM-From`). Reject missing, repeated or combined fields. Values are ASCII without whitespace or control characters. No case folding of values after signing.

| Suffix | Wire value |
| --- | --- |
| Key | `[a-z0-9-]{1,64}` selecting one domain-scoped secret |
| Time | Unix seconds, unsigned decimal without leading zeroes |
| Nonce | 16 fresh random bytes as 32 lowercase hex digits per attempt |
| ID | `rm1-` plus 32 random bytes as 64 lowercase hex digits per recipient job |
| From | SMTP reverse path, bare address or literal `<>` for the null sender |
| To | Exactly one bare SMTP envelope recipient, even for Bcc |
| Size | Body byte count, decimal without leading zeroes |
| SHA256 | SHA-256 of the exact body, lowercase hex |
| Signature | HMAC-SHA256 of the signing input, lowercase hex |

V1 addresses use an ASCII dot-atom local part (max 64 bytes) and lowercase DNS domain (A-labels, no trailing dot), max 254 bytes total. Preserve local-part case on the wire. No display names, quoted strings, lists, address literals or SMTPUTF8 envelopes. MIME headers and content can still carry international text. Convert an empty provider reverse path to `<>`, never infer it from `From:`. Never route using `To:`, `Cc:` or `Delivered-To:`.

Join the following lines with one LF, **no final LF**. Substitute the exact header values for the bracketed names, without brackets:

```text
RM-INBOUND-1
POST
/v1/inbound
[Key]
[Time]
[Nonce]
[ID]
[From]
[To]
[Size]
[SHA256]
```

Provision a separate random 32-byte secret per domain and environment over a trusted channel after verifying domain control. Never reuse across origins. Bind each key to one exact recipient domain and that domain to one local target; multiple domains may share a target. Overlapping keys for rotation must have identical scope. Reject unknown or disabled keys, invalid MACs (constant-time comparison), or clock skew over 300 seconds. After authentication, atomically reserve `(Key, Nonce)` across replicas and restarts through `Time + 300` inclusive, before duplicate-job handling. Fail closed on store failure. A retry always signs afresh. Verify domain and active mailbox authorization, actual size and digest before accepting a new job. Never accept a client-specified next hop.

## Ownership and recovery

- Before returning successfully from an email event, persist the immutable raw object and envelope with an ID. For example, commit a single immutable object containing metadata and bytes; use a queue notification only as a wake-up. A scheduled sweep must recover objects missing notifications and expired leases. Use conditional leases, bounded backoff with jitter, encrypted private storage and alarms for backlog, failed writes and expiry. Before the first durable write, surface failure to the provider and alert; if provider retry is unproven, this remains a loss window. A new event without stable upstream identity cannot safely be deduplicated by MIME hash or Message-ID.
- The adapter atomically claims `(recipient domain, ID)` with immutable `(From, To, Size, SHA256)`. Persist verified bytes and queue metadata durably before ACK (sync data and directory entries before committing a durable record, recover orphans). Concurrent attempts must converge on one job. A matching retry with fresh authentication returns the existing ACK even after delivery; different immutable fields conflict. Keep receipts at least 30 days. Do not change IDs on key rotation, timeouts or lost ACKs.
- Only HTTP `202` with JSON `{"id":"<exact request ID>","status":"queued"}` transfers responsibility; `queued` means accepted at least once, not current state. The producer can then retire its copy. No redirects. Retry network failures, malformed ACKs, 408, 429 and 5xx with the same job. `409 replay` requires a fresh nonce, `409 conflict` requires investigation (JSON `code` distinguishes them). Quarantine other responses, including 400 malformed/digest mismatch, 401 authentication/time, 403 scope, 404 unknown mailbox and 413 oversize. Do not leak mailbox existence before authorization. Storage failure returns 503, never 202.
- Deliver over private implicit TLS LMTP with certificate validation, one RCPT, original reverse path and `ENVID` equal to ID. Require DSN support; do not silently omit ENVID. Dot-stuff only for transport. Complete only on the recipient's final 2xx after DATA. Retry disconnects and 4xx; quarantine permanent errors, alert operators and never auto-bounce null senders. Bound automatic retries to seven days **per stage** (14 days total, below the mailbox's 30-day receipt window). After expiry retain for review; reconcile receipts before manual replay. Never switch to another route on failure.

## Conformance

[Fixed vectors](../internal/server/testdata/ingress-v1.json) contain a public dummy key in hex, one base64-encoded synthetic MIME fixture and four signed requests. Decode the key and MIME to bytes; base64 is only for fixture storage. Use a fake clock at 1800000000. `go test ./internal/server -run TestIngressV1Vectors` checks bytes, MACs and LMTP ID compatibility, not an HTTP implementation.

The adapter should accept `blind`, `retry`, `resend`, `null` in order with three distinct jobs. Repeat `blind` unchanged → replay; change To without signing → 401; re-sign for another domain with a fresh nonce → 403; re-sign a changed sender under the original ID → conflict. Flip one body byte → 400. Test skew ±300/301 seconds, duplicate headers, concurrent retries, restart after commit before ACK, and size limit ±1 byte. Provider failure and size behavior require a separate live test domain.

## Run the standalone receiver

Build from this repository on Linux or macOS. Use a dedicated unprivileged account and a private local disk, not a network share. Run Postmaster in direct mode on a private interface. Do not expose the LMTP or admin port. A producer must implement the signed request above; the adapter itself does not change MX records or create an Internet route.

```sh
go build -o bin/ingress ./cmd/ingress
# After provisioning the JSON and TLS files outside the checkout:
./bin/ingress /etc/postmaster/ingress.json
```

```json
{
  "Listen": "127.0.0.1:9443",
  "Cert": "/etc/postmaster/https-chain.pem",
  "KeyFile": "/etc/postmaster/https-key.pem",
  "Data": "/var/lib/postmaster-ingress",
  "Routes": [{
    "Domain": "example.test",
    "Target": "127.0.0.1:10024",
    "ServerName": "mail.example.test",
    "CA": "/etc/postmaster/lmtp-ca.pem",
    "Recipients": ["blind@example.test"],
    "Keys": [{"Name": "first", "SecretHex": "REPLACE_WITH_64_RANDOM_HEX_DIGITS"}]
  }]
}
```

Use `openssl rand -hex 32` for each new secret. Restrict the config and private key to the service user (0600), the data directory to 0700. Encrypt the volume: the database contains email. `CA` is optional for system-trusted LMTP certificates. `ServerName` must match the certificate and defaults to the target host. Use another route with distinct keys for each additional domain. To rotate, add a second named key, restart, switch producers, then remove the old key and restart. Keep the same data directory. Do not point independent queues at the same ingress origin: nonce and receipt checks require a shared local SQLite database.

`Recipients` is a static, case-insensitive allowlist, **not** a live directory lookup. Sync changes with mailbox administration and restart. A stale entry can receive a 202 and then a permanent LMTP rejection. The worker checks the allowlist and pinned target and TLS name again before delivery. Removing a route or changing its destination suspends those pending deliveries until restored or expired. Drain the queue before moving mailboxes.

The process accepts up to eight concurrent uploads and runs one delivery worker. Budget disk space for uploads, SQLite pages and WAL. Unlinked temporary files stage incoming bodies; only committed SQLite chunks are authoritative. WAL with synchronous FULL commits the job and its chunks together. A killed worker's lease expires after six minutes. A successful delivery removes the chunks and keeps the receipt for 30 days. Deleted bytes may remain in free pages. Stop all writers and back up the **whole** data directory, including WAL, separately from Postmaster backups.

Monitor disk space, error logs, oldest pending age and quarantine. For a read-only check:

```sh
sqlite3 -readonly /var/lib/postmaster-ingress/ingress.db \
  "SELECT state,count(*),min(datetime(created,'unixepoch')) FROM jobs GROUP BY state;"
```

A permanent LMTP failure or seven-day expiry leaves the original in `quarantine` for operator review. Logs identify the numeric job without message contents. No automatic bounce, alert transport or manual redrive UI is included. Check the destination receipt before any manual recovery.

### Local checks

```sh
go test -race ./...
go build -o bin/postmaster-v2 ./cmd/postmaster
go build -o bin/ingress ./cmd/ingress
python3 tests/ingress.py
INGRESS_LARGE=1 go test ./cmd/ingress -run TestLarge
# Linux container test: use the Docker server's architecture.
GOOS=linux GOARCH=$(docker version --format '{{.Server.Arch}}') CGO_ENABLED=0 \
  go test -c -o bin/ingress-linux.test ./cmd/ingress
docker run --rm --network none --tmpfs /tmp:size=4m -e INGRESS_SMALL_TMPFS=1 \
  -v "$PWD/bin/ingress-linux.test:/test:ro" debian:trixie-slim /test -test.run TestTmpfsFull -test.v
```
