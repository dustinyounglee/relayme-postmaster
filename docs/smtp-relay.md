# 自定义 SMTP 中继 / Custom SMTP relay

不需要 Gateway 身份。客户端仍用本地完整邮箱地址和邮箱密码登录 465（隐式 TLS）或 587（STARTTLS）；只有 Postmaster 使用中继账号。收信配置不会自动开通发件权限。先在供应商处验证域名和发件地址，并按供应商要求配置 SPF、DKIM 和退信路径。

## 配置

在 `PM_DATA` 和代码仓库之外创建独立私有目录，把下列模板保存为 `relay.json`。替换示例值，不要把真实凭证写入 Git、Compose 或启动参数。目录限服务账号访问，文件权限 0600 或 0400，容器内 UID 1000 需可读。Windows 原生部署请单独限制文件 ACL。该凭证不随邮箱卷备份，需单独安全保管。

```json
{
  "Host": "smtp.example.test",
  "Port": 587,
  "TLS": "starttls",
  "Username": "provider-user",
  "Password": "REPLACE_WITH_PROVIDER_APP_PASSWORD",
  "Senders": ["sales@example.test"],
  "TimeoutSeconds": 120
}
```

- `TLS` 必填。587 通常用 `starttls`，465 通常用 `implicit`。至少 TLS 1.2，校验 `Host` 和证书链；私有 CA 可另设 `CA` 为进程可读的 PEM 文件路径。不提供明文或跳过验证模式。上游必须支持 TLS 后的 AUTH PLAIN 或 LOGIN。
- `Senders` 逐个填写已授权本地邮箱，不接受通配符。一个实例只配置一个上游账号，未列出的用户不能绕道 Gateway。SMTP 信封发件人、唯一 From 和可选 Sender、Resent-From、Resent-Sender 必须匹配本地认证身份。密送地址只放在 SMTP 信封中，非空 Bcc 或 Resent-Bcc 头会被拒绝。
- `TimeoutSeconds` 是上游总超时（1–300 秒，默认 120）。设置或轮换后重启。缺失凭证、无效 TLS 模式或不安全文件权限会阻止启动。

原生运行：

```sh
PM_OUTBOUND=smtp PM_SMTP_CONFIG=/absolute/private/smtp/relay.json ./bin/postmaster-v2 serve
```

Docker Compose：保留原项目名、数据卷和其他 overlay。若已用 `compose.ingress.yaml`，在 `compose.smtp.yaml` 之前继续传入它，并保留原来的 profile。

```sh
export PM_SMTP_DIR=/absolute/private/smtp
docker compose -f compose.yaml -f compose.smtp.yaml config -q
docker compose -f compose.yaml -f compose.smtp.yaml up -d --build postmaster
```

回退时移除 SMTP overlay，或清除 `PM_SMTP_CONFIG` 并将 `PM_OUTBOUND` 恢复为 `gateway`（默认），再重建服务。未注册且未选中 SMTP 时返回 451。已注册实例仍可使用 Gateway 入站和心跳；若需完全独立，请使用无 Gateway 身份的 direct 实例。

## 失败与退信

客户端收到 250 仅表示上游在 DATA 后确认接受，不是最终送达。本地临时文件不是持久发件队列。上游认证、TLS、连接、超时或临时失败返回 451，交由客户端重试；最终确认丢失时重试可能重复。上游永久拒收返回 550，超限返回 552。任一收件人在 RCPT 被拒时整封不发；不会默默只发给部分收件人。不会自动换服务商。

上游若在接收之后发生退信，通常按信封发件人或供应商的回弹规则处理。确保发件地址可以收信，并检查供应商控制台；Postmaster 不轮询上游，也不承诺自动关联异步退信。运行 `go build -o bin/postmaster-v2 ./cmd/postmaster && python3 tests/relay.py` 可在回环网络验证两种 TLS、拒收、超时和模拟退信。未验证真实供应商的送达率或回弹策略。

## English quick reference

Set `PM_OUTBOUND=smtp` and point `PM_SMTP_CONFIG` at an absolute, private JSON file outside `PM_DATA` using the schema above. For Docker, mount its dedicated directory via `PM_SMTP_DIR` and the optional Compose overlay. Use a verified provider host and app password, a per-mailbox sender allowlist, and mandatory `implicit` or `starttls` TLS. Clients authenticate to Postmaster, never to the upstream directly. Restart after rotation. Remove the overlay or unset the config path and select `gateway` to revert. No route fallback. Upstream acceptance is not delivery; the client must retry temporary errors, and a lost final response can cause duplicates. Later DSNs depend on the provider and inbound routing.
