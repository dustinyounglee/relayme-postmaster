# RelayMe Postmaster V2

Self-hosted mailbox server in Go, with embedded Mox storage, IMAPS, authenticated SMTP submission, TLS LMTP delivery and an optional HTTPS admin console. **Development preview.**

RelayMe 的私有化邮箱服务端。一个 Go 程序、一个数据目录，无需独立 MySQL 或 Dovecot。支持 Linux amd64 / arm64 容器。

> **仓库范围**：包含客户侧 Postmaster 和 SMTP 协议实现，不含云端 Gateway 服务端。无需注册即可运行本地测试、管理邮箱、使用 IMAPS 和接收本地 LMTP 投递。互联网外发、云端中继和反向隧道需要兼容的 Gateway；本程序不会直投 MX。请勿直接用于生产。

| 服务 | 宿主端口 | 默认设置 |
| --- | --- | --- |
| IMAPS | 993 | 隐式 TLS |
| SMTP 提交 | 465 / 587 | TLS / STARTTLS，必须认证 |
| 管理页面 | 12600 | 显式启用，Bearer 令牌 |
| LMTP | 10024 | 仅进程所在网络命名空间的回环，Compose 不发布 |

## 授权 / Licensing

Copyright © 2026 RelayMe Postmaster contributors. Original project code is available under **GNU AGPL-3.0-only** or a separately negotiated commercial license. Provided without warranty. [License](LICENSE) · [Commercial licensing](COMMERCIAL.md) · [Contributing](CONTRIBUTING.md) · [Brand policy](TRADEMARK.md)

个人和企业均可按 AGPL 第 3 版使用本项目，包括商业使用。分发时请遵守许可证中的源码和声明要求。如果你修改了程序并允许用户通过网络与修改版交互，须按第 13 条向这些用户显著提供免费获取该版本对应源码的方式。管理页面的上游链接不能替代修改版自己的源码提供义务。

需要其他许可条款，请参阅[商业授权说明](COMMERCIAL.md)。云端 Gateway 服务端不在此仓库内。第三方组件适用其各自许可，见 [第三方声明](THIRD_PARTY_NOTICES.txt)。

## 无需 Gateway 的本地验证

在仓库根目录，使用 Go 1.26.1、Python 3 和带 `-addext` 的 OpenSSL：

```bash
mkdir -p bin
CGO_ENABLED=0 go build -o bin/postmaster-v2 ./cmd/postmaster
go test -race ./...
go vet ./...
python3 tests/smoke.py
```

冒烟测试用临时数据、回环随机端口和临时证书，验证两账号 LMTP 投递、IMAPS 读信、UID/UIDVALIDITY 重启保持、SMTP 465/587 认证与失败处理。Go 集成测试用模拟 HTTPS Gateway 验证注册、签名、SMTP 成功提交和 WSS/Yamux 上的 TLS LMTP。不会向互联网邮箱发信。

要持续在本机试用，配置 `PM_DATA`（默认 `./data`）并提供自己的 `tls/fullchain.pem` 和 `tls/privkey.pem`。下面使用非特权测试端口，命令在 Bash 中执行：

```bash
export PM_HOSTNAME=mail.example.com PM_DATA=$PWD/data
export PM_IMAPS=127.0.0.1:1993 PM_SMTPS=127.0.0.1:1465 PM_SUBMISSION=127.0.0.1:1587
read -rs -p 'Mailbox password: ' pw; echo
printf '%s\n' "$pw" | bin/postmaster-v2 mailbox-set sales@example.com
unset pw
bin/postmaster-v2 serve
```

默认 `direct` 仅监听 `127.0.0.1:10024` 接收隐式 TLS LMTP。没有 Gateway 身份时仍能本地收件和登录，外发返回 451，绝不直接向互联网 MX 投递。IMAP 和 SMTP 登录名均为完整邮箱地址。465 使用隐式 TLS；587 强制 STARTTLS。SMTP 信封发件人和唯一的 From 头都须匹配认证账号，暂不支持代发。已发送副本由客户端通过 IMAP 保存。

## 在线管理（可选，默认关闭）

第一次仍需用 `mailbox-set` 创建首个邮箱。管理服务与 IMAPS 共用 `tls/` 证书。停服后在同一数据目录下初始化一次管理令牌：

```bash
# 二进制模式
bin/postmaster-v2 admin-init
export PM_ADMIN_ADDR=127.0.0.1:12600
bin/postmaster-v2 serve
```

Docker Compose 模式使用以下命令代替上述步骤，先按下一节准备目录和证书。为以后重新创建容器时保留设置，可将 `PM_ADMIN_ADDR=:12600` 写入同目录 `.env`。

