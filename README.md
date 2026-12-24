<div align="center">

# EasyTV API

**Backend of [EasyTV](https://easytv.ai) — the open-source AI short-drama studio.**

[![CI](https://github.com/easytv-ai/easytv-api/actions/workflows/ci.yml/badge.svg)](https://github.com/easytv-ai/easytv-api/actions/workflows/ci.yml)
[![License: AGPL-3.0](https://img.shields.io/badge/License-AGPL--3.0-blue.svg)](LICENSE)
[![License: Commercial](https://img.shields.io/badge/License-Commercial-orange.svg)](COMMERCIAL-LICENSE.md)
[![Go](https://img.shields.io/github/go-mod/go-version/easytv-ai/easytv-api)](go.mod)
[![Release](https://img.shields.io/github/v/release/easytv-ai/easytv-api?include_prereleases&sort=semver)](https://github.com/easytv-ai/easytv-api/releases)
[![Docker](https://img.shields.io/badge/ghcr.io-easytv--api-2496ED?logo=docker&logoColor=white)](https://github.com/easytv-ai/easytv-api/pkgs/container/easytv-api)
[![PRs Welcome](https://img.shields.io/badge/PRs-welcome-brightgreen.svg)](CONTRIBUTING.md)

[English](README.md) · [简体中文](README.zh-CN.md) · [API contract](API.md) · [Website](https://easytv.ai)

</div>

EasyTV turns a one-line idea into a finished short drama: script, storyboard,
image and video generation, voice, subtitles and final compose, all on a
node-based canvas. It is a self-hostable platform that plugs into any
OpenAI-compatible model gateway.

This repository is the Go backend. The creator studio lives in
[`easytv-web`](https://github.com/easytv-ai/easytv-web) and the admin console in
[`easytv-manage`](https://github.com/easytv-ai/easytv-manage).

## Features

- **Creation domain** — projects, canvases with version history and read-only
  sharing, assets, generation tasks, published works, skills (prompt templates)
  and a prompt library.
- **AI agent** — screenplay planning, storyboard review, one-sentence-to-film
  pipeline with layered generation and automatic compose.
- **Any model, one gateway** — text, image, video and audio models are called
  through an OpenAI-compatible gateway; pricing is managed per model in the
  admin console.
- **Media tools** — trim, split, extract frames, separate audio and compose
  with subtitles / BGM / watermark, powered by `ffmpeg`.
- **Community** — public feed, follows, likes, comments, rankings, reports and
  moderation queues.
- **Monetisation** — membership plans, point packs, orders, WeChat Pay and
  Alipay, invoices, growth mechanics (invites, check-ins, campaigns), teams with
  quotas.
- **Storage** — local disk, Aliyun OSS or Qiniu, switchable at runtime.
- **Operations** — hot-reloadable settings table, admin APIs for every entity,
  structured logs, worker tags for multi-node deployments.

## Architecture

```
easytv-web (Nuxt)  ─┐                      ┌─ MySQL 8  (GORM AutoMigrate)
                    ├─▶  easytv-api (Gin) ─┼─ Redis     (rate limit, codes; optional)
easytv-manage (Nuxt)┘        │             ├─ Object storage (local / OSS / Qiniu)
                             │             └─ ffmpeg / ffprobe
                             ▼
              OpenAI-compatible model gateway (text · image · video · audio)
```

Clients authenticate with a bearer token plus an `EasyTV-User` header; CORS
reflects the request origin so the studio and console can be served from any
domain. Everything configurable at runtime lives in the `setting` table and is
edited from the admin console.

## Quick Start

### Docker Compose (recommended)

Requires Docker 24+ with Compose v2.

```bash
git clone https://github.com/easytv-ai/easytv-api.git
cd easytv-api
cp .env.example .env
# edit .env: set ROOT_PASSWORD and CRYPTO_SECRET (openssl rand -hex 32)
docker compose up -d
curl http://localhost:8383/healthz
```

Compose pulls `ghcr.io/easytv-ai/easytv-api:latest` and starts MySQL 8.4,
Redis 7 and the API on port 8383. Uploads and logs persist in named volumes.
The first start runs the database migration and creates the `admin` user with
`ROOT_PASSWORD`.

Add the studio, the admin console and the partner console (also pre-built
images) with the `full` profile:

```bash
docker compose --profile full up -d     # studio :3005, admin console :3006, partner console :3010
```

Set `PUBLIC_API_URL` / `PUBLIC_STUDIO_URL` / `PUBLIC_PARTNER_URL` in `.env`
when the browser reaches the containers through another hostname (use
addresses the browser can reach, not compose service names). To build the API image locally
instead of pulling it, uncomment `build: .` in `docker-compose.yml`.

Images are published for `linux/amd64` and `linux/arm64`; tags follow releases
(`1.2.3`, `1.2`, `1`) plus `latest` and `main`.

### From source

Requires Go 1.27+, MySQL 8.x (5.7.8+ works), optional Redis, and
`ffmpeg`/`ffprobe` on `PATH`.

```bash
mysql -u root -p -e "CREATE DATABASE IF NOT EXISTS easytv DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;"
cp .env.example .env            # set SQL_DSN, ROOT_PASSWORD, CRYPTO_SECRET
go run . --port 8383
```

### From zero to your first video

With the `full` profile running:

1. **Set up models in the console.** Open the admin console at
   `http://localhost:3006` and sign in as `admin` with the `ROOT_PASSWORD` from
   `.env`. The **Get started** card at the top of the dashboard walks you through
   three steps: enter your model gateway URL and key, fetch the model list, then
   pick models and import pricing. Any OpenAI-compatible gateway works.
2. **Sign in to the studio.** Open `http://localhost:3005`. The Chinese UI signs
   in with a phone number and SMS code; the English UI (language switch, top
   right) uses email. Without an SMS / email provider configured, codes are not
   sent — they are printed to the API log (email codes only while
   `EMAIL_CODE_LOG=true`, which `.env.example` ships with; remove it before going
   live and set up sending under System settings → SMS & Email in the back office):

   ```bash
   docker compose logs --tail=20 api | grep 联调模式
   ```

3. **Generate.** Create a canvas, add a video node, write a prompt, pick a model
   and hit generate.

Two things to know about the default local-disk storage:

- Reference **images** are inlined into the gateway request, so no public URL is
  needed (10 MB per image).
- Reference **videos / audio** are not inlined. To use them, enable object
  storage (OSS / Qiniu) or set `UPLOAD_BASE_URL` to an address of this server the
  gateway can reach (e.g. `https://your-domain/upload`).

Optional: seed demo content with `go run ./cmd/seed --env-file .env`.

## Configuration

Settings come from environment variables (loaded from `.env`, or the file
passed with `--env-file`) and from the `setting` table edited in the admin
console. Environment variables are read once at start; table settings reload
without restart.

### Required

| Variable | Description |
| --- | --- |
| `SQL_DSN` | MySQL DSN, e.g. `user:pass@tcp(127.0.0.1:3306)/easytv?charset=utf8mb4&parseTime=true&loc=Local` |
| `ROOT_PASSWORD` | Password for the first admin (`ROOT_USERNAME`, default `admin`). Startup refuses to run without it when no admin exists. |
| `CRYPTO_SECRET` | HMAC secret for signed codes and tokens. ≥ 32 random chars in production. |

### Common

| Variable | Default | Description |
| --- | --- | --- |
| `PORT` | `8383` | HTTP port (`--port` flag overrides) |
| `DEBUG` | `false` | Verbose logging and SQL echo |
| `REDIS_CONN_STRING` | – | Redis URL; falls back to in-memory rate limiting and codes when unset |
| `SQL_MAX_IDLE_CONNS` / `SQL_MAX_OPEN_CONNS` | `100` / `1000` | Connection pool |
| `UPLOAD_DIR` / `UPLOAD_MAX_MB` | `./upload` / – | Local storage directory and per-file limit |
| `FFMPEG_PATH` / `FFPROBE_PATH` | from `PATH` | Media tool binaries (settings `FFmpegPath` / `FFprobePath` take precedence) |
| `WORKER_TAG` | – | Only process jobs tagged with this value; useful for multi-node deployments |
| `VERSION` | `1.0.0` | Reported version string |

### Integrations (all optional)

| Area | Variables / settings |
| --- | --- |
| Email (codes and notifications) | `EMAIL_VERIFICATION_ENABLED`, `EMAIL_CODE_LOG`, `EMAIL_PROVIDER` (`smtp` / `resend` / `cloudflare`), `SMTP_FROM`, `SMTP_HOST`, `SMTP_PORT`, `SMTP_USER`, `SMTP_PASS`, `RESEND_API_KEY`, `CLOUDFLARE_EMAIL_ACCOUNT_ID`, `CLOUDFLARE_EMAIL_API_TOKEN`, `VERIFICATION_VALID_MINUTES` — also editable in the back office |
| SMS codes (SubMail) | `SMS_ENABLED`, `SUBMAIL_URL`, `SUBMAIL_APP_ID`, `SUBMAIL_APP_KEY`, `SUBMAIL_SIGN_TYPE`, `SMS_SIGNATURE` |
| Model gateway | Settings `EasyAPIGatewayBaseUrl`, `EasyAPIGatewayKey`, `EasyAPIGatewayEnabled` (admin → System → Gateway). Model list and prices live in `model_price`. |
| Aliyun OSS | `OSS_BUCKET`, `OSS_ENDPOINT`, `OSS_ACCESS_KEY_ID`, `OSS_ACCESS_KEY_SECRET`, `OSS_BASE_URL`, `OSS_PREFIX`, `OSS_PUBLIC_READ` |
| Qiniu | Settings `QiniuAccessKey`, `QiniuSecretKey`, `QiniuBucketName`, `QiniuDomain` |
| Payments | `WECHATPAY_*`, `ALIPAY_APPID` or the equivalent settings; `ServerAddress` setting builds callback URLs |
| Quotas | `FREE_CONCURRENT`, `FREE_STORAGE_GB` |

See [`.env.example`](.env.example) for the full annotated list.

## Deployment

### Binary + systemd

Download a pre-built archive from the
[Releases](https://github.com/easytv-ai/easytv-api/releases) page (Linux, macOS,
Windows; amd64 and arm64) or build it yourself:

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

`deploy.sh start|stop|restart|status [env-suffix]` wraps the same binary for
hosts without systemd; `make package` produces the tarball it expects.

### Reverse proxy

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

This example assumes an `/api/` prefix. For a dedicated API domain, verify which location handles `/user/asset/upload` and check any CDN limits. Inspect `nginx -T` locally and keep the full output private.

`proxy_read_timeout 300s` limits the gap between reads from upstream. The browser allows 600 seconds including the file transfer. A silent storage transfer lasting 300 seconds after the proxy forwards the body can still cause a 504. Compare `$request_length`, `$request_time` and `$upstream_response_time` to locate the delay.

`client_max_body_size 512m` applies to the whole request including multipart overhead. The API defaults to 200 MB per asset on the proxy-upload path and limits Skill packages to 50 MB. Files above ~64 MB are uploaded in parts directly to OSS (`UPLOAD_DIRECT_MAX_MB`, default 2048) and do not pass through this nginx body limit. Deploy the API before the web client to enable polling for long AI operations (see API.md section 0.1).

CORS reflects any `Origin` and allows credentials. Authentication uses the
`Authorization` header rather than cookies, so this does not widen the CSRF
surface; restrict origins at the proxy if your policy requires it.

### Health check

`GET /healthz` returns `200 {"status":"ok"}` once the process is serving. The
Docker image and Compose file use it.

## API

- **Authentication**: `POST /user/login` (email) or `GET /sms/verification` +
  `POST /user/sms_login` (phone). Responses carry `access_token`.
- **Every authenticated request** sends `Authorization: Bearer <token>` and
  `EasyTV-User: <user id>`. Admin routes under `/admin/*` additionally require
  role ≥ 10.
- **Contract**: [`API.md`](API.md) documents every entity, route and state
  machine (Chinese). Change the contract first, then the code.

## Development

```bash
make hooks        # pre-push: gofmt + go vet + go test
make check        # go vet + go test
go test -race ./...
```

```
cmd/          seed, migrate-assets, backfill-*, purge-user utilities
common/       env, redis, responses, hashing, codes
constant/     shared enums
controller/   HTTP handlers (user / admin)
logger/       structured logging
middleware/   auth, rate limit, CORS, request log
model/        GORM entities and migrations
oauth/        OAuth provider registry
router/       route tables (api-router user side, admin-router admin side)
service/      business logic: agent, compose, billing, storage, providers
setting/      typed accessors for the settings table
tests/        HTTP-level smoke tests (sqlmock)
```

CI runs gofmt, `go vet`, the race-enabled test suite and `govulncheck` on every
push. Tagging `vX.Y.Z` publishes binaries with GoReleaser and multi-arch images
to GHCR.

See [CONTRIBUTING.md](CONTRIBUTING.md) for the workflow and commit
conventions, [SECURITY.md](SECURITY.md) for reporting vulnerabilities,
[SUPPORT.md](SUPPORT.md) for where to ask questions and
[CHANGELOG.md](CHANGELOG.md) for release notes.

## Related Projects

| Repository | Description |
| --- | --- |
| [easytv-web](https://github.com/easytv-ai/easytv-web) | Creator studio: canvas, director stage, one-sentence-to-film |
| [easytv-manage](https://github.com/easytv-ai/easytv-manage) | Admin console: users, works, moderation, billing, settings |
| [easytv-website](https://github.com/easytv-ai/easytv-website) | Project website |

## License

EasyTV API is **dual-licensed**:

| You want to… | Use |
| --- | --- |
| Study, modify, or self-host and you will follow AGPL-3.0 (including publishing corresponding source if you offer a modified version as a network service) | [GNU Affero GPL v3.0](LICENSE) |
| Ship a closed-source product, or host a modified version as SaaS / white-label **without** those AGPL obligations | [Commercial License](COMMERCIAL-LICENSE.md) |

The commercial terms in the repo are a template. They apply only after you and
the EasyTV copyright holders sign an Order. Write to
[leida@easyapi.com](mailto:leida@easyapi.com) with `[LICENSE] easytv-api` in
the subject. [简体中文译本](COMMERCIAL-LICENSE.zh-CN.md) is provided for
convenience; the English text governs.

Parts of the user, payment and object-storage modules follow the structure of
upstream open-source projects. They are listed, with their licenses, in
[NOTICE](NOTICE). Keep that file when redistributing. A commercial license
does **not** relicense those parts.
