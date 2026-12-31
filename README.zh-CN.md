# RelayMe Postmaster

[English](README.md) · 简体中文 · [收发方案](docs/mail-routing.zh-CN.md) · [部署与运维](docs/operations.zh-CN.md) · [参与贡献](CONTRIBUTING.md)

**RelayMe Postmaster 是一款能部署在内网的开源邮箱服务器。** 团队可以把邮件保存在自己的 NAS 或服务器上，用熟悉的 IMAP 客户端读信。即使有多个域名、多个办公地点，也可以共用一个公网 25 端口收信。

> **V2 开发预览版，请先用测试数据试用。** 无需注册 RelayMe 就能在本地管理邮箱、接收可信中继投递的邮件。可通过[自选 SMTP 中继](docs/smtp-relay.md)或兼容 Gateway 发信，本仓库不包含 Gateway 服务端。

## 为什么把公网收信和邮箱存储分开？

假设公司有两个品牌，各用一个邮件域名。你想把邮件和其他业务资料一样，保存在办公室的 NAS 上。但 NAS 在路由器后面，外部邮件服务器连不上它的 25 端口。

其实，只有接收互联网来信的那台服务器需要开放入站 TCP 25。把两个域名的 MX 记录都指向它，再由它把邮件交给办公室的 Postmaster。以后分公司也想把邮件保存在当地，只需增加一个投递目标，就能沿用同一个公网入口。

```mermaid
flowchart LR
    MX["公网 SMTP · 25 端口"] --> G["RelayMe Gateway"]
    G -->|example.com + example.org| HQ["总部 Postmaster"]
    G -->|example.net| B["分公司 Postmaster"]
    HQ -->|IMAPS| C["总部邮件客户端"]
    B -->|IMAPS| D["分公司邮件客户端"]
```

Gateway 按信封收件地址中 `@` 后面的域名选择投递目标。多个域名能投到同一台 Postmaster，但同一域名目前不能按员工拆到不同实例。内网里的 Postmaster 可以主动向 Gateway 建立反向隧道，收信无需路由器端口映射。隧道只负责投递，不代理员工远程登录。

## 自己的服务器上运行什么？

- **邮箱服务。** 一个 Go 进程就能运行。Mox 负责邮件原文、索引和 IMAP，SQLite 保存账号设置与团队权限，无需另装 Dovecot 或 MySQL。
- **团队权限。** 比如让几位同事用各自的账号登录网页，查看 `sales@example.com` 最近 50 封来信的记录并下载原文，不用共享邮箱密码。有人离职时，管理员可以移交邮箱。网页只提供有限的收件箱只读访问，不支持代发，也不是完整的网页邮箱。
- **备份与恢复。** 停服后可以备份整个数据卷。归档包含邮件、凭据和私钥，未经加密，请单独加密保管，并在升级前验证恢复流程。

## 本机试用

以下命令适用于 Linux amd64 或 arm64 上使用 Docker Compose **全新安装**。请在仓库根目录执行。已有数据的用户请先[确认原有挂载](docs/operations.zh-CN.md#空卷首次启动及管理员登录)，避免切换到空卷。

```bash
export PM_VOLUME=postmaster-data
docker compose up -d --build
docker compose logs postmaster
docker compose exec -T postmaster /postmaster-v2 setup-code
```

1. 在 Docker 宿主机打开 `https://localhost:12600/`。输入凭据前，先核对浏览器显示的自签名证书 SHA-256 指纹与本机日志是否一致。
2. 输入一次性初始化码，创建管理员和测试邮箱，分别设置不同的密码。后续启动要保持 `PM_VOLUME` 一致，可以把它写入本机 `.env`。
3. 在宿主机上用 IMAP 客户端连接 `localhost:993`，启用 TLS，使用完整邮箱地址和邮箱密码登录。核对证书后再信任它。此时应该能看到一个空收件箱。

想在**不接入 Gateway** 的情况下看到邮件投递和读取过程？运行[本地收发测试](docs/operations.zh-CN.md#无需-gateway-的本地验证)。测试使用独立的临时邮箱，不会往刚创建的邮箱里投信。未注册且未配置 SMTP 中继时，提交返回 `451`。

## 怎样接入互联网邮件？

**收信：** 可以使用兼容的 Gateway，也可以自建可信中继，通过私网以隐式 TLS 方式投递 LMTP。不要把 MX 直接指向 Postmaster，也不要把公网 25 端口映射到 LMTP。管理页面和 LMTP 都不应暴露到公网。

**发信：** 客户端通过 465（TLS）或 587（STARTTLS）认证提交，Postmaster 再交给已选择的 SMTP 中继，或通过 HTTPS 交给已授权的 Gateway，不直接连接收件方的 MX 服务器。配置收件域名不会自动取得发件权限。

**隐私：** 邮件保存在本地，但途经的中继仍会处理邮件内容。隧道模式还会向 Gateway 上报有效收件地址的哈希摘要，这些摘要并非匿名数据。

## 接下来的计划

下一步是让用户不注册 RelayMe 也能收到外部邮件并直接回信。[独立 HTTPS 接收适配器](docs/ingress-v1.md) 已可与签名发送端本地联调。[Cloudflare Worker 与隧道示例](deploy/cloudflare/README.md)已完成本地模拟联调，自选 SMTP 发信中继已通过回环测试。托管 Gateway 也计划允许不同域名分别从传统 SMTP 或 Cloudflare 收信，沿用现有路由。**Cloudflare 完整收信链路尚未上线。**

[R2 主动拉取预览](deploy/cloudflare/PULL.md)：本地进程通过出站 HTTPS 从私有桶收信，不需要公网入口或 Tunnel。

[选择接入方式与查看路线图](docs/mail-routing.zh-CN.md) · [配置团队权限](docs/operations.zh-CN.md#企业员工与共享收件箱) · [备份与恢复](docs/operations.zh-CN.md#停服备份与恢复)

## 参与贡献与授权

欢迎反馈邮件客户端兼容性问题。请注明客户端版本、操作系统和复现步骤，只使用模拟邮件。提交补丁前请先[发起讨论](CONTRIBUTING.md)，安全问题请按[安全说明](SECURITY.md)私下报告。

原创代码按 [AGPL-3.0-only](LICENSE) 授权，允许商用，不提供担保。如果修改程序并通过网络向用户提供服务，请留意第 13 条对提供对应源码的要求。[商业授权](COMMERCIAL.md) · [第三方声明](THIRD_PARTY_NOTICES.txt) · [品牌政策](TRADEMARK.md)

版权所有 © 2026 RelayMe Postmaster 贡献者。
