package model

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"easytv-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrPurgePaused          = errors.New("资产保护期间暂停彻底删除，原有数据已保留")
	ErrAssetProtected       = errors.New("素材仍在使用，已保留，暂不能移到回收站")
	ErrAssetCheckIncomplete = errors.New("素材引用核验未完成，请稍后重试")
)

// AssetTrashResult 仅返回操作者传入的 ID。跨团队、历史版本或运行中任务的
// 详情不对外暴露。保留旧 in_use 字段，但不能通过 force 绕过保护。
type AssetTrashResult struct {
	Trashed   []int `json:"trashed"`
	Missing   []int `json:"missing"`
	Protected []int `json:"protected"`
	InUse     []int `json:"in_use"`
}

// 只有原生、尚未收录的加工文件可随画布自动回收或恢复。辅助文件可能仅
// 通过 URL 被使用。跨空间引入的独立副本也不应由原画布的生命周期管理。
func (a *Asset) IsTemporaryMedia() bool {
	return a != nil && a.Source == AssetSourceMedia && a.LibraryCategory == "" && !a.IsAuxiliary()
}

type assetTrashMode int

const (
	explicitTrash assetTrashMode = iota
	previewTrash
	temporaryMediaTrash
	expiredMediaTrash
)

func TrashTemporaryMedia(userId, teamId int, ids []int) error {
	if userId <= 0 || teamId < 0 {
		return ErrNotFound
	}
	_, err := inspectAssets(userId, teamId, ids, temporaryMediaTrash)
	return err
}

func TrashUserAssets(userId, teamId int, ids []int) (*AssetTrashResult, error) {
	if userId <= 0 {
		return nil, ErrNotFound
	}
	return inspectAssets(userId, teamId, ids, explicitTrash)
}

// PreviewUserAssets 只读快照，Trashed 表示此时可移入回收站的资产。
// 执行删除时必须在新事务中重新核验，预览结果本身不授予任何权限。
func PreviewUserAssets(userId, teamId int, ids []int) (*AssetTrashResult, error) {
	if userId <= 0 {
		return nil, ErrNotFound
	}
	return inspectAssets(userId, teamId, ids, previewTrash)
}

func trashOneAsset(userId, teamId, id int) error {
	result, err := inspectAssets(userId, teamId, []int{id}, explicitTrash)
	if err != nil {
		return err
	}
	if len(result.Protected) > 0 {
		return ErrAssetProtected
	}
	if len(result.Trashed) == 0 {
		return ErrNotFound
	}
	return nil
}

// inspectAssets userId=0 仅供管理端。读绑定与建立绑定按相同顺序锁住资产行，
// 避免刚刚创建业务引用的资产仍被移除。旧数据核验按整批进行，不依赖截断的用户提示列表。
func inspectAssets(userId, teamId int, ids []int, mode assetTrashMode) (*AssetTrashResult, error) {
	preview := mode == previewTrash
	result := &AssetTrashResult{Trashed: []int{}, Missing: []int{}, Protected: []int{}, InUse: []int{}}
	if len(ids) == 0 {
		return result, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		query := tx.Model(&Asset{})
		if userId > 0 {
			query = query.Where("user_id = ? AND team_id = ?", userId, teamId)
		}
		query = query.Session(&gorm.Session{})
		candidates := query.Where("id IN ?", ids).Order("id")
		if !preview {
			candidates = candidates.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		// 加锁后读取当前分类，持有行锁直至软删除完成。头像、导演卡片等辅助
		// 文件可能只保留 URL，不能因为找不到资产 ID 引用就允许手动移除。
		var rows []Asset
		automatic := mode == temporaryMediaTrash || mode == expiredMediaTrash
		columns := []string{"id", "source", "purpose", "library_category"}
		if automatic {
			columns = append(columns, "user_id", "team_id", "file_id", "url", "storage_key", "size", "import_from", "created_at", "recycle_after")
		}
		if err := candidates.Select(columns).Find(&rows).Error; err != nil {
			return fmt.Errorf("%w: 无法读取待核验素材: %w", ErrAssetCheckIncomplete, err)
		}
		protected := make(map[int]bool, len(rows))
		owned := make([]int, 0, len(rows))
		for i := range rows {
			a := &rows[i]
			if automatic {
				now := common.GetTimestamp()
				if a.UserId != userId || a.TeamId != teamId || !a.dueForRecycle(now, mode == expiredMediaTrash) {
					protected[a.Id] = true
					continue
				}
				ok, err := recycleProof(tx, a, now)
				if err != nil {
					return fmt.Errorf("%w: %w", ErrAssetCheckIncomplete, err)
				}
				if !ok {
					protected[a.Id] = true
					continue
				}
			} else if a.IsAuxiliary() {
				protected[a.Id] = true
				continue
			}
			owned = append(owned, a.Id)
		}
		blocked, err := blockedAssetIdsTx(tx, owned)
		if err != nil {
			return fmt.Errorf("%w: 核验资产绑定失败: %w", ErrAssetCheckIncomplete, err)
		}
		for _, id := range blocked {
			protected[id] = true
		}
		available := make([]int, 0, len(owned))
		for _, id := range owned {
			if !protected[id] {
				protected[id] = false
				available = append(available, id)
			}
		}
		if len(available) != 0 {
			if err := legacyAssetProtection(tx, available, protected); err != nil {
				return fmt.Errorf("%w: 核验旧资产引用失败: %w", ErrAssetCheckIncomplete, err)
			}
		}
		for _, id := range ids {
			if blocked, ok := protected[id]; !ok {
				result.Missing = append(result.Missing, id)
			} else if blocked {
				result.Protected = append(result.Protected, id)
			} else {
				result.Trashed = append(result.Trashed, id)
			}
		}
		if preview || len(result.Trashed) == 0 {
			return nil
		}
		res := query.Where("id IN ?", result.Trashed).Delete(&Asset{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != int64(len(result.Trashed)) {
			return ErrAssetCheckIncomplete
		}
		// 两种凭证不可通用。管理员移除和历史软删均不补发凭证。
		if automatic {
			return markMediaTrash(tx, userId, teamId, result.Trashed)
		}
		if mode == explicitTrash && userId > 0 && StorageTrackingEnabled(tx) {
			return markUserTrash(tx, teamId, result.Trashed)
		}
		return nil
	}, &sql.TxOptions{ReadOnly: preview})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ErrAssetCheckIncomplete
		}
		return nil, err
	}
	return result, nil
}

