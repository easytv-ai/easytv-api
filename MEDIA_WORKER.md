# 媒体 Worker 部署与扩容

API 和 Worker 运行同一份程序，按 EASYTV_ROLE 分工。未设置时沿用一体化部署。

| EASYTV_ROLE | HTTP、迁移、批量生成调度、全局维护 | 裁剪、合成、复合作业后台阶段 |
| --- | --- | --- |
| all | 开启 | 开启 |
| api | 开启 | 关闭 |
| media-worker | 关闭 | 开启 |

独立进程使用现有 MySQL 任务表。API 负责创建表和升级，先启动新版 API，再启动相同版本的 Worker。Worker 无需开放端口。两端使用同一数据库和存储配置。已启用 Redis 时两端沿用同一实例。不要用 WORKER_TAG 区分机器，它用于隔离联调环境，生产通常留空。

## 单机部署

先在测试环境验证。使用仓库的 Dockerfile 构建包含 FFmpeg、FFprobe 的同版本镜像。宿主机无需另外安装这两个工具。以下命令在 API 仓库执行，沿用既有 Compose 项目名与配置。只更新指定服务，先确认数据库已备份。

```sh
docker build -t easytv-api:media-worker .
export EASYTV_API_IMAGE=easytv-api:media-worker
export EASYTV_API_ROLE=api
export COMPOSE_PROFILES=media
docker compose config --quiet
docker compose up -d api
docker compose up -d media-worker
docker compose ps
docker compose logs --tail 50 media-worker
```

长期部署时把上述三个变量保存在部署系统里，后续操作保持相同配置。仅启用 media profile 而 API 仍用 all 会额外开启一套本地处理槽位。旧版本镜像不识别新角色，不能混用。前端也要发布对应版本才能使用多段裁剪。

| Compose 变量 | 单机起点 | 含义 |
| --- | --- | --- |
| MEDIA_WORKER_CONCURRENCY | 1 | 每个进程共用槽位数，允许 1 至 16 |
| MEDIA_WORKER_CPUS | 0.8 | Worker 容器 CPU 配额，约占双核整机的 40% |
| MEDIA_WORKER_MEMORY | 2g | Worker 容器内存上限 |
| MEDIA_WORKER_GOMAXPROCS | 1 | Go 调度并行度，FFmpeg 另有限制 |

这些配额只约束独立容器。单机 2 核 8 GB 建议先运行一个副本，先看 API 响应时间、MySQL 负载、内存峰值、临时盘和排队时间。大分辨率视频可能触发内存限制，按实测调参。切勿把队列长度当作并发数。

直接运行二进制时，在已有运行环境分别设置 EASYTV_ROLE=api 与 EASYTV_ROLE=media-worker，后者配 MEDIA_WORKER_CONCURRENCY=1。两端配置由部署系统注入。使用系统服务的 CPUQuota=80%、MemoryMax=2G、TimeoutStopSec=12min 或等效配置限制独立 Worker。FFmpeg、FFprobe 必须可执行并能使用 libx264 和 AAC。管理端配置的工具路径优先于环境变量，跨机尽量统一工具路径。

## 验证和故障处理

1. 检查 API 健康状态和 Worker 启动日志。Worker 不启动 HTTP，Compose 中关掉了镜像自带的 HTTP 探活。Worker 启动时检查二进制和数据库，每 10 秒刷新同标签的 media_worker_pool 记录，45 秒未更新视为离线。该记录表示组内最近有进程在线，不统计副本数量或空闲槽位。
2. 在登录状态下检查 GET /user/media/actions 的 trim_ranges 可用性。用测试视频请求 POST /user/media/jobs，action 传 trim_ranges，指定 asset_id、canvas_id、node_id 和 params.ranges 数组。每项为 start、end 秒数。单次支持 1 至 32 段，每段 0.3 至 60 秒，合计最多 600 秒。可重叠，输出顺序与输入一致。通过 GET /user/media/jobs/:id 读取进度，成功后检查 outputs 中的 asset_id、url、duration、size_bytes。该动作不调用生成模型，产物计入素材存储。
3. 同时提交裁剪与合成，在并发 1 时验证同一进程每次只执行一项。检查视频首尾、音轨、输出时长及从 API 所在主机读取产物是否正常。再验证两个 Worker 争抢同一作业时只有一个处理成功。
4. SIGTERM 后停止领取新作业，等待当前作业结束。运行中异常中断的作业沿用原有超时判失败逻辑，其他 Worker 每分钟检查一次，超出 12 分钟后可被标记失败。排队任务保留在数据库。付费任务不要盲目重提，先查原任务和积分记录。
5. 若要回退到同版本一体化模式，先停独立 Worker，等其退出，再把 EASYTV_API_ROLE 改回 all，取消 media profile 并重建 API。保留数据库与素材卷。暂时离线时已排队任务可待进程恢复后继续领取。

## 增加处理服务器

同机加副本可在资源充足后使用 docker compose up -d --scale media-worker=2 media-worker。配额按副本计算。跨主机请只部署 media-worker 角色，使用相同版本镜像，在私网连接同一主库。每台主机独立配置并发与资源上限，按需调整数据库连接预算。独立进程连接池上限为 8。

