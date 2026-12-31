# Cloudflare 入站试验 / Cloudflare inbound preview

没有公网入口？可选 [R2 主动拉取](PULL.md)，不需要 Tunnel、Access 或本地 HTTPS 监听。下文只描述推送模式。

**仅本地验证，未通过真实 Email Routing、Access 或 Tunnel 验收。不要切换生产 MX。** 这是独立收信示例，不提供外发、反垃圾保证或公网 IMAP。每个接收域用独立 Worker、私有 R2 桶和密钥。邮件内容会经过 Cloudflare，并暂存于 R2。评估隐私、数据地域、存储和请求费用后再启用。

```text
Email Routing → Worker → private R2 → Access → Tunnel → HTTPS ingress
                                                       ↓ SQLite
                                            private TLS LMTP → Postmaster
```

## 1. 先跑隔离测试

在仓库根目录执行，需 Node 22、Docker Compose（支持 `!override`）、Go、Python 3、OpenSSL。测试使用合成邮件、临时证书与公开的测试密钥，不登录 Cloudflare。不要把测试密钥用于部署。

```sh
npm install --no-save --no-package-lock miniflare@4.20260120.0
node tests/cloudflare.mjs
tests/cloudflare-compose.sh
```

第二项测试将 workerd 发出的请求转接到仅本机可达的随机 HTTPS 端口，以真实 Go 接收器的 202 为准，并从 IMAPS 核对原文。测试项目结束时仅删除自己的临时卷。若 `172.30.247.0/29` 已被使用，先调整 overlay 中的网络、两个地址及 JSON 中的 Target，或换隔离主机。

## 2. 准备独立主机

1. 使用全新测试实例，按[部署手册](../../docs/operations.zh-CN.md)准备持久目录、主机名与邮箱。不要给已有 Gateway 实例直接叠加此配置：它会切换到 direct 并限制 LMTP 来源。`PM_VOLUME` 明确指定新目录；不要混用测试与生产卷。
2. 在仓库外建立配置目录，复制 `ingress.example.json` 为 `ingress.json`。替换收件域和邮箱白名单、LMTP 证书名及密钥（`openssl rand -hex 32`）。`lmtp-ca.pem` 为签发 Postmaster LMTP 证书的 CA；`https-chain.pem` 和 `https-key.pem` 为接收器专用证书链和私钥，SAN 匹配隧道的 `originServerName`。配置和私钥仅允许容器 UID 1000 读取。不要挂载 Postmaster 的私钥给接收器。
3. `ingress-data` 是独立队列卷，需单独加密和备份。不要执行 `down -v`。接收器不发布端口，基础 Compose 的管理、IMAP 和 SMTP 映射仅绑定主机回环。只允许指定接收器 IP 访问私网 LMTP。保持 Docker 网络隔离，不让其他容器加入 delivery 网络。

```sh
export INGRESS_CONFIG_DIR=/absolute/private/ingress
export INGRESS_TUNNEL_DIR=/absolute/private/tunnel
export PM_VOLUME=/absolute/private/test-mail
export PM_HOSTNAME=mail.example.test
# 发布前将 CLOUDFLARED_IMAGE 固定到经核准的镜像摘要。
dc() { docker compose -f compose.yaml -f compose.ingress.yaml "$@"; }
dc --profile tunnel config -q
dc up -d --build postmaster ingress
```

## 3. 先保护入口，再接入邮件

