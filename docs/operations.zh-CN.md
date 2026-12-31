# RelayMe Postmaster V2 · 部署与运维

[返回项目说明](../README.zh-CN.md) · [English](operations.md)

以下命令均从仓库根目录执行。本文对应当前开发预览版，请使用独立测试数据。

## 无需 Gateway 的本地验证

在仓库根目录，使用 Go 1.26.1、Python 3 和带 `-addext` 的 OpenSSL：

```bash
mkdir -p bin
CGO_ENABLED=0 go build -o bin/postmaster-v2 ./cmd/postmaster
go test -race ./...
go vet ./...
python3 tests/setup.py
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

默认 `direct` 仅在进程所在网络命名空间监听 `127.0.0.1:10024` 接收隐式 TLS LMTP。没有 Gateway 身份时仍能本地收件和登录，未选用[自定义 SMTP 中继](smtp-relay.md)时外发返回 451，绝不直接向互联网 MX 投递。IMAP 和 SMTP 登录名均为完整邮箱地址。465 使用隐式 TLS；587 强制 STARTTLS。SMTP 信封发件人和唯一的 From 头都须匹配认证账号，暂不支持代发。已发送副本由客户端通过 IMAP 保存。

## 空卷首次启动及管理员登录

新装推荐命名卷（避免宿主机新建目录不可写）。若已有 `./data`，请保留原挂载，不要切换到空卷。**旧版 Bearer 接口已改为管理员会话**：原 `admin.token` 仅用于一次性设置管理员，已存在的邮箱和密码保持不变。更新调用脚本后再升级。

```bash
# 新装：以下变量每次运行 Compose 必须保持一致，可存入本机 .env
export PM_VOLUME=postmaster-data
docker compose up -d --build
docker compose exec -T postmaster /postmaster-v2 setup-code
```

打开 `https://localhost:12600/`。新卷无证书时自动生成三个月的本地自签名证书，先通过本机 `docker compose logs postmaster` 核对 SHA-256 指纹；正式使用前替换为可信证书。请勿在未确认身份的远程页面输入初始化码。使用回环地址或 SSH 转发，不要将管理端口暴露到公网。

输入一次性码、管理员账号、管理员密码，以及首个邮箱和不同的邮箱密码。成功后自动登录并启动邮件服务，不需重启。已有邮箱时只需设置管理员。管理员账号 3–64 个 ASCII 字符，以字母或数字开头，允许点、横线、下划线。管理员密码 12–72 字节，邮箱密码 8–72 字节。管理员密码的 bcrypt 哈希保存在 `administrator.json`，不要提交或分享数据卷。

原生二进制用 `PM_ADMIN_ADDR=127.0.0.1:12600` 启用相同向导；同一数据目录下另开终端运行 `bin/postmaster-v2 setup-code`。不设置 `PM_ADMIN_ADDR` 时原生管理服务关闭；Compose 可设置空值关闭。旧的 `admin-init` 仍可在首次启动前生成初始化码。

忘记管理员密码时须有宿主机权限，先停服，再从标准输入重置，不把密码写入命令参数：

```bash
docker compose stop postmaster
read -rs -p 'New admin password: ' pw; echo
printf '%s\n' "$pw" | docker compose run --rm -T postmaster admin-reset
unset pw
docker compose up -d
```

原生程序用 `admin-reset` 子命令。密码重置不影响邮箱密码。初始化码在初始化后不可再用，不是找回密码的凭据。若应用在初始化过程中异常退出，保留原数据卷重新启动，按当前页面提示完成未完成的步骤。

### 企业、员工与共享收件箱

每个数据卷对应一家企业。升级前先停服备份；旧邮箱自动保留，初始未分配。系统管理员在邮箱列表下创建部门、员工，再指定邮箱归属。员工在相同 HTTPS 页面选择「企业员工」，用独立账号登录，不能直接使用邮箱密码。请仅在可信内网或 VPN 内开放管理端口。

