# Security

This is a development preview. Keep the management port and LMTP on a trusted network. Never attach real mail, configuration, certificates, keys, registration material, access tokens, logs, data volumes, or customer information to issues. Report security concerns privately to the maintainer; use only synthetic examples in public discussions.

The optional Gateway receives submitted email and, in tunnel mode, digests of local recipient addresses. These digests are not anonymization. Disabling an account or changing credentials does not terminate existing IMAP sessions. Restart the service when immediate session revocation is required.
