# 邮箱服务器没有 25 端口，怎么收发邮件？

仅有出站 HTTPS 时可选 [R2 主动拉取](../deploy/cloudflare/PULL.md)。

[项目首页](../README.zh-CN.md) · [English](mail-routing.md)

先分清两个方向。**入站 TCP 25** 决定外部邮件服务器能否直接把信送到你的公网入口；**出站 TCP 25** 决定一台机器能否直接连接其他域的邮件服务器。两项限制可以单独存在。Postmaster 本身既不监听公网 SMTP 25，也不直投外部 MX，所以不必为每台存储邮件的机器申请开放 25。

## 有一台能接收入站 25 的服务器

假设你运营两个域名，办公室和家里各有一台没有公网 IP 的服务器。可以让两个域的 MX 都指向同一台公网邮件服务器，由它按 SMTP 信封收件人的域名选择唯一投递目标，再校验具体邮箱：

```text
                      ┌─ sales@example.com  → 办公室 Postmaster → IMAPS
互联网 → mx.example.net:25
                      └─ hello@example.org  → 家里的 Postmaster → IMAPS
```

一个入口可以服务多个域名和多个本地实例。**共享的是收信入口，不是邮箱数据卷或登录凭据。** 这也意味着入口停机会同时影响两个域；重要业务要另做冗余。

### 路径 A：兼容的 RelayMe Gateway（已有客户端支持）

1. 在公网侧配置接收域、有效收件人和目标实例。每台 Postmaster 使用独立身份注册，准备匹配的 LMTP 证书。
2. 在内网启用 `PM_MODE=tunnel`。Postmaster 主动向 Gateway 建立 WSS 连接，Gateway 通过隧道投递邮件。本地不需要公网 IP、路由器入站映射或公开 LMTP。
3. 先用测试子域验证全链路，再切换正式 MX。隧道不代理员工的 IMAP/SMTP 登录。注册与证书步骤见[部署手册](operations.zh-CN.md)。

本仓库不提供 Gateway 服务端。仅设置 `PM_MODE=tunnel` 不能让任意 SMTP 服务器变成兼容网关。

### 路径 B：自建收件中继（使用已有接口，需自行配置上游）

你可以自行运行公网 SMTP 服务，负责收件人校验、反垃圾、持久化排队和重试。通过 VPN 或其他受保护的私网，将邮件交给 `PM_MODE=direct` 的 Postmaster。这条**入站**路径不需要 RelayMe 账号。

- 上游必须能在连接开始时就建立 TLS，再用 LMTP 投递；仅支持 SMTP 或 LMTP STARTTLS 的上游需要额外适配。**不能把公网 25 直接映射到 10024。**
- 默认 LMTP 仅监听进程所在网络空间的 `127.0.0.1:10024`。跨机时需配置 `PM_LMTP` 和 `PM_GATEWAY_IP`，仅在私网接口发布端口，防火墙只允许可信中继，并让中继校验证书。直连 LMTP 不验证发件端密码。
- 只接收已配置域名和收件人，不允许任意转发。按信封地址而不是邮件头 `To` 路由，否则密送可能投错邮箱。对临时失败保留队列并重试，对永久失败单独处理。

这里描述的是接口要求，不是已验证的第三方中继安装包。自建中继不提供 RelayMe 的注册、反向隧道或外发接口。

## 没有任何可用的公网 25 入口

**本地预览，尚未通过公网验收：** 由 Cloudflare Email Routing 等服务接收互联网邮件，再把原始邮件和信封地址交给自己的投递服务。例如：

[独立 HTTPS 接收器、配置与测试样本](ingress-v1.md)（英文，可本地联调）。

```text
Cloudflare Email Routing → Email Worker → 经认证的 HTTPS 接口
    → 持久化队列 → 私网隐式 TLS LMTP → Postmaster
```

Cloudflare 的 `email()` 事件可提供 `from`、`to` 和 `raw`。`cmd/ingress` 已实现接收端，[Worker 和隧道示例](../deploy/cloudflare/README.md)仍待真实测试域验收；现有管理 API 不是收信接口。普通 DNS 代理或网络隧道也不能单独代替收信服务。其他能提供原始 MIME 和信封地址的邮件服务可以沿用同一思路。

适配时需要校验请求来源和收件域、防止请求重放、持久化成功后再确认接收，并验证上游失败重试、重复投递和大小限制。第三方会处理邮件内容，实际大小上限取整条链路中的最低值。切换前先核对原有 MX，避免影响现有邮箱。

参考：[Cloudflare Email Service](https://developers.cloudflare.com/email-service/) · [Email Worker 事件字段](https://developers.cloudflare.com/email-service/api/route-emails/email-handler/)

## 只能出站访问 HTTPS，可以发信吗？

已注册时，邮件客户端通过 465 或 587 将信提交到 Postmaster，Postmaster 通过 HTTPS 交给兼容 Gateway。最终外发由上游负责，本机无需出站 25。若上游也不能直投，则另需可用的外发中继。**收信成功不代表能发信。** 也可[自选 SMTP 中继](smtp-relay.md)，无需 Gateway 注册，但必须允许到上游 SMTP 端口的出站连接，仅有 HTTPS 不够。两条路径均未配置时返回 `451`。

## 开发路线：同一套域名规则，两种部署方式

以下为计划，不是当前可用的配置。`direct` 和 `tunnel` 决定邮件**怎样到达邮箱**，SMTP 和 Cloudflare 决定邮件**从哪里进入**。不新增 `PM_MODE=cloudflare`，也不要求每个域名单独部署一台 Gateway。

1. **开源独立收件。** 在真实测试域验证 Email Worker、带鉴权的接收适配器和部署示例。Worker 将原始 MIME 和信封地址交给可达的 HTTPS 接口，持久化后通过私网 LMTP 投递。只有内网设备时，需另设受保护的 HTTPS 入口或隧道；只暴露接收接口，不公开管理页面。此路径不要求 RelayMe 注册。
2. **开源独立发件。** 允许管理员显式选择自己的 SMTP 中继。按已认证邮箱限制发件人，验证上游 TLS，失败时不偷偷切换到托管服务。验收时用未注册的全新实例完成外部来信、附件读取和回信。
3. **托管 Gateway 多入口。** 例如 `example.com` 的 MX 指向传统 SMTP 入口，`example.org` 的 MX 指向 Cloudflare，由 Worker 提交给 Gateway。两者复用收件人校验、持久队列、按域名路由和离线补投。切换入口不需要搬迁邮箱。其他邮件服务商的适配放在这两条路径验证之后。

## 切换 MX 前的最小验收

用测试域分别验证：正常邮件和密送均进入正确邮箱；未知地址被拒绝；断开一台本地实例后另一台仍能收信，恢复后队列能补投；最后单独发一封外部邮件并在对端核对原文和附件。不要把网关入队回执当作对方收到的证明。