- 建立专用的本地管理 Named Tunnel。将其凭证放在隧道目录的 `credentials.json`；复制 `config.example.yml` 为 `config.yml`，替换 UUID、专用主机名、Access 团队名与应用 AUD。`ingress-ca.pem` 只含接收器 HTTPS 的可信 CA。确保 cloudflared 的容器用户能读取这些文件，不要挂载账户级证书、签名密钥或邮箱卷。
- 在专用主机名上建立覆盖整个主机的 Access 应用，仅允许一个 Service Auth 服务令牌，无 Bypass。确认源站校验证书和 Access JWT，保留精确路径及末尾 404。仅将这一主机名指向隧道，禁用缓存与请求改写。执行 `dc --profile tunnel up -d tunnel`。验证无令牌被拒，有令牌访问其他路径仍被拒，带令牌但无 HMAC 不能入队。不要开放 10024 和管理端口。
- 在 `deploy/cloudflare` 中为测试域配置 `wrangler.toml`，绑定独享、禁止公开访问的 R2 桶。`RECIPIENTS` 用小写逗号分隔、不含空格；必须与接收器及实际邮箱同步。`ENDPOINT` 必须是专用 HTTPS 地址，路径严格为 `/v1/inbound`。通过 Worker 的秘密管理设置 `SECRET_HEX`（对应接收器）、`ACCESS_ID`、`ACCESS_SECRET`；不能写进 TOML 或 Git。没有 HTTP Worker 路由。先执行 `wrangler deploy --dry-run`，经授权后再部署、设置秘密并确认 Cron 已启用，最后才绑定收件规则。
- Worker 的本地策略为原始报文最多 **20 MiB**，不是供应商上限。实际取所有环节最小值；该实现使用内存缓冲，需在真实套餐验证并发与资源限制。接收器要求标准 CRLF 原文，不能自动补换行。

## 4. DNS 切换、验证与回退

1. 只用获授权、无生产邮件的测试子域。记录原 MX、TTL、TXT、路由和旧服务状态；确认控制台确实支持目标域，不能单独启用时停下，不要改父域。按该域控制台生成的准确值设置 MX 和验证记录，不要猜测记录值或重复添加 SPF。先只绑定指定测试地址到 Worker，不启用 catch-all。
2. 从外部发合成邮件，核对密送、空反向路径、中文和附件。停掉接收器验证 R2 留存，重启后核对自动补投。停 Postmaster 验证 SQLite 积压和恢复。测试入口写失败、Worker 超时、相同原文重发、大小边界与有效签名错误。仅保存脱敏的 SMTP 回执、时间、任务号与份数。**202 不是送达。**
3. 回退时先恢复原收件路由及 DNS，保持旧、新入口均能处理传播期间的邮件。确认不再进入新任务，排空 R2 和 SQLite 并核对隔离项后才停用 Cron、撤销令牌、停止隧道。不得清桶、删卷或用新 ID 盲目重投。

## 5. 故障处理

`mail/<ID>` 保存原文和信封元数据；写入完成后才返回事件成功。首次写入前失败会抛错，**不能保证供应商重发**。没有上游稳定事件 ID 时，每次独立事件产生新任务，不能按 Message-ID 去重。`state/<ID>` 保存 90 秒租约或重试状态，缺失时 Cron 可恢复；每分钟扫描一页 5 项，分页轮转，适合小规模测试。大积压或大量隔离项会延长补投时间。有效 202 且 ID 匹配后才移除原文。网络故障、错误确认、重放冲突及临时错误退避重试；七天过期、永久错误、重定向或目标变更保留原文供审核。不要给这些对象设置提前删除的生命周期规则。

将 `event=ingress` 的错误日志接到运维告警，并监测 Cron 失败、桶内最旧邮件、SQLite 积压和磁盘。`before-persistence` 表示可能丢信，须查上游记录；`expired`、`http-*` 或 `route-changed` 需人工核对回执。示例只写日志，未配置外部通知。不要在日志中输出邮件、地址或凭证。

**English:** Local preview only. Use a private bucket and a dedicated service token per test domain. Keep all secrets outside the checkout. The Worker persists before handing off to the [signed HTTPS receiver](../../docs/ingress-v1.md). Never expose LMTP or the admin console. Test failure recovery and provider limits on an isolated domain before changing MX. Restore prior DNS and routing first on rollback, then drain both queues before revoking access.
