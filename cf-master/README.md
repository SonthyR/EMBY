# 云渡 · Cloudflare Workers 主控版（`cf-master`）

[![Deploy to Cloudflare](https://deploy.workers.cloudflare.com/button)](https://deploy.workers.cloudflare.com/?url=https://github.com/SonthyR/EMBY)

> 点击上方橙色按钮，Cloudflare 会自动为你创建并绑定 D1 数据库，25 秒一键部署完成；部署后只需在 Worker **Settings → Variables and Secrets** 添加一个 16 位以上随机密钥 `JWT_SECRET` 即可打开初始化！

把云渡主控完整部署到 **Cloudflare Workers + D1**（0 VPS 主控成本、自带全球 HTTPS、永不“进小黑屋”），并**从架构层面强制所有 Emby 站点与弹幕源走你的 Go 从机节点（同源单 IP `edge_full`）**：

- **零 CF IP 泄露**：主控彻底禁止直连源站，所有控制面 API 均经 AES-256-GCM 加密隧道走绑定从机 `/_yundu/egress`；从机离线严格 Fail-Closed 返回 `503`。
- **零视频流量过 CF**：播放视频流（`/Videos/*`）由 Worker 签发 `307` 票据直跳从机 `/_yundu/p/`（或直连 115/CDN），既不撞 CF 条款也不受 CF 限速。
- **免费版 94%+ 冗余**：
  - 从机自适应低频心跳：空闲 **5 分钟**一次、播放 **60 秒**一次（5 台从机每天仅 ~1,500 次请求）；
  - 远程升级、三网探测、立即保活、踢设备由 CF 主控直推从机 `POST /_yundu/ctrl`，不等心跳毫秒生效；
  - 10 分钟真实拉流保活下沉到从机本地执行，真人播放打到从机时 **0ms 本地抢占让路**；
  - Telegram 机器人使用 **Webhook 模式**（零轮询消耗）；
  - 使用 Cloudflare 原生 `request.cf.asn` 识别电信 / 联通 / 移动 / 海外代理，无需 IP2Region 离线库；
  - 首次访问自动初始化 D1 表结构，无需手动迁移 SQL。

---

## 一、快速部署（两种方式任选）

### 方式 A：GitHub 网页一键部署（免本地装 Node，后续点一下即可更新）
1. 在 Cloudflare 控制台新建一个空 D1 数据库（如 `yundu-cf`），记下 **Database ID**。
2. 在你的 GitHub 仓库 **Settings → Secrets and variables → Actions** 添加 3 个 Secret：
   - `CLOUDFLARE_API_TOKEN`（需含 Workers Scripts: Edit、D1: Edit 权限）
   - `CLOUDFLARE_ACCOUNT_ID`
   - `CLOUDFLARE_D1_DATABASE_ID`
3. 打开 GitHub 仓库 **Actions → Deploy CF Master → Run workflow**，20 秒自动部署上线。
4. 在 Cloudflare Worker 设置中添加密钥 `JWT_SECRET`（至少 16 位随机字符串），打开域名即可自动建表并初始化管理员。

### 方式 B：本地 CLI 部署（5 分钟上线）

#### 1. 构建前端（或直接使用仓库已构建好的 `web/static/app`）
```bash
cd ui && npm ci && npm run build
```

### 2. 创建 D1 数据库并配置 `wrangler.toml`
```bash
cd cf-master
cp wrangler.toml.example wrangler.toml
npx wrangler d1 create yundu-cf
```
把输出的 `database_id` 填入 `cf-master/wrangler.toml` 中的 `REPLACE_WITH_YOUR_D1_DATABASE_ID`。

### 3. 设置加密密钥并部署
```bash
# 必填：至少 16 位随机字符串（用于 JWT 与加密保存源站密码/从机密钥）
npx wrangler secret put JWT_SECRET

# 可选：首次初始化管理员的校验令牌
npx wrangler secret put SETUP_TOKEN

# 可选：Telegram Webhook 校验密钥
npx wrangler secret put TG_WEBHOOK_SECRET

# 一键部署（自动打包 ../web/static/app Vue 面板与 Worker）
npx wrangler deploy
```
部署完成后直接打开 Worker 域名，首次访问会自动创建全部 D1 表并进入管理员初始化页。

---

## 二、接入 Go 从机（`v1.11.0+`）

在面板「节点管理 → 添加从机」中创建从机后，直接复制生成的一键安装命令到你的 VPS（DMIT / JPCO / 任意小鸡）执行即可，命令已自动附带低频心跳参数：

```bash
curl -fsSL https://raw.githubusercontent.com/SonthyR/EMBY/master/install.sh | bash -s -- agent \
  --master https://你的CF主控域名 \
  --id 1 \
  --token <自动生成的密钥> \
  --port 19090 \
  --heartbeat-idle 300s \
  --heartbeat-active 60s
```

> 同一份 `meridian` 二进制既兼容传统 Go 主控（默认 5 秒心跳），也兼容 CF 主控（自动接受服务端下发的 `300s/60s` 自适应心跳与 `/_yundu/ctrl` 推送指令）。

---

## 三、CF SaaS 优选域名配置指南（让国内打开片库也丝滑）

### 方案 1：双域名 SaaS 优选（最稳、支持三网分线路）
1. **准备两个域名**：
   - 域名 A（托管在 Cloudflare，随便便宜域）：开通 **Cloudflare for SaaS**（免费 100 个自定义主机名，绑卡/PayPal 验证不扣费）。
   - 域名 B（托管在阿里云 DNS / 腾讯云 DNSPod / 华为云 DNS）：真正填进播放器与面板的访问域名，如 `emby.example.com`。
2. **域名 A（CF 后台）**：
   - 添加橙云记录 `origin.domainA.com` → `AAAA` `100::`。
   - **Workers Routes** 添加路由 `emby.example.com/*` 指向 `yundu-cf-master`。
   - **SSL/TLS → 自定义主机名**：回退源填 `origin.domainA.com`，添加自定义主机名 `emby.example.com` 并按提示在域名 B 完成 TXT 验证。
3. **域名 B（国内 DNS）**：
   - 将 `emby.example.com` 按电信 / 联通 / 移动分线路 CNAME 指向你的优选域名（或配合 CloudflareST 自动更新）。

### 方案 2：单域名省事法
1. 在 Worker 的 **Domains & Routes** 添加路由 `emby.yourdomain.com/*` 指向本 Worker。
2. 在 CF DNS 中添加 `emby` 的 CNAME 记录指向社区优选 SaaS 域名，并**关闭小黄云（仅 DNS）**。

---

## 四、本地零依赖测试

无需 Cloudflare 账号，使用 Node.js 22+ 原生内存 SQLite 模拟 D1 运行全套测试：

```bash
cd cf-master
npm test
```
