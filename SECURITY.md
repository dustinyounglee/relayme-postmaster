# Security

This is a development preview. Keep the management port and LMTP on a trusted network. Never attach real mail, configuration, certificates, keys, registration material, access tokens, logs, data volumes, or customer information to issues. Report security concerns privately to the maintainer; use only synthetic examples in public discussions.

The optional Gateway receives submitted email and, in tunnel mode, digests of local recipient addresses. These digests are not anonymization. Mailbox disablement and password changes revoke existing IMAP and SMTP connections for the affected account. Previously accepted submissions cannot be recalled. Offline backup files contain credentials, private keys and messages in cleartext; protect them like the live volume. Only restore archives from a trusted source.

Treat `admin.token` as a one-time installation secret and `administrator.json` as sensitive. Use the local `setup-code` command, not a public support channel. Verify the local bootstrap certificate fingerprint before entering credentials and replace it with a trusted certificate before deployment. The old bearer API no longer grants mailbox access. Sessions are process-local and are revoked on restart. Reset the administrator password only from a trusted host with the service stopped.
