# 受控回填旧资产的主文件绑定

`cmd/asset-backfill` 是独立命令。没有注册到应用或 worker，不读取 dotenv、服务默认连接或线上存储，不调用应用建表流程和旧版初始化迁移。仅对已审核清单内的旧资产核对 `file_id`。默认 dry-run 在只读事务内执行核验，只有明确传入 `-apply` 才可能写入。本文未安排任何实际运行。

## 数据和授权边界

- 仅支持已存在跟踪表、回调及事务能力的 MySQL 环境。运行时专用连接变量是 `EASYTV_ASSET_BACKFILL_DSN`，须配置数据库名及 `parseTime=true`。禁止多语句、任意文件读取和附加会话参数。请使用权限受控的独立连接，只读检查优先使用只读身份。
- 输入是事先人工或独立系统核验的资产与文件一对一映射。校验人须在同一受控环境核实历史归属、版本策略、字节数、原始内容 SHA-256、实际存储位置、对象授权与保留状态。清单摘要应从获批渠道独立取得。摘要能发现清单变化，不能自行证明审批者身份、对象至今存在、授权至今有效或对象没有被覆盖。
- 只支持已确认无版本控制的对象。上传中、未验证、同地址多个就绪文件、不同桶或实例、大小或校验值不符、无明确存储路径、没有明确用户和空间的记录均不会补齐。不创建存储实体，不根据 URL 猜测归属。
- 不恢复已删除资产，不改变所属空间，不补发授权。跳过导入副本及存在导入授权历史的行，跳过已停用用户和不具备当前团队编辑权限的用户。同一主文件已被其他资产使用时留待单独复核。历史封面若尚未完成跟踪，也留待专门流程处理。
- 不改 URL、对象路径、业务内容、封面、配额、版本或清理队列。仅补齐缺失的主文件 ID 及相应的 `asset/original` 引用，由现有兼容回调同步登记变更。已有引用已撤销、指向其他文件或不符合预期时不覆盖。

## 映射清单格式

使用一个最多 32 MiB 的本地 UTF-8 JSON 文件。以下按字段顺序展示结构，示例使用无效的摘要占位符和过期时间，不能用于操作。

```json
{
  "schema": "asset-backfill/v1",
  "target_sha256": "<目标摘要>",
  "expires_at": 0,
  "through_id": 100,
  "mappings": [
    {
      "asset_id": 12,
      "user_id": 5,
      "team_id": 0,
      "change_id": 0,
      "asset_sha256": "<旧资产指纹>",
      "file_id": 99,
      "object_identity": "<精确对象身份>",
      "content_sha256": "<授权核验的内容摘要>",
      "version": "unversioned",
      "authorization": "verified_owner"
    }
  ]
}
```

所有摘要使用 64 位小写十六进制 SHA-256。映射按正整数 `asset_id` 严格升序，每个 `file_id` 只允许出现一次。禁止缺字段、重复字段、多余字段和类型宽松转换。清单去除 JSON 空白后必须与 Go `encoding/json.Marshal` 对本命令结构体的输出逐字节一致。校验整个文件时使用原始字节，包括空白及换行。

| 字段 | 核对规则 |
| --- | --- |
| target_sha256 | 驱动解析后的 Net、Addr、DBName 用单字节 NUL 分隔，再取摘要。环境必须独立隔离，同名地址经隧道或代理切换后需重新核准 |
| expires_at | 以 Unix 秒表示的核准截止时间，读取时、逐行处理前和提交前都核验 |
| through_id | 本次核准的资产主键上界，命令必须显式给出相同值 |
| change_id | `storage_change` 中这条资产最近一条变更的 ID，无记录为 0。与内容指纹共同防止旧清单覆盖新修订 |
| asset_sha256 | 对下方字段数组按模型中的 Go 类型及顺序执行 `json.Marshal` 后取摘要。旧业务值不写入清单 |
| object_identity | 与现有 `storage_file` 一致，按 provider、instance、bucket、storage_key 的顺序，以单字节 NUL 分隔后取摘要。文件路径和 URL 摘要还需分别精确匹配旧行 |
| content_sha256 | 独立核验的原文件内容摘要，必须等于目标文件登记的 checksum。当前资产行没有字节校验字段，命令不联网重读文件 |

资产指纹字段顺序如下。以命令的 `fingerprint` 函数为准，其中 `output_key` 可为 null，`file_id` 单独进行条件写入核对。

```text
[id,user_id,team_id,project_id,created_at,task_id,import_from,source,type,name,url,storage_key,size,cover_url,cover_file_id,mime,width,height,duration,output_key]
```

## 游标与回执

命令要求 `-manifest`、`-manifest-sha256` 和 `-through-id`。可用 `-after-id` 指定上次已提交的主键游标，默认 0。`-batch-size` 默认 50，范围 1 至 200。遍历范围是清单中大于游标且不超过上界的映射，仅对这些主键按序读取，不按偏移量扫描整库。

每个批次独立使用可重复读事务。明确应用时锁定源行、授权和目标文件，条件更新空绑定，并在提交前复核业务行、原始引用及跟踪日志。若发生数据库错误、跟踪失败、并发条件未命中或审批过期，当前批次停止且不推进游标。遇到提交结果不确定或回执写入失败时，先核对最后确认的批次，再从该游标重试。已绑定相同文件且跟踪一致的记录返回 `already_bound`，不会再次写入。

成功批次向标准输出写一条 JSON，包含 `dry_run`、`through_id`、`next_after_id` 和按原因计数的 `counts`。没有待处理映射时无回执。检查用的游标不能用于首次正式应用。保留每次检查对应的清单摘要、上界、执行方式和回执，恢复运行时须确保一致。

- `would_bind` 为只读检查可补齐，`bound` 为已提交绑定。
- `not_visible`、`source_changed`、`revision_changed`、`authorization_unconfirmed`、`binding_conflict`、`target_conflict` 均跳过原行。跳过项也计入已检查范围。复核这些记录需要重新审批清单。
- 命令不生成反向更新或删除脚本。上线前仍需在隔离环境独立验证真实数据的事务锁、兼容回调和授权边界。