先验证已有素材和新产物双向可见。不同主机同名 Docker 卷不会自动共享。优先使用项目已支持的对象存储，历史 /upload/ 资产还需要共享挂载到相同目录，或先做素材迁移。新机器不能启动第二套 API 定时任务。各主机须同步时钟，保证任务超时判断一致。

跨机示例，假设新主机已经拉取与 API 相同的镜像，配置文件已通过部署系统写入，且所有历史本地素材已迁入对象存储。保留本地素材的场景还需要额外挂载共享目录。命令只用于部署阶段。

```sh
docker run -d --name easytv-media-worker --restart unless-stopped \
  --env-file /etc/easytv/worker.env \
  -e EASYTV_ROLE=media-worker -e MEDIA_WORKER_CONCURRENCY=1 -e GOMAXPROCS=1 \
  --cpus=0.8 --memory=2g --stop-timeout=720 --no-healthcheck \
  "${EASYTV_API_IMAGE}"
```

多机配置中不要使用只在单机 Compose 内可解析的 mysql、redis 容器名称。按机器标识区分日志，确保对外素材地址可由其他 Worker 和用户访问。停止一个副本时，其余副本继续使用同一队列，不能仅凭组心跳判断某台机器已经退出。

## 爆款复刻与画布

部署先更新 API 并完成数据库迁移，再更新同版本 Worker，确认心跳后再发布前端。API 的批次调度器负责推进生成和积分检查，Worker 消费数据库里的媒体、转写和成片作业。无需浏览器常驻。增加媒体机器时只扩 Worker，仍保留 API 调度器。

- 后台拉片使用 `POST /user/media/jobs` 的 `viral_analysis` 动作。提交原片资产、最多 16 个采样时间、视觉模型、提示词和已确认的积分上限。Worker 下载一次原片，抽帧并拼成最多 4 张图，按原来的模型计费。重开画布后从拉片文本恢复可编辑分镜。重音分析使用 `viral_accents`，语音转字幕走转写队列。
- 用户审核分镜并确认积分后，画布先保存分镜和成片占位节点，再提交 `POST /user/canvas/:id/batch`。在原有 items 之外传 budget_points 和 remake。remake 包含 source_asset_id、按节点指定的 cuts（node_id、start、end，单位秒）和可选 merge_node_id。单段或不要求拼接时留空。复刻预算为 0 只允许免费生成。
- 同一事务记录批次、分镜和裁剪任务。只有实际需要裁剪的分镜才入队。服务端按输出资产重新校验模型限制和价格。逐镜等待上一段成功，存在首帧依赖时由 Worker 取帧。所有镜头都成功后才按 seq 拼接，支持 2 至 24 段。完成后成片进入资产库。后台无需覆盖用户编辑中的画布 JSON。
- `GET /user/canvas/:id/batch` 返回最近批次，remake_stage 表示 trimming、generating、composing 或 done。批次最终状态以 status 为准。重开画布时用 merge_node_id、output_asset_id 和 output_url 恢复成片。裁剪和合成使用 remake_progress，生成使用 succeeded / total。
- 超出确认的预算会暂停，用户确认新总价后通过 `POST /user/batch/:id/resume` 提交与最新估价相同的 approved_points。余额不足等原因沿用原来的恢复操作。停止后不再生成后续分镜，已提交的模型和媒体作业可能继续完成。失败后使用 retry-failed，合成失败只重排合成，分镜失败只重跑失败和被跳过的分镜。
- 视频截取、符合区间限制的多段分割、画面裁剪、音视频分离、去停顿、语音转字幕、混入配乐、手动拼接、时间线合成及一句话成片的合成步骤优先使用后台。续写与重拍的参考片段可由 Worker 裁出，等待裁剪再提交模型仍依赖页面。画布重拍在模型提交后用 retake_stitch 登记后台回拼，任务与用户、空间和节点绑定。老版 retake_segment 的同步取帧仍依赖 API 本机工具。未入库素材、旧服务、没有对应可用动作或超出支持范围的部分操作保留浏览器路径。已受理的任务不会因轮询失败转到浏览器重复执行。
- 只有收到后台受理提示才能安全关页。首次分析和审核后生成分开确认，避免自动使用未确认的角色、分镜或额度。批次推进依赖 API 调度、模型网关和存储，媒体处理还依赖 Worker。前端仅在能力可用时标注后台拼接。

### 上线验收

1. 在测试环境确认 `viral_analysis`、`viral_remake`、`trim_ranges`、`extract_frame`、`compose` 可用。用已入库的 17 秒原片提交拉片，提示已受理后关闭页面，待模型完成再打开同一画布，确认分镜可编辑。
2. 选择 480p、替换素材并开启自动拼接。确认总价后关页，检查裁剪、分镜、合成及资产记录。重开画布核对视频顺序、声音、比例、分辨率和扣费次数。关闭自动拼接时应只出分镜。
3. 在隔离环境模拟超预算、模型失败、合成失败和 Worker 重启，检查暂停、重试、同一阶段只领取一次及原分镜复用。测试产生的模型请求和存储会产生实际费用。
