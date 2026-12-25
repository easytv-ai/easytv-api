# 大视频上传与社区播放

两条流程默认关闭。启动 API 会通过现有 AutoMigrate 增加 `asset_multipart_upload`、`playback_job`、`work` 的播放字段和 `storage_file` 的视频校验字段。先在隔离环境验证表结构、权限和浏览器播放，再决定是否对外启用。无需变更 MPS，也无需监听全桶上传事件。

## 在管理后台设置

升级 API 和管理端后，超级管理员可在「系统设置 → 媒体工具 → 视频上传与转码」分别控制 OSS 分片断点续传和发布时 IMS 转码。只解决上传问题时可以单独开启断点续传，无需开通 IMS。先确认 OSS 和存储追踪已就绪，保存后用新文件检查浏览器网络面板里的 `/user/asset/multipart/init` 是否返回 `enabled: true`。新旧直传的合并请求都只读取必要的索引和文件头。已发出的旧请求不会被切换。关闭前请等在途上传结束。

管理端通过 `GET/PUT /admin/media/video-config` 读取和部分更新设置，字段为 `multipart_enabled`、`ims_enabled`、`ims_region`、`access_key_id`、`access_key_secret` 和 `use_env_keys`。未修改的字段沿用原配置，初始值取自下表环境变量。留空保留已有凭据，勾选恢复环境凭据会移除后台保存的凭据。页面只检查本机配置，不调用云端接口。保存设置不会提交测试转码，开启队列后可能继续处理已有任务并产生费用。

后台填写的 IMS 长期凭据使用服务器 `CRYPTO_SECRET` 加密写入 setting 表。请使用非示例的随机密钥，同组实例保持一致。更换服务器密钥后需重新填写 IMS 凭据。使用临时凭据时请通过环境变量成套注入。OSS 基础配置、内网地址和独立的 `COMMUNITY_IMS_WORKER_ENABLED` 覆盖仍由部署管理。

这组设置按 `WORKER_TAG` 隔离。保存后当前实例立即使用新配置，其他同组实例按现有周期约每 60 秒同步。转码队列在下次领取任务前读取最新设置。发布直传、云端转码和成片校验不要求部署 FFmpeg 或 FFprobe。本地剪辑、合成和抽帧仍沿用全局媒体工具设置。

## 服务器配置

| 设置 | 作用 |
| --- | --- |
| `OSS_BUCKET`、`OSS_ENDPOINT`、`OSS_PREFIX`、`OSS_BASE_URL` | 沿用原片所在的存储实例及对外域名。杭州公网 Endpoint 为 `oss-cn-hangzhou.aliyuncs.com`。保留已有前缀 |
| `OSS_INTERNAL_ENDPOINT` | 仅同地域且能访问 OSS 内网的主机可设置为 `oss-cn-hangzhou-internal.aliyuncs.com`。只用于服务端读写，不替换公网地址 |
| `OSS_MULTIPART_ENABLED` | 设置为 `true` 后允许分片直传，依赖现有存储追踪 |
| `COMMUNITY_IMS_ENABLED` | 设置为 `true` 后新发布的 OSS 视频进入转码队列，就绪后进入人工审核队列 |
| `COMMUNITY_IMS_WORKER_ENABLED` | 默认跟随上一项。在 API 进程内轮询，可以单独开关。独立的剪辑 Worker 不领取 IMS 任务 |
| `IMS_REGION` | 默认 `cn-hangzhou`，需和 OSS 在同一地域 |
| `IMS_ACCESS_KEY_ID`、`IMS_ACCESS_KEY_SECRET`、可选 `IMS_SECURITY_TOKEN` | 未在后台保存凭据时由运行环境注入。临时令牌需在到期前更新并重启，客户端不自动续期 |
| `WORKER_TAG` | 联调必须隔离数据库、桶或前缀并使用独立标签，提交和执行的标签要一致 |