- 系统管理员管理邮箱、归属、全部共享和离职交接。管理身份本身不赋予 Web 读信权。
- 企业管理员维护企业、部门和非企业管理员员工；部门管理员仅能查看本部门及下级人员。两者只能将自己名下的邮箱共享给可见员工。调岗会清除该员工收到的授权及其名下邮箱的共享。
- 员工可查看自己拥有或获授权的启用邮箱最近 50 封收件时间和大小，下载 `.eml`。不改变已读状态，不开放其他文件夹、代发或原生 IMAP 共享。不要分发公共邮箱密码。已经下载或开始传输的邮件不能收回。
- 离职时选择在职接收人，停用原员工、清除其共享访问并转移全部名下邮箱，保留邮件及其他读者。更换已有归属或离职时，旧邮箱密码和客户端连接失效；系统管理员需另设新邮箱密码供客户端使用。首次分配未归属邮箱不改密码，若旧密码已外发请立即重置。SQLite 关系变更在同一事务内；Mox 密码先轮换，若中途失败请核对归属、重试交接并重设相关邮箱密码。

### 管理 API

员工登录时 `username` 加 `@` 前缀（网页自动添加）。`GET /api/v2/org` 返回当前权限下的组织视图，`POST /api/v2/org` 使用 `action`：`company`、`department`、`employee`、`assign`、`share`、`unshare`、`depart`。`GET /api/v2/inbox?address=...` 列出收件箱，追加 `&message=邮件ID` 下载原文。邮箱管理接口仅系统管理员可用。请求示例见 `tests/smoke.py` 的 `org_test`。


`GET /api/v2/session` 查询 `setup`、`first_mailbox` 和 `authenticated`。所有写请求都要带 `X-Postmaster: 1`，JSON 正文最大 8 KiB。`POST /api/v2/setup` 使用 `token`、`username`、`password`，空卷还需 `address`、`mail_password`。`POST /api/v2/login` 使用 `username`、`password`。两者成功返回 204 和 Secure、HttpOnly、SameSite=Strict 会话 Cookie；后续请求携带该 Cookie。`POST /api/v2/logout` 撤销当前会话。会话闲置 30 分钟或累计 8 小时失效，重启后全部失效。按直连来源 IP 在 5 分钟内失败 5 次后返回 429，代理后的用户可能共享限额。

| 方法与路径 | 请求示例 | 成功 |
|---|---|---|
| GET `/api/v2/mailboxes` | 无 | 200，邮箱列表 |
| GET `/api/v2/mailboxes/details` | — | 200, 用量和别名 |
| GET `/api/v2/mailboxes/audit` | — | 200, 最近 100 条邮箱操作 |
| PUT `/api/v2/mailboxes/{address}/alias` | `{"alias":"team@example.com","active":true}` | 204 |
| POST `/api/v2/mailboxes` | `{"address":"sales@example.com","password":"<新密码>","quota_bytes":1073741824}` | 201 |
| PATCH `/api/v2/mailboxes/{address}` | `{"enabled":false}` 或 `{"quota_bytes":0}` | 200 |
| PUT `/api/v2/mailboxes/{address}/password` | `{"password":"<新密码>"}` | 204 |

用量取自 Mox 的邮件配额计数，不是磁盘实际占用；无法读取时为 `null`，页面显示“未知”。别名仅支持同域收件，不能登录、发件或指向其他别名。`active:false` 移除后保留地址，只能为原邮箱恢复。主邮箱停用时别名同步拒收。同一 LMTP 事务同时指定主地址和别名只存一份。Gateway 快照包含启用的别名；独立接收器和 Worker 的静态白名单需手动同步。

系统管理员可查看最近 100 条邮箱记录，含创建、调整容量、启停、密码重置和别名操作，不存密码或邮件内容。`password_pending` 表示重置结果未确认，需核查。不是组织操作或登录审计。升级会将 SQLite 结构迁移到 v3；先停服备份整卷，旧程序回退时恢复升级前备份，不要直接打开新库。

