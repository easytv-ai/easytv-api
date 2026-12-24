<div align="center">

# EasyTV API

**[EasyTV](https://easytv.ai) 后端 —— 开源的 AI 短剧创作平台。**

[![CI](https://github.com/easytv-ai/easytv-api/actions/workflows/ci.yml/badge.svg)](https://github.com/easytv-ai/easytv-api/actions/workflows/ci.yml)
[![License: AGPL-3.0](https://img.shields.io/badge/License-AGPL--3.0-blue.svg)](LICENSE)
[![License: Commercial](https://img.shields.io/badge/License-Commercial-orange.svg)](COMMERCIAL-LICENSE.zh-CN.md)
[![Go](https://img.shields.io/github/go-mod/go-version/easytv-ai/easytv-api)](go.mod)
[![Release](https://img.shields.io/github/v/release/easytv-ai/easytv-api?include_prereleases&sort=semver)](https://github.com/easytv-ai/easytv-api/releases)
[![Docker](https://img.shields.io/badge/ghcr.io-easytv--api-2496ED?logo=docker&logoColor=white)](https://github.com/easytv-ai/easytv-api/pkgs/container/easytv-api)
[![PRs Welcome](https://img.shields.io/badge/PRs-welcome-brightgreen.svg)](CONTRIBUTING.md)

[English](README.md) · [简体中文](README.zh-CN.md) · [接口契约](API.md) · [官网](https://easytv.ai)

</div>

EasyTV 把一句话变成一部成片短剧：剧本、分镜、图像与视频生成、配音、字幕、合成，全部在节点画布上完成。这是一套可自托管的平台，接任何 OpenAI 兼容的模型网关。

本仓库是 Go 后端。创作台在 [`easytv-web`](https://github.com/easytv-ai/easytv-web)，运营后台在 [`easytv-manage`](https://github.com/easytv-ai/easytv-manage)。

## 功能

- **创作域** —— 项目、带版本历史与只读分享的画布、资产、生成任务、发布作品、技能（提示词模板）与提示词库。
- **AI 智能体** —— 剧本策划、分镜审片、一句话成片（分层生成 + 自动合成）。
- **任意模型，一个网关** —— 文本、图像、视频、音频模型统一经 OpenAI 兼容网关调用；每个模型的积分单价在后台维护。
- **媒体工具** —— 裁切、分割、抽帧、音画分离，以及带字幕 / BGM / 水印的合成，基于 `ffmpeg`。
- **社区** —— 公开信息流、关注、点赞、评论、榜单、举报与审核队列。
- **商业化** —— 会员计划、积分包、订单、微信支付与支付宝、发票、增长机制（邀请、签到、活动）、团队额度。
- **存储** —— 本地磁盘、阿里云 OSS、七牛，运行期切换。
- **运维** —— 可热更新的 setting 表、覆盖全部实体的管理接口、结构化日志、多节点的 worker 标签。

## 架构

```
easytv-web (Nuxt)  ─┐                      ┌─ MySQL 8  (GORM AutoMigrate)
                    ├─▶  easytv-api (Gin) ─┼─ Redis     (限流、验证码；可选)
easytv-manage (Nuxt)┘        │             ├─ 对象存储 (本地 / OSS / 七牛)
                             │             └─ ffmpeg / ffprobe
                             ▼
              OpenAI 兼容的模型网关（文本 · 图像 · 视频 · 音频）
```

客户端以 Bearer Token 加 `EasyTV-User` 头鉴权；CORS 回显请求来源，创作台与后台可以部署在任意域名。所有运行期可变的配置都在 `setting` 表，由后台编辑。

## 快速开始

### Docker Compose（推荐）

需要 Docker 24+ 与 Compose v2。

```bash
git clone https://github.com/easytv-ai/easytv-api.git
cd easytv-api
cp .env.example .env
# 编辑 .env：设置 ROOT_PASSWORD 与 CRYPTO_SECRET（openssl rand -hex 32）
docker compose up -d
curl http://localhost:8383/healthz
```

Compose 会拉取 `ghcr.io/easytv-ai/easytv-api:latest`，启动 MySQL 8.4、Redis 7 和监听 8383 的 API，上传文件与日志放在命名卷里。首次启动自动迁移数据库，并用 `ROOT_PASSWORD` 创建 `admin` 账号。

加上 `full` profile 可以把创作台、运营后台与代理商后台（同样是预构建镜像）一起拉起来：

```bash
docker compose --profile full up -d     # 创作台 :3005，运营后台 :3006，代理商后台 :3010
```

浏览器不是通过 localhost 访问容器时，在 `.env` 里设置 `PUBLIC_API_URL` / `PUBLIC_STUDIO_URL` / `PUBLIC_PARTNER_URL`（填浏览器能访问到的地址，不是 Compose 内部服务名）。想本地构建 API 镜像而不拉取，把 `docker-compose.yml` 里的 `build: .` 取消注释即可。

镜像提供 `linux/amd64` 与 `linux/arm64`，标签跟随版本（`1.2.3`、`1.2`、`1`），另有 `latest` 与 `main`。

### 源码运行

需要 Go 1.27+、MySQL 8.x（5.7.8+ 亦可）、可选的 Redis，以及 `PATH` 里的 `ffmpeg` / `ffprobe`。

```bash
mysql -u root -p -e "CREATE DATABASE IF NOT EXISTS easytv DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;"
cp .env.example .env            # 设置 SQL_DSN、ROOT_PASSWORD、CRYPTO_SECRET
go run . --port 8383
```

### 从零到第一条视频

用 `full` profile 起好之后：

1. **进后台配模型**：打开运营后台 `http://localhost:3006`，用 `admin` 和 `.env` 里的 `ROOT_PASSWORD` 登录。首页顶部的「开始使用」会带你走三步：填模型网关的地址与 Key → 拉取模型 → 勾选并导入定价。任何 OpenAI 兼容网关都可以。
2. **登录创作台**：打开 `http://localhost:3005`。中文界面用手机号 + 验证码登录；没有配置短信通道时验证码不会真发，而是打印在后端日志里：

   ```bash
   docker compose logs --tail=20 api | grep 联调模式
   ```

   英文界面（右上角切换语言）用邮箱注册 / 登录，邮箱验证码同样在日志里（靠 `.env.example` 自带的 `EMAIL_CODE_LOG=true`；正式上线前删掉它，并在运营后台「系统设置 → 短信与邮件」配好发信通道）。
3. **出第一条视频**：新建画布，加一个视频节点，写提示词，选模型，点生成。

本地磁盘存储（缺省）下要知道的两件事：

- 参考**图片**会随请求内联传给网关，不需要公网地址，单张上限 10 MB。
- 参考**视频 / 音频**不内联。要用它们，启用对象存储（OSS / 七牛），或把 `UPLOAD_BASE_URL` 配成网关能访问到的本站地址（形如 `https://你的域名/upload`）。

可选：`go run ./cmd/seed --env-file .env` 灌入演示内容。

## 配置

配置来自环境变量（从 `.env` 或 `--env-file` 指定的文件加载）和后台编辑的 `setting` 表。环境变量只在启动时读取一次；setting 表的改动无需重启。

### 必填

| 变量 | 说明 |
| --- | --- |
| `SQL_DSN` | MySQL DSN，如 `user:pass@tcp(127.0.0.1:3306)/easytv?charset=utf8mb4&parseTime=true&loc=Local` |
| `ROOT_PASSWORD` | 首个管理员（`ROOT_USERNAME`，默认 `admin`）的密码。系统无管理员且未设置时拒绝启动。 |
| `CRYPTO_SECRET` | 签名验证码与令牌的 HMAC 密钥，生产环境 ≥ 32 位随机字符。 |

### 常用

| 变量 | 默认 | 说明 |
| --- | --- | --- |
| `PORT` | `8383` | HTTP 端口（`--port` 参数优先） |
| `DEBUG` | `false` | 详细日志与 SQL 回显 |
| `REDIS_CONN_STRING` | – | Redis 地址；未设置时限流与验证码降级为内存模式 |
| `SQL_MAX_IDLE_CONNS` / `SQL_MAX_OPEN_CONNS` | `100` / `1000` | 连接池 |
| `UPLOAD_DIR` / `UPLOAD_MAX_MB` | `./upload` / – | 本地存储目录与单文件上限 |
| `FFMPEG_PATH` / `FFPROBE_PATH` | 读 `PATH` | 媒体工具二进制（setting `FFmpegPath` / `FFprobePath` 优先） |
| `WORKER_TAG` | – | 只处理带该标签的作业，多节点部署用 |
| `VERSION` | `1.0.0` | 对外报告的版本号 |

### 集成（全部可选）

| 领域 | 变量 / setting |
| --- | --- |
| 邮件（验证码与通知） | `EMAIL_VERIFICATION_ENABLED`、`EMAIL_CODE_LOG`、`EMAIL_PROVIDER`（`smtp` / `resend` / `cloudflare`）、`SMTP_FROM`、`SMTP_HOST`、`SMTP_PORT`、`SMTP_USER`、`SMTP_PASS`、`RESEND_API_KEY`、`CLOUDFLARE_EMAIL_ACCOUNT_ID`、`CLOUDFLARE_EMAIL_API_TOKEN`、`VERIFICATION_VALID_MINUTES`；也可以在运营后台改 |
| 短信验证码（SubMail） | `SMS_ENABLED`、`SUBMAIL_URL`、`SUBMAIL_APP_ID`、`SUBMAIL_APP_KEY`、`SUBMAIL_SIGN_TYPE`、`SMS_SIGNATURE` |
| 模型网关 | setting `EasyAPIGatewayBaseUrl`、`EasyAPIGatewayKey`、`EasyAPIGatewayEnabled`（后台 → 系统 → 网关）。模型清单与单价在 `model_price` 表。 |
| 阿里云 OSS | `OSS_BUCKET`、`OSS_ENDPOINT`、`OSS_ACCESS_KEY_ID`、`OSS_ACCESS_KEY_SECRET`、`OSS_BASE_URL`、`OSS_PREFIX`、`OSS_PUBLIC_READ` |
| 七牛 | setting `QiniuAccessKey`、`QiniuSecretKey`、`QiniuBucketName`、`QiniuDomain` |
| 支付 | `WECHATPAY_*`、`ALIPAY_APPID` 或对应 setting；`ServerAddress` setting 用于拼接回调地址 |
| 额度 | `FREE_CONCURRENT`、`FREE_STORAGE_GB` |

完整带注释的清单见 [`.env.example`](.env.example)。

## 部署

### 二进制 + systemd

可以从 [Releases](https://github.com/easytv-ai/easytv-api/releases) 下载预编译包（Linux / macOS / Windows，amd64 与 arm64），也可以自己编译：

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o easytv-api .
```

```ini
# /etc/systemd/system/easytv-api.service
[Unit]
Description=EasyTV API
After=network.target mysql.service

[Service]
User=easytv
WorkingDirectory=/opt/easytv-api
ExecStart=/opt/easytv-api/easytv-api --port 8383 --env-file /opt/easytv-api/.env
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
```

没有 systemd 的主机可用 `deploy.sh start|stop|restart|status [env 后缀]` 管理同一个二进制；`make package` 产出它需要的压缩包。

### 反向代理

```nginx
location /api/ {
    proxy_pass http://127.0.0.1:8383/;
    proxy_set_header Host $host;
    proxy_set_header X-Real-IP $remote_addr;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_read_timeout 300s;
    client_max_body_size 512m;
}
```

这是路径前缀为 `/api/` 的示例。独立 API 域名请核对实际匹配 `/user/asset/upload` 的 location 和前置 CDN。可用 `nginx -T` 在服务器本地确认生效配置，避免对外分享完整输出。

`proxy_read_timeout 300s` 约束两次读取上游响应之间的空闲时间。浏览器的 600 秒上传时限还包括发送文件，不能延长代理的等待时间。如果已收完请求体，转存对象存储期间持续 300 秒没有响应，仍可能收到 504。结合 `$request_length`、`$request_time`、`$upstream_response_time` 判断耗时位置。

`client_max_body_size 512m` 约束整个请求体（包含表单开销）。素材单文件默认 200 MB，Skill 导入上限 50 MB。耗时 AI 请求采用短请求轮询，发布时先更新 API，再更新前端，见 [异步请求约定](API.md#01-耗时-ai-操作可选异步模式)。

CORS 回显任意 `Origin` 并允许携带凭据。鉴权走 `Authorization` 头而非 Cookie，因此不会扩大 CSRF 面；如有合规要求可在代理层限制来源。

### 健康检查

进程开始服务后 `GET /healthz` 返回 `200 {"status":"ok"}`，Docker 镜像与 Compose 文件都用它做探针。

## 接口

- **鉴权**：`POST /user/login`（邮箱）或 `GET /sms/verification` + `POST /user/sms_login`（手机号），响应带 `access_token`。
- **所有需登录的请求**携带 `Authorization: Bearer <token>` 与 `EasyTV-User: <用户 id>`。`/admin/*` 还要求 role ≥ 10。
- **契约**：[`API.md`](API.md) 记录了全部实体、路由与状态机。先改契约，再改代码。

## 开发

```bash
make hooks        # 推送前钩子：gofmt + go vet + go test
make check        # go vet + go test
go test -race ./...
```

```
cmd/          seed、migrate-assets、backfill-*、purge-user 等工具
common/       env、redis、响应、哈希、验证码
constant/     共享枚举
controller/   HTTP 处理（用户侧 / 管理侧）
logger/       结构化日志
middleware/   鉴权、限流、CORS、请求日志
model/        GORM 实体与迁移
oauth/        OAuth Provider 注册表
router/       路由表（api-router 用户侧，admin-router 管理侧）
service/      业务逻辑：智能体、合成、计费、存储、模型供应商
setting/      setting 表的类型化访问
tests/        HTTP 级冒烟测试（sqlmock）
```

每次推送 CI 都会跑 gofmt、`go vet`、带 race 的测试与 `govulncheck`；打 `vX.Y.Z` 标签会用 GoReleaser 发布二进制并把多架构镜像推到 GHCR。

工作流程与提交规范见 [CONTRIBUTING.md](CONTRIBUTING.md)，漏洞报告见 [SECURITY.md](SECURITY.md)，提问渠道见 [SUPPORT.md](SUPPORT.md)，变更记录见 [CHANGELOG.md](CHANGELOG.md)。

## 相关项目

| 仓库 | 说明 |
| --- | --- |
| [easytv-web](https://github.com/easytv-ai/easytv-web) | 创作台：画布、导演台、一句话成片 |
| [easytv-manage](https://github.com/easytv-ai/easytv-manage) | 运营后台：用户、作品、审核、计费、设置 |
| [easytv-website](https://github.com/easytv-ai/easytv-website) | 项目官网 |

## 开源协议

EasyTV API 采用 **AGPL + 商业** 双许可：

| 你想… | 用这份 |
| --- | --- |
| 学习、修改或自建部署，并遵守 AGPL-3.0（把修改版作为网络服务提供给他人时，须公开对应源代码） | [GNU Affero GPL v3.0](LICENSE) |
| 做闭源产品，或以 SaaS / 白标托管修改版，且**不想**承担上述 AGPL 义务 | [商业许可协议](COMMERCIAL-LICENSE.zh-CN.md) |

仓库里的商业条款是模板，双方签署订单后才生效。写信到
[leida@easyapi.com](mailto:leida@easyapi.com)，主题加 `[LICENSE] easytv-api`。
[English terms](COMMERCIAL-LICENSE.md) 是准据文本。

用户、支付与对象存储模块的结构参考了上游开源项目，项目名称与各自的协议见 [NOTICE](NOTICE)。再分发时请保留该文件。商业许可**不能**改变这些部分。