```bash
docker compose stop postmaster
docker compose run --rm -T postmaster admin-init
PM_ADMIN_ADDR=:12600 docker compose up -d postmaster
```

Compose 只向宿主机回环地址发布 12600。使用指向回环地址、匹配证书的主机名访问 `https://<管理主机名>:12600/`，远程管理可用 SSH 本地端口转发；勿对公网开放。将 `PM_DATA/admin.token`（Compose 为 `./data/admin.token`）中的令牌填入登录框。此令牌有全部邮箱管理权限，程序不打印它，页面只在内存使用，刷新需重新登录。若需轮换，先停服、移走旧令牌再运行 `admin-init`。不要把令牌提交到源码库或放进 URL。

API 使用 `Authorization: Bearer <令牌>`，请求正文为 JSON，最多 8 KiB：

| 方法与路径 | 请求示例 | 成功 |
|---|---|---|
| GET `/api/v2/mailboxes` | 无 | 200，邮箱列表 |
| POST `/api/v2/mailboxes` | `{"address":"sales@example.com","password":"<新密码>","quota_bytes":1073741824}` | 201 |
| PATCH `/api/v2/mailboxes/{address}` | `{"enabled":false}` 或 `{"quota_bytes":0}` | 200 |
| PUT `/api/v2/mailboxes/{address}/password` | `{"password":"<新密码>"}` | 204 |

配额为邮箱总量，0 表示不限，降低上限不会删除旧邮件。新域名仍需在云端单独配置接收路由和发件授权。停用会拒绝新登录、新收件和后续 SMTP 提交，不清除邮件。停用和改密会按邮箱撤销 IMAP、SMTPS 和 STARTTLS 会话；已完成的投递或已由远端接受的提交不能撤回。没有永久删除操作。SQLite 与 Mox 是不同存储，启动时按 SQLite 重建动态配置，备份时必须停服且保留整个数据目录。

## Docker Compose

1. 在 `data/tls/` 放置客户端信任的 `fullchain.pem` 和 `privkey.pem`，证书需覆盖 `PM_HOSTNAME`。容器以 UID/GID 1000 运行，请保证专用目录可读写，私钥仅服务用户可读。勿使用其他部署的数据目录。
2. 可选：使用 Gateway 时，另将内部 LMTP 证书和密钥放入 `data/lmtp-tls/`，其 SAN 要匹配网关配置的 TLS 域名；将实例专属的 `registration.json` 存入 `data/`。不要共用实例身份。
3. 设置 `PM_HOSTNAME` 为实际域名（或写入同目录 `.env`），用 Bash 运行：

```bash
export PM_HOSTNAME=mail.example.com
docker compose build
read -rs -p 'Mailbox password: ' pw; echo
printf '%s\n' "$pw" | docker compose run --rm -T postmaster mailbox-set sales@example.com
unset pw
# 仅接入兼容 Gateway 时执行一次：
# docker compose run --rm -T postmaster register
# 使用反向隧道时还需在 .env 中设置 PM_MODE=tunnel
docker compose up -d
docker compose logs -f postmaster
```

`register` 只做一次。成功后生成 `gateway-identity.json` 并删除一次性注册文件。若中途失败，保留 `.pending`，先在 Gateway 核实注册结果，勿盲目重试。已注册的实例启动不需要原注册文件。不要将身份、证书、密钥或数据目录提交到 Git。

4. 用 Outlook/Foxmail 测试 IMAPS 993 和 SMTPS 465 或 STARTTLS 587。Compose 映射到容器内的 1993/1465/1587。Compose 默认仅绑定宿主机回环地址。收信隧道不会代理员工远程访问。重复 `mailbox-set` 可新增邮箱或更改密码；先 `docker compose stop`，操作后 `docker compose up -d`。只支持简单 ASCII 邮箱、密码 8–72 字节，不允许空密码。配置文件 `mox.conf` 和 `domains.conf` 由程序生成，勿手改。

## 连接和存储约定

