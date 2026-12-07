# Fork 说明

本仓库是 [mautrix/linkedin](https://github.com/mautrix/linkedin) 的**私有 fork**，
用于 Geeksend 的 LinkedIn 自动化能力（会话、关系、媒体）。

> 为什么不改 `README.md`：上游也在改它，每次 rebase 都会冲突。
> 本文件是独立新增的，不会与上游产生交叉。

## 远程

| 项 | 值 |
|---|---|
| 上游仓库 | https://github.com/mautrix/linkedin（只读） |
| 上游远程名 | `upstream`（只 fetch，不 push） |
| 跟踪分支 | `main` |
| 本 fork 推送目标 | `origin` → `https://github.com/lishelun/mautrix-linkedin.git` |
| 内网镜像（可选） | `xc` → `http://gitea.xc.mengdie.com/jkd/mautrix-linkedin.git` |

`branch.main.remote` 已指向 `origin`，`git push` 默认推 GitHub；内网镜像需显式 `git push xc main`。

## 本 fork 的改动（7 个提交）

| 提交 | 内容 | 是否改上游文件 |
|---|---|---|
| `aba29a0` | 登录请求走环境代理；5xx 也读响应体 | ✅ `login_password.go`、`request.go` |
| `693e538` | uTLS 伪装 Chrome TLS 指纹 + cookie 会话预热 | ✅ `client.go`、`login.go` + 新增 2 文件 |
| `2de5372` | 关系与内容 provisioning 接口 | ✅ `connector.go` + 新增 4 文件 |
| `018212b` | 图片/视频消息修复 | ✅ `messages.go`、`media.go`、`handlematrix.go` |
| `c6e34ce` | `/in/<slug>` 解析为 member id | ✅ `invitations.go` + 新增 `profiles.go` |
| `f6d0110` | 公司页解析（发消息标注未验证） | 新增 `companies.go` |
| `65663b2` | 登录流程调试：reCAPTCHA 处理 + checkpoint 增强 | ✅ `login_password.go`、`login_checkpoint.go` + 新增 `recaptcha.go` |

**新增文件**（不会冲突）：
```
pkg/linkedingo/utls_transport.go    uTLS Transport（含代理 CONNECT）
pkg/linkedingo/session.go           WarmUpSession
pkg/linkedingo/invitations.go       关系接口
pkg/linkedingo/content.go           内容接口
pkg/linkedingo/profiles.go          /in 与 /company 解析
pkg/linkedingo/companies.go         公司页消息（未验证）
pkg/connector/invitations.go        provisioning 路由
pkg/connector/content.go            provisioning 路由
```

**上游已合并、本 fork 未保留**：`#143 单引号 rehydration`（上游版本更完整，含
`unicode/utf16` 支持，rebase 时已丢弃本地副本）。

## omni 接入增量（2026-12-07，纯新增，便于 rebase）

Geeksend omni 网关需要「一个进程托管多个 LinkedIn 账号、每人独立出口 IP」，
而 upstream 的 transport 只读环境变量代理。为此新增了两个 API，**不替换任何
上游方法**（唯一的侵入是把 `dialDirectOrViaProxy` 的函数体抽成带参数的
`dialOrViaProxy`，原函数签名与行为完全不变，降为一行包装）：

| 位置 | 新增 | 用途 |
|---|---|---|
| `pkg/linkedingo/utls_transport.go` | `NewChromeTransportWithProxy(proxyURL *url.URL)` | 固定出口代理的 Chrome 指纹 transport（DialTLSContext 自己发 CONNECT，绕不过去） |
| `pkg/linkedingo/client.go` | `Client.SetProxyURL(raw string) error` | 按账号切换出口 IP（多账号隔离） |
| `pkg/linkedingo/client.go` | `Client.SetSelfURN(urn URN)` | cookie 登录是「先建 client 才能问我是谁」，拿到 /me 后回填 mailboxUrn 依赖的字段 |
| `pkg/linkedingo/captcha.go`（新文件） | `TwoCaptchaSolver` / `NewTwoCaptchaSolver` / `DefaultLinkedInRecaptchaSitekey` | 2captcha **任务版 API** 的公开实现：`connector/recaptcha.go` 里那份是私有的，omni 复用不到；且 LinkedIn 的 sitekey 是 JS 注入的，必须有个稳定兜底常量 |

**合并策略**：三处都是新增，rebase 冲突面只有 `client.go` 的 import 块和文末
方法插入点；`utls_transport.go` 是纯追加。上游若重构 transport，只需把
`SetProxyURL` 的实现改成调用上游新的注入点即可。

## 同步上游

```bash
git fetch upstream
git rebase upstream/main
```

改动集中在上述文件，rebase 历史成功率较高（2026-12-03 一次 rebase 零冲突）。

## 商业化方向

目标是把协议层包装成开放 API 服务（对标 unipile）：账号池、消息收发、关系管理、
Webhook 事件推送。

**架构原则**：本仓库只做协议适配，尽量少改上游文件；商业化逻辑（多租户、鉴权、
计费、队列）放在独立服务仓库，通过 Go module `replace` 引用本项目。

## 已知限制

| 能力 | 状态 |
|---|---|
| 登录（账密 / 一个 li_at） | ✅ 已验证 3 个账号 |
| 关系（发/收/拒/接/撤/好友列表） | ✅ 全部实测 |
| 消息（文本/文件/图片/视频） | ✅ 双向实测 |
| 发布（帖/视频帖/文章） | ❌ 网页走 SDUI，请求体不含实际内容，必须用浏览器 |
| 公司页首条消息 | ❌ 卡在 pageMailbox 无法获取，需网页建一次会话 |

## 运行要点

- **必须走代理**才能访问 LinkedIn（`HTTPS_PROXY`），代码里已处理
- **必须用 uTLS**：Go 原生 TLS 会导致注入的会话被判定为劫持（403）
- `MAUTRIX_LINKEDIN_UTLS=0` 可退回原生 crypto/tls，仅用于对比排查
- 每个 `li_at` 不能双端并发使用（会互相踢下线）