// 限制单次兼容检查的传输量和解析量，超限时不将截断结果解释为无引用。
const legacyRowLimit = 512
const legacyByteLimit = 32 << 20

type legacyScanBudget struct{ rows, bytes int }

// 数组和逗号分隔的字符串也必须命中候选 ID。不能让其它项目的每一条
// asset_ids 数组都占用旧文档核验预算。数字列表仅来自整数转换。
func legacyIDPattern(numbers []string) string {
	return `[Aa][Ss][Ss][Ee][Tt]_?[Ii][Dd][Ss]?"[[:space:]]*:[[:space:]]*(\[([^]]*,)?[[:space:]]*"?|"(\+?[0-9[:space:],]*,)?)?[[:space:]]*[+]?0*(` +
		strings.Join(numbers, "|") + `)([^0-9]|$)`
}

// 只有技能示例图将素材编号存为 id，不能让画布节点等其他对象的 id 参与匹配。
func legacyExampleIDPattern(numbers []string) string {
	return `"(asset_)?id"[[:space:]]*:[[:space:]]*(` + strings.Join(numbers, "|") + `)([^0-9]|$)`
}

// 单个或少量素材先按原文数字筛选，避免对所有长文本计算 SHA2 和执行正则。
// 大批量则只跑一次合并的正则，避免逐个 ID 反复扫描同一文档。
func legacyDocCondition(table string, docs, numbers []string, tracked bool) string {
	var matches, literals []string
	for _, col := range docs {
		matches = append(matches, col+" REGEXP ?")
		if len(numbers) <= 4 {
			for _, n := range numbers {
				literals = append(literals, "LOCATE('"+n+"', "+col+") > 0")
			}
		}
	}
	condition := "(" + strings.Join(matches, " OR ") + ")"
	if tracked {
		condition = "IF(" + condition + ", " + uncoveredDocumentSQL(table) + ", 0)"
	}
	if len(literals) != 0 {
		condition = "IF(" + strings.Join(literals, " OR ") + ", " + condition + ", 0)"
	}
	return condition
}

// 只查依赖 asset_id 的旧读取路径。纯 URL 资源还要在文件回收时单独核验。
// 兼容期包含回收站与历史版本，不按当前成员过滤（例如队友的画布或前成员素材）。
// 数据库按整批候选 ID 粗筛，逐行解析，避免每个文件重复查询全部历史记录。
func legacyAssetProtection(tx *gorm.DB, ids []int, protected map[int]bool) error {
	return legacyAssetProtectionExcept(tx, ids, protected, nil)
}

