# Hosting mailboxes without port 25

For outbound-only hosts, see [R2 pull](../deploy/cloudflare/PULL.md).

[Overview](../README.md) · [简体中文](mail-routing.zh-CN.md)

**Inbound TCP 25** lets other mail servers deliver to a public mail exchanger. **Outbound TCP 25** lets a server deliver directly to other domains’ mail exchangers. A provider may restrict either direction independently. Postmaster neither listens for public SMTP on port 25 nor delivers directly to remote MX hosts. The machines storing your mail need neither capability.

## One server can receive on port 25

Suppose you have two domains and two private servers, neither with a public IP. Both domains can point their MX records at one public mail server. It selects one destination per envelope recipient domain and checks the individual mailbox:

```text
                           ┌─ sales@example.com → office Postmaster → IMAPS
Internet → mx.example.net:25
                           └─ hello@example.org → home Postmaster   → IMAPS
```

The domains share an entry point, not volumes or credentials. An outage there affects both domains. Plan redundancy separately if needed.

### A. Compatible RelayMe Gateway (client support included)

1. Configure accepted domains, valid recipients and instance routes upstream. Register each Postmaster separately and provision matching LMTP certificates.
2. Set `PM_MODE=tunnel` on each private server. Postmaster opens an outbound WSS connection. The Gateway delivers through that tunnel. No public IP, inbound port forwarding or public LMTP listener is required on the mailbox host.
3. Test with a subdomain before changing production MX records. The tunnel does not handle staff IMAP or SMTP connections. See [registration and certificates](operations.md#manual-deployment-and-gateway-registration).

The Gateway server is not included. Setting `PM_MODE=tunnel` does not make a generic SMTP server compatible.

### B. Your own inbound relay (existing interface, bring your own upstream)

Run a public SMTP service that validates recipients, filters spam, queues mail durably and retries delivery. Reach Postmaster in `PM_MODE=direct` over a VPN or another protected private network. This **inbound** path does not require a RelayMe account.

- The relay must start TLS immediately on connection and then speak LMTP. SMTP alone or LMTP with STARTTLS alone needs an adapter. **Do not forward public port 25 directly to 10024.**
- LMTP defaults to `127.0.0.1:10024` inside the process network namespace. Across hosts, configure `PM_LMTP` and `PM_GATEWAY_IP`, publish only on a private interface, firewall it to the trusted relay and verify the server certificate on the relay. Direct LMTP does not authenticate the sender with a password.
- Accept only configured domains and recipients. Never allow arbitrary relaying. Route on the envelope recipient, not the `To` header, so Bcc works. Queue temporary failures for retry and handle permanent failures separately.

These are interface requirements, not a tested third-party relay distribution. This path does not implement RelayMe registration, reverse tunneling or outbound submission.

## No public server can receive on port 25

**Local preview, not live-verified:** let a hosted service such as Cloudflare Email Routing receive Internet mail and pass the original message and envelope to a delivery service you control.

[Standalone HTTPS receiver, configuration and test vectors](ingress-v1.md) — local testing only.

```text
Cloudflare Email Routing → Email Worker → authenticated HTTPS endpoint
    → durable queue → private implicit TLS LMTP → Postmaster
```

Cloudflare’s `email()` event exposes `from`, `to` and `raw`. The receiver is available as `cmd/ingress`; the [Worker and Tunnel example](../deploy/cloudflare/README.md) still needs live verification. The existing admin API is not a mail ingestion endpoint. A DNS proxy or network tunnel alone is not a mail exchanger. Other providers exposing raw MIME and envelope addresses could follow the same design.

An adapter must authenticate requests, validate recipient domains, prevent replay and acknowledge only after durable storage. Test upstream retry behavior, duplicate handling and size limits. The provider processes message contents, and the smallest limit on the path wins. Review existing MX records before making changes.

References: [Cloudflare Email Service](https://developers.cloudflare.com/email-service/) · [Email Worker event fields](https://developers.cloudflare.com/email-service/api/route-emails/email-handler/)

## Can I send if only outbound HTTPS is available?

With registration, clients submit on 465 or 587 to Postmaster, which sends over HTTPS to a compatible Gateway. The mailbox host needs no outbound port 25. If the upstream cannot deliver directly either, it needs a separate sending relay. **Receiving does not enable sending.** Alternatively, choose a [custom SMTP relay](smtp-relay.md) without a Gateway account. This requires outbound TCP access to the configured SMTP port, not HTTPS alone. Without either route, submission returns `451`.

## Roadmap: two deployments, one domain routing model

These are plans, not settings you can use today. SMTP and Cloudflare describe **where mail enters**. `direct` and `tunnel` describe **how it reaches a mailbox**. The design needs neither a `PM_MODE=cloudflare` setting nor a Gateway per domain.

1. **Independent inbound mail.** Validate the Worker, authenticated receiver and deployment examples on a real test domain. The Worker sends raw MIME and envelope addresses to a reachable HTTPS endpoint. Queue durably before private LMTP delivery. A private-only host needs a protected HTTPS ingress or tunnel exposing only the receiver, never the admin console. No RelayMe registration required.
2. **Independent outbound mail.** Let operators explicitly choose a custom SMTP relay. Enforce the authenticated mailbox’s sender identity, verify upstream TLS and never silently fall back to a hosted service. Validate receipt, attachment retrieval and an external reply on a fresh, unregistered instance.
3. **Multiple hosted inputs.** For example, point the MX for `example.com` at a traditional SMTP listener and the MX for `example.org` at Cloudflare, whose Worker submits to the Gateway. Reuse recipient checks, durable queues, domain routing and offline retries. Changing ingress should not require moving mailboxes. Other providers can follow once both paths have been validated.

## Before switching MX records

On a test domain, check regular and Bcc delivery, rejection of unknown recipients, continued delivery to one instance while another is offline, and queued delivery after reconnection. Test outbound mail separately and verify the message and attachment at the destination. Queue acceptance is not proof of receipt.
