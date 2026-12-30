# Security

This is a development preview. Keep the management port and LMTP on a trusted network. Never attach real mail, configuration, certificates, keys, registration material, access tokens, logs, data volumes, or customer information to issues. Report security concerns privately to the maintainer; use only synthetic examples in public discussions.

The optional Gateway receives submitted email and, in tunnel mode, digests of local recipient addresses. These digests are not anonymization. Mailbox disablement and password changes revoke existing IMAP and SMTP connections for the affected account. Previously accepted submissions cannot be recalled. Offline backup files contain credentials, private keys and messages in cleartext; protect them like the live volume. Only restore archives from a trusted source.