func legacyAssetProtectionExcept(tx *gorm.DB, ids []int, protected map[int]bool, removing projectOwners) error {
	numbers := make([]string, len(ids))
	for i, id := range ids {
		numbers[i] = strconv.Itoa(id)
	}
	// 限定 ID 字段，避免小 ID 命中几乎所有历史画布中的坐标、尺寸或版本号。
	// 兼容驼峰、下划线、数字字符串及多值数组，最终以解析后的字段为准。
	pattern := legacyIDPattern(numbers)
	budget := legacyScanBudget{rows: legacyRowLimit, bytes: legacyByteLimit}
	type source struct {
		table  string
		direct []string
		filter string
	}
	sources := []source{
		{"work", []string{"asset_id"}, "deleted_at IS NULL"},
		{"skill", nil, "deleted_at IS NULL"},
		{"skill_version", nil, ""},
		{"subject", []string{"cover_asset_id", "voice_asset_id"}, "deleted_at IS NULL"},
		{"subject_version", []string{"cover_asset_id", "voice_asset_id"}, ""},
		{"canvas", nil, ""},
		{"canvas_version", nil, ""},
		{"canvas_workflow", nil, "deleted_at IS NULL"},
		{"canvas_timeline", nil, ""},
		{"generation_task", nil, "status IN ('pending','running','failed','cancelled')"},
		{"generation_batch_item", []string{"asset_id", "trim_asset_id"}, "(status IN ('waiting','submitted','failed','blocked') OR batch_id IN (SELECT id FROM generation_batch WHERE status IN ('running','paused')))"},
		{"compose_job", []string{"bgm_asset_id"}, "status IN (0,1)"},
		{"media_job", []string{"source_asset_id"}, "status IN (0,1)"},
	}
	for _, src := range sources {
		q := tx.Table(src.table)
		if ignore := removing.ids(src.table); len(ignore) > 0 {
			q = q.Where("id NOT IN ?", ignore)
		}
		if src.filter != "" {
			q = q.Where(src.filter)
		}
		var conditions, fields []string
		var args []any
		for _, col := range src.direct {
			conditions = append(conditions, col+" IN ?")
			args = append(args, ids)
			fields = append(fields, col)
		}
		if docs := coverageFields(src.table); len(docs) > 0 {
			tracked := StorageTrackingEnabled(tx)
			conditions = append(conditions, legacyDocCondition(src.table, docs, numbers, tracked))
			for _, col := range docs {
				if col == "example_assets" {
					args = append(args, legacyExampleIDPattern(numbers))
				} else {
					args = append(args, pattern)
				}
				fields = append(fields, col)
			}
			if tracked {
				args = append(args, src.table)
			}
		}
		rows, err := q.Select(fields).Where("("+strings.Join(conditions, " OR ")+")", args...).Limit(budget.rows + 1).Rows()
		if err != nil {
			return err
		}
		err = scanLegacyAssetRefs(rows, len(src.direct), fields, protected, &budget)
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
		if err != nil {
			return fmt.Errorf("%s: %w", src.table, err)
		}
		done := true
		for _, id := range ids {
			if !protected[id] {
				done = false
				break
			}
		}
		if done {
			return nil
		}
	}
	return nil
}

func scanLegacyAssetRefs(rows *sql.Rows, direct int, fields []string, protected map[int]bool, budget *legacyScanBudget) error {
	values := make([]sql.RawBytes, len(fields))
	dests := make([]any, len(fields))
	for i := range values {
		dests[i] = &values[i]
	}
	for rows.Next() {
		budget.rows--
		if budget.rows < 0 {
			return ErrAssetCheckIncomplete
		}
		if err := rows.Scan(dests...); err != nil {
			return err
		}
		for i, raw := range values {
			budget.bytes -= len(raw)
			if budget.bytes < 0 {
				return ErrAssetCheckIncomplete
			}
			if len(raw) == 0 {
				continue
			}
			if i < direct {
				id, err := strconv.Atoi(string(raw))
				if err != nil {
					return err
				}
				if _, ok := protected[id]; ok {
					protected[id] = true
				}
				continue
			}
			if fields[i] == "example_assets" {
				var examples []SkillExampleAsset
				if err := json.Unmarshal(raw, &examples); err != nil {
					return err
				}
				for _, item := range examples {
					if _, ok := protected[item.Id]; ok {
						protected[item.Id] = true
					}
				}
				continue
			}
			// 保留大 ID 的十进制文本，避免浮点精度损失或科学计数法导致漏判。
			var root any
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.UseNumber()
			if err := decoder.Decode(&root); err != nil {
				return err
			}
			if len(bytes.TrimSpace(raw[decoder.InputOffset():])) != 0 {
				return errors.New("素材引用 JSON 包含额外内容")
			}
			collectLegacyAssetRefs(root, false, protected)
		}
	}
	return rows.Err()
}

// ReferencesAsset 与删除保护共用字段、数组和字符串 ID 的解析规则。
func ReferencesAsset(v any, id int) bool {
	used := map[int]bool{id: false}
	collectLegacyAssetRefs(v, false, used)
	return used[id]
}

func collectLegacyAssetRefs(v any, assetField bool, protected map[int]bool) {
	switch x := v.(type) {
	case map[string]any:
		for key, child := range x {
			name := strings.ReplaceAll(strings.ToLower(key), "_", "")
			collectLegacyAssetRefs(child, strings.HasSuffix(name, "assetid") || strings.HasSuffix(name, "assetids"), protected)
		}
	case []any:
		for _, child := range x {
			collectLegacyAssetRefs(child, assetField, protected)
		}
	default:
		if assetField {
			forEachAssetID(v, func(id int) {
				if _, ok := protected[id]; ok {
					protected[id] = true
				}
			})
		}
	}
}