阿里云 [IMS 按量计费说明](https://help.aliyun.com/zh/ims/billing-overview) 覆盖直接对 OSS 视频转码。服务调用 [SubmitTranscodeJob](https://help.aliyun.com/zh/ims/developer-reference/api-ice-2020-11-09-submittranscodejob) 一次提交多档，再调用 [GetTranscodeJob](https://help.aliyun.com/zh/ims/developer-reference/api-ice-2020-11-09-gettranscodejob) 查询各子任务。该接口在控制台资料中也有旧版标记，接入时需实测账号可用性。只要提交成功就可能计费，包括作者随后下架的情况。手动重试可能产生新费用。

1. 核对 IMS 存储管理已添加对应 OSS Bucket，IMS 默认服务角色可读原片并写入派生目录。API 调用身份需要 `ice:SubmitTranscodeJob` 和 `ice:GetTranscodeJob`。缺少尺寸的旧资产还会调用 `ice:SubmitSyncMediaInfoJob`。不要将密钥放在浏览器、日志或仓库中。
2. OSS 调用身份沿用现有服务端权限，核对上传前缀的 `oss:PutObject`、`oss:ListParts`、`oss:AbortMultipartUpload`、`oss:GetObject`、`oss:PutObjectAcl` 及播放目录的读写权限。分片上传由服务端合并，浏览器只收到指定分片的限时 URL。核验时先保持对象私有，通过后按现有 `OSS_PUBLIC_READ` 或 Bucket 默认 ACL 处理。
3. OSS 跨域规则只放行实际站点来源，允许 PUT、GET、HEAD、Content-Type 及 Range。播放域名的主清单、子清单及 TS 都要允许 GET、HEAD 与 Range。检查 MP4 和 TS 内容类型、M3U8 的 `application/vnd.apple.mpegurl` 以及缓存规则。已签名的 OSS 请求不要改写参数或域名。`http://localhost:3005`、`http://127.0.0.1:3005` 和局域网 IP 属于不同来源。应分别用实际 Origin 检查分片 PUT 预检以及媒体 GET 返回的 Access-Control-Allow-Origin。
4. 为 OSS 开启并验证视频截帧权限。后台用签名的 OSS 截帧生成封面、检查 HLS 各档首尾分片画面与尺寸。请在测试桶实际检查 TS 截帧、响应尺寸和费用。
5. 在 OSS 配置未完成分片的生命周期，建议保留时间超过 24 小时。不要对原片或整个播放目录统一做定期删除。现有公共读桶下，知道原片 URL 的人仍有可能直接读取它，播放器隐藏原片地址不能替代访问控制。私有分发需另行配置覆盖全部清单和分片的鉴权。

## 上传与发布

- 发布作品优先直传 OSS，2 GiB 以内的 MP4/MOV 优先使用断点续传。普通素材从 64 MiB 开始使用直传。每片 8 MiB，每批签发最多 6 个分片地址，最多三路并发，URL 有效 10 分钟。未启用续传或旧版接口不存在时，回退到原有 OSS 分片直传。存储不支持直传时以及普通素材小于 64 MiB 时，使用表单上传并受 `UPLOAD_MAX_MB` 限制。大文件仍受用户空间、团队、项目与上传频率配额约束。
- 登录后使用 `POST /user/asset/multipart/{init,part,complete,abort}`。同一上传键的预占和续传有效 24 小时。使用同一浏览器、账号、空间和目标重新选择同一文件，前端按文件内容核对后向服务端查询已有分片。恢复依赖浏览器安全上下文和本地存储。分片传完后发布弹窗单独显示合并与校验状态。合并时核对分片、对象标识、长度与 ETag，再用条件 Range 读取 MP4/MOV 索引并检查视频轨、时长与尺寸。此流程不会提高模型参考、剪辑、合成的单独限制。
- 启用存储追踪时，两条直传接口在登记视频时同时写入后台校验任务。API 按环境和存储实例领取，使用 If-Match 流式计算 SHA-256，不占用视频临时文件。每进程并行度为 1，中断后租约到期自动重试。校验期间提交转码会重新比对对象大小与 ETag，物理清理仍要求完整校验和。建议同地域使用 OSS 内网，监控流量与积压。
- `POST /user/work` 创建作品、授权快照和任务。无需转码、复用已就绪的版本和转码成功均进入待审状态（status=3）。后台人工通过后才会公开。处理状态为 `queued`、`processing`、`failed` 时作品保留为草稿，作者可在“我的作品”查看。失败后可用 `POST /user/work/:id/retry-playback`。同一作者、空间、原件版本及转码规格的多个作品复用同一任务。临时网络异常（`transient`）重试保留原尝试目录、父任务 ID 和幂等令牌，其他失败重试会创建新尝试，可能再次计费。撤回、删除或审核驳回不会被迟到结果重新公开。
- 按原始比例和方向制作全长 MP4 预览（上限 640×360，约 0.5 Mbps）。播放页通过 HLS 主清单读取实际可选档位，目标分片时长 6 秒。按短边选档，长边最多 4096 像素，尺寸取偶数。竖屏保持原方向。小源不放大，非标准尺寸保留实际短边作为最高档，重复档位省略。极端比例或输出边长不足 128 像素时拒绝提交。

新发布的作品最多生成四档 HLS。前三档为 480p、720p、1080p，第四档取实际最高可用尺寸，上限 2160p。例如，1440p 源片的第四档为 1440p，4K 源片的第四档为 2160p，不另生成 1440p。自动模式和独立的 MP4 预览不计入档数。

| HLS 短边 | 横屏 16:9 示例 | 含音频目标码率 |
| --- | --- | --- |
| 480p | 854×480 | 1 Mbps |
| 720p | 1280×720 | 2.5 Mbps |
| 1080p | 1920×1080 | 5 Mbps |
| 1440p | 2560×1440 | 10 Mbps |
| 2160p | 3840×2160 | 20 Mbps |

- 码率为目标值，实际码率和费用取决于源片与云端输出。界面上的“原画质”代表最高档转码，播放地址不指向原文件。默认自动选档，手动选择仅保存在当前浏览器。其他作品没有这一档时暂用自动，选择“自动”会重置偏好。HLS 无法播放时改用标明“预览”的 MP4。
- 升级前应先暂停旧版领取进程，使用相同 Worker 标签的 API 和后台进程需一起升级。新版可恢复旧任务并保留其原始输出规格。新发布使用新规格独立去重，已有作品仍按原清单播放，不会批量补转。回滚时应先处理完新版在途任务，旧进程无法复核新版任务标识。
- 服务端检查子任务、MP4 文件头、每档点播清单、时长、所有分片大小以及首尾片段的视频帧。只支持同目录未加密 TS 点播分片。最终生成相对路径清单。主清单与预览地址在数据库事务中切换，首次公开后才发送通知。`playback_status` 为空的作品继续使用原来的 `video_url`。新作品的 `video_url` 兼容旧客户端，返回预览 MP4，原片仍留在资产和发布快照中。
- 派生文件放在 `<OSS_PREFIX>/playback/v1/<playback_key>/<attempt>/`。成功作业的 `playback_job.inventory` 记录相对路径及字节数，独立于用户原片配额。暂不自动删除派生文件、失败尝试的残留对象和已合并但校验失败的对象。清理前先核对所有作品、推荐、任务及其引用，避免误删。

## 灰度与回退

1. 在隔离环境先验证小文件发布，再开放大文件直传。核对短横屏、旋转竖屏、静音和损坏视频。使用一条获准的短样片验证 IMS 真实 API 返回、路径、费用与跨域，确认前不要批量转码旧作品。
2. 再分别用超过 200 MiB 和 1 GiB 的成片试传。中断、重选、重复合并后应只产生一个资产和一次空间扣减。检查浏览器 Network，列表只用封面与预览，详情先加载主清单再加载分片。验证拖动、切档、回退到 MP4、下架和失败重试。
3. 查看 `playback_job` 的 `status`、`parent_job_id`、`attempt`、`failures`、`last_error` 和 `next_at`。服务重启后按租约继续查询，最多连续 6 次异常或超过 24 小时会标记失败。失败任务不会向公众放出原片。
4. 停止新转码时关闭后台转码开关，未使用后台覆盖时也可设置 `COMMUNITY_IMS_ENABLED=false`。保留 `COMMUNITY_IMS_WORKER_ENABLED=true` 可继续处理已排队任务。关闭两个开关将暂停领取，已提交的云任务仍可能运行并计费。关闭转码后新作直接送审，已完成的播放版本继续有效。