配额为邮箱总量，0 表示不限，降低上限不会删除旧邮件。新域名仍需在云端单独配置接收路由和发件授权。停用会拒绝新登录、新收件和后续 SMTP 提交，不清除邮件。停用和改密会按邮箱撤销 IMAP、SMTPS 和 STARTTLS 会话；已完成的投递或已由远端接受的提交不能撤回。没有永久删除操作。SQLite 与 Mox 是不同存储，启动时按 SQLite 重建动态配置，备份时必须停服且保留整个数据目录。

## 系统概览（仅系统管理员）

登录或点击“刷新”时，页面通过 `GET /api/v2/overview` 读取收件方式、发件配置、隧道状态和数据卷所在文件系统的可用空间。未注册 Gateway 是独立运行的正常情况。发件中继只显示选中的配置，不代表验证了上游连通性。邮箱用量与磁盘占用含义不同。

`compose.ingress.yaml` 单独挂载状态卷，只有接收器可写。原生部署可为两个进程设置相同的 `PM_STATUS_DIR`，预先建立专用空目录，使用同一服务 UID，Postmaster 只需读取权限。不要共享邮件卷、数据库或配置目录。接收器每 10 秒原子替换 `ingress-status.json`；超过 45 秒的快照在下次读取时显示过期，不当作队列为空。未配置状态目录时只显示本地 LMTP 或 Gateway 隧道。

待投数包含已领取但未完成的任务。隔离数及最近 20 个任务只覆盖本机接收器 SQLite，不包括云端 R2、Gateway 或 SMTP 发件队列。状态中不含邮件地址、正文、主题或凭证。

R2 拉取模式另显示各入口最近一次完整扫描中未能处理或删除的对象总数，并标注最早的扫描完成时间。这不是桶的实时对象数。任一入口列举失败、尚未完成首次扫描，或超出轮询间隔 120 秒仍无新完整扫描时，不显示合计。删除未确认的对象也可能已在本地入队，不能把这两个计数相加当作邮件数。

系统管理员可点击“测试 SMTP 连接”（空正文 `POST /api/v2/overview/smtp-test`，需 `X-Postmaster: 1`）。只连接已配置的 SMTP 上游、验证 TLS 和认证，不发信，不接收自定义目标。最多等待 15 秒，完成后冷却 10 秒。成功不能证明发件权限或最终送达。

发件面板仅保留本次进程最近 20 条 DATA 阶段提交的追踪号、时间、本地 SMTP 回应码和回执写入状态。认证或 MAIL/RCPT 阶段的拒绝不在其中。250 只表示上游接受，无自动重投；回执写入失败时请先核对上游记录，避免重复发信。

## 已有证书或 Gateway 的手动部署（默认 ./data 挂载）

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

4. 可用 Outlook/Foxmail 试连 IMAPS 993 和 SMTPS 465 或 STARTTLS 587。Compose 映射到容器内的 1993/1465/1587。Compose 默认仅绑定宿主机回环地址。收信隧道不会代理员工远程访问。重复 `mailbox-set` 可新增邮箱或更改密码；先 `docker compose stop`，操作后 `docker compose up -d`。只支持简单 ASCII 邮箱、密码 8–72 字节，不允许空密码。配置文件 `mox.conf` 和 `domains.conf` 由程序生成，勿手改。

## 连接和存储约定

**直连 LMTP 不验证客户端密码。** TLS 用于上游验证 Postmaster，不能代替来源限制。不要将 LMTP 直接开放到公网。

