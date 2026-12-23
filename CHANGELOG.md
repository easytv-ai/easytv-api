# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- 技能草稿、待审、线上版本分别保护示例图，送审和审批时复核素材归属。作品公开过程和做同款保存快照。项目移动支持依赖预览及事务复核。
- 增加空间用量核对、后台异常清单与[离线盘点](docs/asset-inventory.md)。新付费任务保存原始成员关系、账期及技能分成依据。

- 新增资产保留期和文件核验。后台清理前检查绑定、历史引用和文件身份。上线约束和只读核对见[资产保护与兼容写入](docs/asset-protection.md)。
- 新增文件登记、引用、导入授权与变更记录。保留旧资产 ID 和 URL，技能审核校验提交批次，新增作品默认仅公开成片。

- Release pipeline: GoReleaser binaries (Linux / macOS / Windows, amd64 / arm64) on `v*` tags and multi-arch images on GHCR (`ghcr.io/easytv-ai/easytv-api`).
- `govulncheck` in CI; `docker compose --profile full` starts studio, admin console and partner console alongside the API.
- `SUPPORT.md`, release-notes categories (`.github/release.yml`), label sync, stale bot, Conventional Commits PR-title check and OpenSSF Scorecard workflow.
- Open-source governance: AGPL-3.0 license, contributing guide, code of
  conduct, security policy, issue and pull request templates, Dependabot and
  GitHub Actions CI.
- Added `GET /healthz` liveness endpoint for container orchestrators.
- Added `Dockerfile` and `docker-compose.yml` (API + MySQL + Redis) for one-command self-hosting.
- Dual licensing: AGPL-3.0 remains the public license; [COMMERCIAL-LICENSE.md](COMMERCIAL-LICENSE.md) (and [zh-CN](COMMERCIAL-LICENSE.zh-CN.md)) is the commercial template for closed-source / SaaS use. Modules derived from the upstream projects listed in NOTICE keep their original licenses.

### Changed

- 图片按输出尺寸、画质和实际输入张数逐张计费。模型定价支持手动分档，网关刷新保留手动设置。首次启动不再从旧环境变量导入模型清单。

- 用户端和管理端取消资产回收站及原资产删除、恢复接口。用户改用 `POST /user/asset/remove` 分别移除收录、上传记录或生成历史。已有画布仍可按原授权读取素材并继续生成。
- 画布随项目统一回收和恢复。作者可以在正常项目中找回历史画布，旧分享链接保持关闭。创建画布时复核当前空间和项目状态。
- 资产列表显示已登记素材的实际到期时间。开启自动过期后，按用户偏好合并发送站内提醒，并对已彻删项目遗留的旧来源分批核验、补登记。
- 管理端资产列表增加 `source_removed_at` 和 `library_category`。普通素材的来源移除且未收录后至少保留 30 天，仍有依赖的素材继续保留。

- Go builds and the Docker builder now use Go 1.27.5 to address standard library findings from `govulncheck`. Earlier dependency updates include `golang.org/x/net` 0.60 and `quic-go` 0.59.1.
- Invite links fall back to the `ServerAddress` setting instead of the hosted easytv.ai domain; Qiniu CDN domain no longer has a hosted default.
- README rewritten for self-hosters; team assignment tables removed from `API.md`.
- Build artifacts (`golang-report/`) removed from git; `docs/`, `scripts/`, `tools/` are no longer ignored.

[Unreleased]: https://github.com/easytv-ai/easytv-api/commits/main
