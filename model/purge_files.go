package model

import (
	"context"
	"errors"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 旧 URL 无法用于授予权限，却可能仍由历史页面直接读取。用完整文件名兜底，
// 同名、不同 CDN、带签名的 URL、JSON 转义斜线等宁可保留，不能猜测归属。
// 这里只返回存在性，不从数据库导出用户内容。
func legacyFileUsage(tx *gorm.DB, key string) (bool, error) {
	return historicalFileUsage(tx, key, 0, false, false)
}

// 自动回收不能只看当前活跃对象。包含已完成任务、已删除记录、旧版本、
// 未投影的附件 ID 以及近期解除的引用，入队和消费时都检查。
func mediaFileUsage(tx *gorm.DB, f StorageFile, assetID int, review bool) (bool, error) {
	if assetID <= 0 {
		return true, nil
	}
	var used bool
	query := "SELECT EXISTS(SELECT 1 FROM storage_file_ref WHERE (asset_id=? OR file_id=? OR url_hash=?) " +
		"AND updated_at>=? AND NOT (owner_type='asset' AND owner_id=? AND (active=0 OR (? AND slot IN ('original','cover'))))"
	args := []any{assetID, f.Id, f.URLHash, time.Now().Unix() - MediaRetentionSeconds, assetID, review}
	sourceRetry := f.StorageRetryAt > 0 && f.PurgeMediaId == 0 && f.PurgeAssetId == assetID
	if sourceRetry {
		// 普通来源重试时，已精确退役的任务结果不是近期的新用途。保留任务输入、
		// 其他素材和版本的近期保护，加工文件仍使用原始的完整七天检查。
		query += " AND NOT (active=0 AND COALESCE(asset_id,0)=? AND COALESCE(file_id,0)=? AND COALESCE(url_hash,'')=? AND (" +
			"(owner_type='generation_task' AND slot='result') OR " +
			"(owner_type IN ('compose_job','media_job') AND (slot='output' OR slot LIKE 'output.%'))))"
		args = append(args, assetID, f.Id, f.URLHash)
	}
	err := tx.Raw(query+")", args...).Row().Scan(&used)
	if err != nil || used {
		return used, err
	}
	return historicalFileUsage(tx, f.StorageKey, assetID, review, sourceRetry)
}

func historicalFileUsage(tx *gorm.DB, key string, mediaID int, review, sourceRetry bool) (bool, error) {
	name := path.Base(key)
	if name == "." || len(name) < 8 {
		return true, nil
	}
	cols := map[string]string{
		"user": "setting", "user_prompt": "cover_url result_url",
		"generation_batch": "output_url", "generation_batch_item": "trim_url",
		"work": "template_meta", "work_version": "clone_hints", "banner": "link_url",
		"canvas_chat": "messages", "series_bible": "data", "ugc_submission": "url",
		"asset": "storage_key",
	}
	var number, pattern string
	if mediaID > 0 {
		number = strconv.Itoa(mediaID)
		pattern = legacyIDPattern([]string{number})
		cols["asset"] += " id"
		cols["asset_grant"] = "asset_id from_asset_id"
		cols["generation_batch"] += " output_asset_id"
		cols["shot_review"] = "asset_id"
		cols["style"] = "source_asset_id"
	}
	for table, fields := range storageFields {
		for _, field := range strings.Fields(fields) {
			switch field {
			case "graph", "inputs", "params", "data", "outputs", "package_json", "refs", "looks", "depends", "clips", "ref_urls", "example_assets":
				cols[table] += " " + field
			default:
				if field == "url" || strings.HasSuffix(field, "_url") || (mediaID > 0 && strings.HasSuffix(field, "asset_id")) {
					cols[table] += " " + field
				}
			}
		}
	}
	var tables []string
	for table := range cols {
		tables = append(tables, table)
	}
	sort.Strings(tables)
	var checks []string
	var args []any
	for _, table := range tables {
		var terms []string
		for _, field := range strings.Fields(cols[table]) {
			col := "`" + field + "`"
			if field == "id" || strings.HasSuffix(field, "asset_id") {
				terms = append(terms, col+"=?")
				args = append(args, mediaID)
				continue
			}
			terms = append(terms, "LOCATE(?,"+col+")>0")
			args = append(args, name)
			// 旧设置中的文件名可能使用 JSON Unicode 转义。仅在库内解码比对。
			if mediaID > 0 && table == "user" && field == "setting" {
				terms = append(terms, "IF(JSON_VALID("+col+"),LOCATE(?,JSON_UNQUOTE(JSON_EXTRACT("+col+",'$.avatar')))>0,0)")
				args = append(args, name)
			}
			if mediaID > 0 && field != "url" && !strings.HasSuffix(field, "_url") && field != "storage_key" {
				terms = append(terms, "IF(LOCATE(?,"+col+")>0,"+col+" REGEXP ?,0)")
				idPattern := pattern
				if field == "example_assets" {
					idPattern = legacyExampleIDPattern([]string{number})
				}
				args = append(args, number, idPattern)
			}
		}
		conditions := "(" + strings.Join(terms, " OR ") + ")"
		if sourceRetry && table == "asset_grant" {
			// 普通引入记录退役后保留授权履历，已失效的授权不再代表其他使用方。
			conditions += " AND active=1"
		}
		if review && table == "asset" {
			conditions += " AND id<>?"
			args = append(args, mediaID)
		}
		checks = append(checks, "EXISTS(SELECT 1 FROM `"+table+"` WHERE "+conditions+")")
	}
	var used bool
	err := tx.Raw("SELECT "+strings.Join(checks, " OR "), args...).Row().Scan(&used)
	return used, err
}

const FilePurgeBatchSize = 16

// 除非已经有提交成功的 purge_pending 状态，否则不会触碰任何对象。
// 物理回收使用独立行锁穿过核验和删除。所有写入者对同一对象也获取该锁。
// 崩溃重试须重新验证对象的实际内容，缺失或身份改变时停在人工核查状态。
func CollectPendingFiles(ctx context.Context, remove func(context.Context, StorageFile) error, requested []int) (int, int, error) {
	if !StorageTrackingEnabled(DB) || remove == nil {
		return 0, 0, ErrPurgePaused
	}
	var ids []int
	// nil 只用于主节点定时恢复持久队列；具体请求只能领取本次提交的文件。
	// 空数组不允许退化成全局清理，且单次最多处理 16 个对象。
	q := DB.WithContext(ctx).Model(&StorageFile{}).Where("state=?", FilePurgePending)
	if requested != nil {
		if len(requested) == 0 {
			return 0, 0, nil
		}
		if len(requested) > FilePurgeBatchSize {
			return 0, 0, ErrAssetCheckIncomplete
		}
		q = q.Where("id IN ?", requested)
	}
	if err := q.Order("updated_at,id").Limit(FilePurgeBatchSize).Pluck("id", &ids).Error; err != nil {
		return 0, 0, err
	}
	done, held := 0, 0
	var failure error
	for _, id := range ids {
		if ctx.Err() != nil {
			return done, held, ctx.Err()
		}
		next, err := collectPendingFile(ctx, id, remove)
		if err != nil {
			// 事务已回滚时仅标记待重试原因，不改变清理状态或覆盖其它节点的成功结果。
			DB.WithContext(ctx).Exec("UPDATE storage_file SET purge_reason=?,updated_at=? WHERE id=? AND state=?", storageReason(err, "database"), time.Now().Unix(), id, FilePurgePending)
			failure = err
			continue
		}
		switch next {
		case FilePurged:
			done++
		case FilePurgeHold:
			held++
		}
	}
	return done, held, failure
}

func pendingFileUsage(tx *gorm.DB, f StorageFile) (bool, error) {
	assetID := f.PurgeAssetId
	if f.PurgeMediaId != 0 {
		assetID = f.PurgeMediaId
	}
	var ids []int
	if assetID > 0 {
		ids = []int{assetID}
	}
	used, err := purgeReferences(tx, f, ids)
	if used || err != nil {
		return used, err
	}
	if f.PurgeMediaId != 0 || f.StorageRetryAt > 0 {
		return mediaFileUsage(tx, f, assetID, false)
	}
	return legacyFileUsage(tx, f.StorageKey)
}

func collectPendingFile(parent context.Context, id int, remove func(context.Context, StorageFile) error) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	next := ""
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var f StorageFile
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=? AND state=?", id, FilePurgePending).Take(&f).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if !validPurgeFile(f) {
			f.PurgeReason = "invalid_file"
			next = FilePurgeHold
			return changePurgeState(tx, f, next)
		}
		if f.PurgeAssetId > 0 || f.StorageRetryAt > 0 {
			if !validPurgeReceipt(f) {
				next, f.PurgeReason = FilePurgeHold, "binding_conflict"
				return changePurgeState(tx, f, next)
			}
			ok, err := retiredBinding(tx, f)
			if err != nil {
				return err
			}
			if !ok {
				next, f.PurgeReason = FilePurgeHold, "binding_conflict"
				return changePurgeState(tx, f, next)
			}
		}
		used, err := pendingFileUsage(tx, f)
		if err != nil {
			return err
		}
		if used {
			next, f.PurgeReason = FileReady, "referenced"
		} else if removeErr := remove(ctx, f); removeErr != nil {
			// 实例暂停不等于文件核验失败。保留原始队列等待恢复。
			if errors.Is(removeErr, ErrPurgePaused) {
				return nil
			}
			next, f.PurgeReason = FilePurgeHold, storageReason(removeErr, "delete_failed")
		} else {
			next, f.PurgeReason = FilePurged, "removed"
		}
		return changePurgeState(tx, f, next)
	})
	return next, err
}
