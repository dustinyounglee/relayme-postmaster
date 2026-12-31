# R2 主动拉取 / R2 pull preview

适合只有出站 HTTPS 的收件设备。`ingress` 在本地作为独立进程运行，**不启动 HTTP 服务器**。它从私有 R2 桶读取任务，和 HTTPS 推送模式共用 SQLite 队列、TLS LMTP 与回执。无需 Tunnel、Access、入站端口或 Gateway 身份；外发仍需独立配置。自动拉取已通过模拟 S3 故障测试，尚未用真实 R2 S3 凭证验收。

```text
Email Routing → Email Worker → private R2 (pull/)
                                   ↑ list / get / delete via HTTPS
                             ingress → SQLite → TLS LMTP → Postmaster
```

## 配置

1. 使用已获授权的测试子域、独立私有桶和独立 Worker。桶不绑定公共域名，不开启 `r2.dev`，不要设置自动删除未送达对象的生命周期规则。仅使用默认区域端点。不要让不同域或不同邮箱实例共用桶。每桶只配一个逻辑消费者及其持久队列；两份独立的 SQLite 库不能互相去重。
2. 在仓库外准备私有目录。复制 [pull.example.json](pull.example.json) 为 `ingress.json`。文件需 0600 或 0400，目录 0700，容器 UID 1000 可读。`Domain` 和 `Recipients` 对应在 Postmaster 已建立的邮箱，收件人使用小写。`CA` 是验证 LMTP 的 CA 公钥文件，不是私钥；使用系统信任的证书可省略此项。`ServerName` 必须匹配证书。示例 `Target` 对应 Compose 私网，原生同机部署可用 `127.0.0.1:10024`。不要填写 `Listen`、`Cert` 或 `KeyFile`。
3. 在 Cloudflare R2 中创建 **Object Read & Write** 凭证，范围只选该桶。将 Account ID、Access Key ID、Secret Access Key 填入 `Pull`。不用全局 API Key、Wrangler OAuth 或账户管理令牌。该凭证只给本地进程，不传给 Worker。轮换后重启。用独立的 `openssl rand -hex 32` 生成 `Keys[].SecretHex`，绝不复用 R2 凭证。
4. 复制 [wrangler.pull.toml](wrangler.pull.toml) 为本机配置，调整 Worker 名、桶名、域名、收件人和 `KEY_NAME`（对应 `Keys[].Name`）。`RECIPIENTS` 以逗号分隔，不加空格。保留 `MODE = "pull"`。只通过 Worker Secret `SECRET_HEX` 配置上一步的共享签名密钥，不在 TOML 中存储它。不要配置公开 HTTP 路由、Cron 或 `ENDPOINT`。先完成部署和密钥配置，确认接收端就绪后再绑定精确邮箱路由。
5. 使用新测试实例，确保 Postmaster 的数据卷和队列卷独立。仓库根目录运行（不要启用 `tunnel` profile）：

```sh
export PM_VOLUME=/absolute/private/test-mail
export PM_HOSTNAME=mail.example.test
export INGRESS_CONFIG_DIR=/absolute/private/pull
docker compose -f compose.yaml -f compose.ingress.yaml config -q
docker compose -f compose.yaml -f compose.ingress.yaml up -d --build postmaster ingress
```

原生 Linux/macOS：`go build -o bin/ingress ./cmd/ingress`，然后 `./bin/ingress /absolute/private/pull/ingress.json`。`Data` 需改为可写独立目录。启动日志应有 `R2 pull mode: HTTPS listener disabled`。确认磁盘加密、容器的出站 HTTPS 和时间同步。DNS、邮箱安装与回退见[部署指南](README.md)。

## 交接和故障处理

- Worker 按信封收件人筛选，每封邮件使用新随机 ID，一次性写入不可覆盖的 `pull/rm1-…` 对象。原文上限 20 MiB，实际限制以全链路最小值为准。R2 写入之前的失败仍有上游不重发的风险。绝不根据 Message-ID 合并不同事件。
- `IntervalSeconds` 默认 60（5–3600），每页最多 32 个对象，分页之间间隔一秒。列举失败会退避。轮询、有数据时的读取与删除可能产生费用。单独监控每桶积压和最旧对象，不能只看本地队列。
- S3 SigV4 认证与对象签名独立。对象元数据包含 `kid, created, from, to, size, digest, signature`。签名为 HMAC-SHA256 小写十六进制；输入为 `RM-PULL-1`、kid、Unix 创建秒、对象名末段任务 ID、from、to、十进制字节数、SHA-256 小写十六进制，用 LF 分隔，无末尾 LF。空发件人为 `<>`。签名密钥轮换时先保留旧 key，待旧任务排空后再移除。
- 仅在完整性检查通过且 SQLite 提交成功或已存在完全匹配的任务后请求删除。删除仅表示责任转移，不是邮箱已收到。删除失败或确认丢失会重新读取并去重。切勿重用或覆盖任务键。**云端删除后，唯一待投副本可能在本地队列卷中**；不要删除卷，须另行备份。
- 签名错误、越权、创建时间超过七天或超前超过五分钟、校验失败、ID 冲突、磁盘写入失败均保留云端对象，不自动改投。根据日志对象键的 SHA-256 定位并人工核对，不要直接改时间或换 ID。下游永久失败和过期由本地队列隔离。推送 `mail/` 和拉取 `pull/` 不互相读取；切换前先排空旧路径，再移除旧凭证。

## 回归

```sh
go test -race ./cmd/ingress -run 'TestPull(Config|Recovery)'
go build -o bin/postmaster-v2 ./cmd/postmaster
python3 tests/pull.py
# 在已安装 Miniflare 的环境验证 email 事件写入元数据及推送回归
node tests/cloudflare.mjs
```

**English:** Use a dedicated, private R2 bucket per domain. Deploy the pull Worker with only a `SECRET_HEX` secret and a bucket binding. Give the local adapter separate bucket-scoped S3 read/write credentials, never an account token. Mount the private JSON file as `/config/ingress.json`. Omit HTTPS listener settings and do not enable the tunnel profile. Keep one persistent local queue per bucket. After local commit the cloud copy is deleted, even if the mailbox is still offline. Monitor both queues and reconcile expired objects manually. The automated S3 path still requires live validation.