- `PM_MODE=tunnel`：需手动启用。主动连接 `GET /v1/instances/lmtp-tunnel`；在 Yamux 流上直接处理 LMTP TLS，不开放本机 LMTP TCP 端口。启动、邮箱增减或启停时以及每 5 分钟上报有效地址的小写 SHA-256 摘要及心跳。该摘要不是不可逆匿名化保障。
- `PM_MODE=direct`：默认模式。若跨机直连，在 Compose 服务中另加环境变量 `PM_LMTP=:10024` 和 `PM_GATEWAY_IP=<实际连接来源 IP>`，并显式映射 `10024:10024`。非回环监听必须配置单个可信来源，还需防火墙限制；若经过 NAT 后不能区分可信来源，应改用 tunnel。`lmtp-tls` 整个目录缺失时回退客户端证书，仅适合它也能通过网关校验的情形。
- 每个进程独占 `PM_DATA`，`postmaster.db`（SQLite WAL）记录邮箱地址、启用状态和字节配额，不存密码；首次建库时自动导入旧 V2 的 `mailboxes.json`，之后不再读取该清单，`mail/` 下由 Mox 管理认证、索引和原文。停服后备份整个目录。运行过程中不要修改邮箱清单或让其他进程读写邮件库。
- 上限 150 MiB，临时文件与正文都占用磁盘。仅 Gateway 返回 HTTP 202 后才确认提交成功，不表示对端已收信。兼容网关的 LMTP 重试按邮箱和 ENVID 去重。尚需真实桌面客户端及硬件掉电验收；没有自动续证或其他系统的数据迁移。
- Go 依赖固定见 `go.mod` / `go.sum`，Mox 提交 `774d3e0521c7`。镜像构建上下文是仓库根目录；镜像中附带第三方依赖的许可文本，见 `THIRD_PARTY_NOTICES.txt`。


## 离线交付开发镜像

在有网络的构建机从仓库根目录执行（按客户 CPU 选择 `amd64` 或 `arm64`），生成不包含客户配置和密钥的镜像归档：

```bash
mkdir -p bin
arch=amd64
docker build --platform linux/$arch -t relayme-postmaster-v2:dev .
docker save -o bin/relayme-$arch.tar relayme-postmaster-v2:dev
```

将归档和 `compose.yaml` 交付给对应架构的测试机。客户机 `docker load -i relayme-amd64.tar` 后跳过 `docker compose build`，使用 `docker compose up -d --no-build --pull never`。离线只指不需现场下载构建依赖；注册、隧道和外发仍需要访问 Gateway。

## 可靠投递与会话

当可信上游提供 `rm1-` 加 64 位小写十六进制值的 LMTP ENVID 时，收件凭证随邮件元数据在同一 Mox 账号事务内提交。回执在后续投递时分批清理，保留至少 30 天，上游重试窗口应更短。不同账号可独立接收同一任务；正常重发须生成新的任务标识。无兼容 ENVID 时普通 LMTP 照常投递，不依赖用户的 Message-ID 去重，也不承诺任意来源恰好投递一次。升级或回退前备份完整数据目录。

本地 IMAP 适配代码来源和改动见 [internal/moximap](internal/moximap/README.md)。`tests/smoke.py` 会验证改密及停用的连接撤销、其他账号保持连接以及离线恢复。`tests/faults.sh` 使用 Docker 专用 400 MiB tmpfs 和合成邮件验证进程强杀、磁盘空间耗尽、150 MiB **邮件原文**及超限拒收；不是 150 MiB 的原始附件。需要具备 Python 3 和 OpenSSL 的测试镜像。

## 停服备份与恢复

**归档未加密，包含邮件、认证数据库、令牌、TLS 私钥和网关身份。** 只在受信任的本地文件系统使用，单独加密保管和传输。摘要只检测损坏，不证明来源；仅恢复自己信任的备份。宿主机环境变量、部署清单、外部服务和上游队列不在归档中。请单独记录配置和版本，不要让两个在线实例共用一份网关身份。

原生程序（先停服）：

```bash
mkdir -p backups
PM_DATA="$PWD/data" bin/postmaster-v2 backup "$PWD/backups/mail.pmb"
PM_DATA="$PWD/recovered" bin/postmaster-v2 restore "$PWD/backups/mail.pmb"
```

Docker Compose（`backups`、`recovery` 需对容器 UID 1000 可写，目标子目录必须不存在）：

```bash
docker compose stop postmaster
mkdir -p backups recovery
docker compose run --rm -T -v "$PWD/backups:/archives" postmaster backup /archives/mail.pmb
docker compose run --rm -T -v "$PWD/backups:/archives:ro" -v "$PWD/recovery:/restore" \
  -e PM_DATA=/restore/data postmaster restore /archives/mail.pmb
```

恢复成功后将新部署的数据卷指向 `./recovery/data`，使用相同程序版本、域名及端口配置，核对登录、邮件和附件后再切流。保留旧卷以便回退。不要在旧服务还在线时启动恢复实例。备份拒绝覆盖已有文件，归档放在数据目录之外，输出目录需要支持硬链接。锁文件和中断的临时收发文件不备份；数据卷不能含软链接或设备文件。恢复在临时目录校验，成功后才切换到新路径，失败时不替换已有数据。
