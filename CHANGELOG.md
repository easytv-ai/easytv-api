# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- 技能草稿、待审、线上版本隔离，作品公开过程和做同款保存快照。项目移动支持依赖预览及事务复核。
- 增加清理预览、空间用量核对、后台异常清单与[离线盘点](docs/asset-inventory.md)。新付费任务保存原始成员关系、账期及技能分成依据。

- 资产保护期。暂停正式文件回收和旧删除队列，单删、批量、管理员移除统一保护仍被引用的素材和公开画布。上线约束和只读核对见 [资产保护与兼容写入](docs/asset-protection.md)。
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

- Go toolchain 1.27.3 and `golang.org/x/net` 0.60 / `quic-go` 0.59.1: fixes the 12 reachable vulnerabilities govulncheck reported against 1.27.1.
- Invite links fall back to the `ServerAddress` setting instead of the hosted easytv.ai domain; Qiniu CDN domain no longer has a hosted default.
- README rewritten for self-hosters; team assignment tables removed from `API.md`.
- Build artifacts (`golang-report/`) removed from git; `docs/`, `scripts/`, `tools/` are no longer ignored.

[Unreleased]: https://github.com/easytv-ai/easytv-api/commits/main
