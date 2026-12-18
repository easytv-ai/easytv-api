# 离线资产盘点与候选复核

`cmd/asset-inventory` 用于阶段 2 的清单核对和阶段 7 的候选演练。只使用 Go 标准库，读取三份已脱敏的本地普通文件，向标准输出写一份 JSON 报告。命令不读取应用配置，不访问数据库、对象存储或外部接口，不建临时清单，不写业务数据，不执行迁移或删除。没有执行模式。

## 准备本地清单

三份文件应来自同一时间点、相同盘点范围。每行一个扁平 JSON 对象，UTF-8 编码，单行小于 1 MiB。允许文件开头的 UTF-8 BOM。没有记录的清单仍需提供空文件。请勿使用网络盘、链接、在线地址或生产导出原件。清单生成方应提前在安全环境内去除 URL、签名、访问凭据、姓名、提示词、原始路径等敏感数据，对各表相同的值使用一致的不可逆别名。

| 参数 | 清单范围 | state |
| --- | --- | --- |
| `-assets` | 个人、团队、导入副本、回收站和保留中的历史资产 | `active` 和 `trash` 均保留。只有确认不再占用的历史记录才用 `released` |
| `-refs` | 每条业务引用，包括待审、线上与历史版本、共享授权、画布、任务、时间线和派生媒体 | `active` 保留。明确失效的用 `inactive` |
| `-objects` | 对象清单，每个实际版本一条 | `ready`、`uploading`、`unverified` 或明确核实不存在的 `missing` |

三类记录共同使用下列字段。

- `instance`、`bucket`、`key`、`version` 为字符串，按完整四元组区分对象，精确区分大小写。实例别名要包含存储服务商及实例边界。key 别名在不同桶之间也要保持一致。确认未启用版本控制时才填写约定值 `unversioned`。不能判断时留空，禁止根据现用域名、文件名或内容相同猜测位置。
- `authorization` 只有明确核实对象归属与处理权限时才用 `confirmed`。省略或其他值均保留。
- `protected` 和 `shared` 是布尔标记，任意一条为真都会阻止整组进入复核候选。未能核清共享或保留要求时，应填写 `protected: true` 或保持授权未确认。
- 对象的 `retention_elapsed` 仅在明确确认所有保留期限已过时设为 `true`。缺省仍保留。工具不会自行推算到期时间。
- `size` 为可选非负整数字节数，`checksum` 为可选内容校验值的脱敏别名。同组已提供的值不一致将标记冲突。不能用大小或校验值代替存储身份。

以下示例每段分别代表一份清单。示例别名无业务含义。

`assets.jsonl`

```json
{"instance":"i1","bucket":"b1","key":"k1","version":"v3","state":"trash","authorization":"confirmed","size":320}
```

`refs.jsonl`

```json
{"instance":"i1","bucket":"b1","key":"k1","version":"v3","state":"active","authorization":"confirmed","shared":true}
```

`objects.jsonl`

```json
{"instance":"i1","bucket":"b1","key":"k1","version":"v3","state":"ready","authorization":"confirmed","size":320}
{"instance":"i1","bucket":"b1","key":"k2","version":"v1","state":"ready","authorization":"confirmed","retention_elapsed":true}
```

## 运行和判读

在 API 仓库根目录使用已安装的本地 Go 工具链。也可在离线环境直接运行预编译的命令。

```text
go run ./cmd/asset-inventory -assets assets.jsonl -refs refs.jsonl -objects objects.jsonl
```

默认只盘点。确认三份清单完整、同一时间点、没有遗漏其他空间及历史引用时，才可另加 `-complete` 演练候选复核。此参数仅代表清单提供方的声明，不能证明清单完整。示例中 k1 保留，k2 仅在声明完整后进入人工复核。

- `rows` 是各清单的记录数。`unresolved_rows` 统计不能定位的记录。`row_issues` 分别统计空 key 或无效 key、存储位置不明、版本不确定。只要有一条不能定位、对象清单为空或未声明完整，`review_enabled` 就为假，整批不展示候选。
- `identities` 为完整四元组数。`identity_findings` 按对象计数，类别可重叠，不能相加推算文件总数。没有对象记录或明确缺失记为 `missing_object`，上传中和未核验记为 `incomplete_upload`，重复对象记录或元数据冲突记为 `metadata_conflict`。同 key 不同桶或实例分别计数并保留。有效引用、未释放的资产、共享、显式保护、未确认授权和保留期未确认均阻止进入候选。
- `manual_review_only` 只统计无上述阻断条件、明确就绪且已过保留期的对象。报告对每类仅给出数量及一处样本所在清单和行号，无原始字段、地址、摘要或操作指令。人工应在原始受控环境复核最新引用、权限、共享关系及版本。缺失清单记录也不等于实体已丢失。

## 大文件与错误处理

逐行扫描，无须预排序。每个分片最多容纳 100,000 个完整身份，仅保留摘要和统计状态。大清单可用 `-parts 16` 等参数，范围 1 到 4096。相同 key 固定进入同一分片。每个分片都会重读所有清单并比较内容摘要，读取量随分片数线性增加。单一 key 极端集中时需先核实上游导出。

超出上限、输入变化、未知字段、重复字段、非法状态、格式错误或读取失败都会以非零状态退出，不生成部分盘点结果。错误只报告清单类别、行号或固定原因。运行期间请保持本地清单不变。