- `PM_MODE=tunnel`：需手动启用。主动连接 `GET /v1/instances/lmtp-tunnel`；在 Yamux 流上直接处理 LMTP TLS，不开放本机 LMTP TCP 端口。启动、邮箱增减或启停时以及每 5 分钟上报有效地址的小写 SHA-256 摘要及心跳。该摘要不是不可逆匿名化保障。
- `PM_MODE=direct`：默认模式。若跨机直连，在 Compose 服务中另加环境变量 `PM_LMTP=:10024` 和 `PM_GATEWAY_IP=<实际连接来源 IP>`，并显式映射 `10024:10024`。非回环监听必须配置单个可信来源，还需防火墙限制；若经过 NAT 后不能区分可信来源，应改用 tunnel。`lmtp-tls` 整个目录缺失时回退客户端证书，仅适合它也能通过网关校验的情形。
- 每个进程独占 `PM_DATA`，`postmaster.db`（SQLite WAL）记录邮箱地址、启用状态、字节配额、组织关系及员工登录密码的 bcrypt 哈希，不存邮箱密码；首次建库时自动导入旧 V2 的 `mailboxes.json`，之后不再读取该清单，`mail/` 下由 Mox 管理认证、索引和原文。停服后备份整个目录。运行过程中不要修改邮箱清单或让其他进程读写邮件库。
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

将归档和 `compose.yaml` 交付给对应架构的测试机。客户机 `docker load -i relayme-amd64.tar` 后跳过 `docker compose build`，使用 `docker compose up -d --no-build --pull never`。离线只指不需现场下载构建依赖；注册、Gateway 隧道及托管外发仍需要访问 Gateway；独立外发需能连接所选中继。

## 可靠投递与会话

当可信上游提供 `rm1-` 加 64 位小写十六进制值的 LMTP ENVID 时，收件凭证随邮件元数据在同一 Mox 账号事务内提交。回执在后续投递时分批清理，保留至少 30 天，上游重试窗口应更短。不同账号可独立接收同一任务；正常重发须生成新的任务标识。无兼容 ENVID 时普通 LMTP 照常投递，不依赖用户的 Message-ID 去重，也不承诺任意来源恰好投递一次。升级或回退前备份完整数据目录。

本地 IMAP 适配代码来源和改动见 [internal/moximap](../internal/moximap/README.md)。`tests/smoke.py` 会验证改密及停用的连接撤销、其他账号保持连接以及离线恢复。`tests/faults.sh` 使用 Docker 专用 400 MiB tmpfs 和合成邮件验证进程强杀、磁盘空间耗尽、150 MiB **邮件原文**及超限拒收；不是 150 MiB 的原始附件。需要具备 Python 3 和 OpenSSL 的测试镜像。

## 停服备份与恢复

**归档未加密，包含邮件、认证数据库、令牌、TLS 私钥和网关身份。** 只在受信任的本地文件系统使用，单独加密保管和传输。摘要只检测损坏，不证明来源；仅恢复自己信任的备份。宿主机环境变量、部署清单、外部服务和上游队列不在归档中。请单独记录配置和版本，不要让两个在线实例共用一份网关身份。

原生程序（先停服）：

```bash
mkdir -p backups
PM_DATA="$PWD/data" bin/postmaster-v2 backup "$PWD/backups/mail.pmb"
PM_DATA="$PWD/recovered" bin/postmaster-v2 restore "$PWD/backups/mail.pmb"
```

Docker Compose（若用命名卷，先确认 `PM_VOLUME` 与启动时一致；`backups`、`../postmaster-recovery` 需对容器 UID 1000 可写，目标子目录必须不存在）：

```bash
docker compose stop postmaster
mkdir -p backups ../postmaster-recovery
docker compose run --rm -T -v "$PWD/backups:/archives" postmaster backup /archives/mail.pmb
docker compose run --rm -T -v "$PWD/backups:/archives:ro" -v "$PWD/../postmaster-recovery:/restore" \
  -e PM_DATA=/restore/data postmaster restore /archives/mail.pmb
```

恢复成功后将新部署的 `PM_VOLUME` 指向 `../postmaster-recovery/data`，使用相同程序版本、域名及端口配置，核对登录、邮件和附件后再切流。保留旧卷以便回退。不要在旧服务还在线时启动恢复实例。备份拒绝覆盖已有文件，归档放在数据目录之外，输出目录需要支持硬链接。锁文件和中断的临时收发文件不备份；数据卷不能含软链接或设备文件。恢复在临时目录校验，成功后才切换到新路径，失败时不替换已有数据。
