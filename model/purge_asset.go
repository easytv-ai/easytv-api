package model

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"easytv-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	FilePurgePending = "purge_pending"
	FilePurgeHold    = "purge_hold"
	FilePurged       = "purged"
	trashRetention   = 30 * 24 * time.Hour
)

type AssetPurgeResult struct {
	Purged     []int `json:"purged"`
	Retained   []int `json:"retained"`
	Queued     []int `json:"queued"`
	Protected  []int `json:"protected"`
	Missing    []int `json:"missing"`
	Unresolved []int `json:"unresolved"`
	// 只由本次提交在事务内产生，供本实例的清理协程使用。
	PendingFileIDs []int `json:"-"`
	OriginalQueued []int `json:"-"` // 按素材 ID 计，不把仅封面排队算作原件。
}

// 对象身份和文件内容都必须经过登记。原始 key、URL 或单独的资产 ID 不能授权删除。
func validPurgeFile(f StorageFile) bool {
	checksum, err := hex.DecodeString(f.Checksum)
	return f.Id > 0 && f.Size > 0 && f.StorageKey != "" && len(f.URLHash) == 64 && err == nil && len(checksum) == 32 &&
		f.ObjectIdentity == digest(strings.Join([]string{f.Provider, f.Instance, f.Bucket, f.StorageKey}, "\x00"))
}

func matchesPurgeBinding(a Asset, f StorageFile, ref StorageFileRef, cover bool) bool {
	slot, url, id := "original", a.Url, a.FileId
	if cover {
		slot, url, id = "cover", a.CoverUrl, a.CoverFileId
	}
	if !ref.Active || ref.OwnerType != "asset" || ref.OwnerId != a.Id || ref.Slot != slot || ref.URLHash != f.URLHash ||
		ref.FileId != id || id != f.Id || f.State != FileReady || url == "" || f.URLHash != digest(url) || !validPurgeFile(f) {
		return false
	}
	if cover {
		return true
	}
	if a.Source == AssetSourceImport {
		return a.ImportFrom > 0 && a.StorageKey == ""
	}
	return a.ImportFrom == 0 && a.Size == f.Size && a.StorageKey != "" && (f.StorageKey == a.StorageKey ||
		f.Provider == "oss" && strings.HasSuffix(f.StorageKey, "/"+a.StorageKey))
}

func markUserTrash(tx *gorm.DB, teamID int, ids []int) error {
	// 绑定本次软删除的精确时间戳。恢复、重新删除后，过期凭证不能复用。
	return tx.Exec("INSERT INTO storage_change (owner_type,owner_id,team_id,action,created_at,owner_version) "+
		"SELECT 'asset',id,team_id,'trash_30d',?,ROUND(UNIX_TIMESTAMP(deleted_at)*1000000) FROM asset WHERE team_id=? AND id IN ? AND deleted_at IS NOT NULL",
		common.GetTimestamp(), teamID, ids).Error
}

const consentSQL = "EXISTS(SELECT 1 FROM storage_change ch WHERE ch.owner_type='asset' AND ch.owner_id=asset.id AND ch.action='trash_30d' AND ch.team_id=asset.team_id AND ch.owner_version=ROUND(UNIX_TIMESTAMP(asset.deleted_at)*1000000) AND ch.created_at<=?)"

func expiredTrash(tx *gorm.DB, now time.Time) *gorm.DB {
	cutoff := now.Add(-trashRetention)
	return tx.Where("asset.deleted_at<=? AND "+consentSQL, cutoff, cutoff.Unix()).
		Where("NOT " + inTrashProject)
}

type purgeMode uint8

const (
	purgeManual purgeMode = iota
	purgeExpiredTrash
	purgeRemovedSource
	purgeProjectSource
	purgeConfirmedSource
	purgeMedia
	reviewMedia
)

// 同时锁定所有候选行和文件后才检查依赖。拒绝的素材保留在回收站，事务异常则整批回滚。
// queued 仅表示进入持久队列，返回成功不等于文件已经物理释放。
func PurgeUserAssets(ctx context.Context, userID, teamID int, ids []int, expiredOnly bool, canRemove func(StorageFile) bool) (*AssetPurgeResult, error) {
	mode := purgeManual
	if expiredOnly {
		mode = purgeExpiredTrash
	}
	return purgeAssets(ctx, userID, teamID, ids, mode, canRemove)
}

func purgeAssets(ctx context.Context, userID, teamID int, ids []int, mode purgeMode, canRemove func(StorageFile) bool) (*AssetPurgeResult, error) {
	// 提前核验只能在用户刚确认的移除事务中进行，不能单独用旧记录 ID 发起。
	if mode == purgeProjectSource || mode == purgeConfirmedSource {
		return nil, ErrAssetCheckIncomplete
	}
	automaticMedia := mode == purgeMedia || mode == reviewMedia
	if userID <= 0 || teamID < 0 || len(ids) == 0 || len(ids) > 100 || (automaticMedia && len(ids) != 1) {
		return nil, ErrNotFound
	}
	if !StorageTrackingEnabled(DB) || canRemove == nil {
		return nil, ErrPurgePaused
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	batch := assetPurgeBatch{mode: mode, userID: userID, teamID: teamID, ids: ids, canRemove: canRemove}
	err := DB.WithContext(ctx).Transaction(batch.execute, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		if errors.Is(err, ErrNotFound) || errors.Is(err, errMediaReferenced) {
			return nil, err
		}
		return nil, ErrAssetCheckIncomplete
	}
	return &batch.result, nil
}

// 项目彻删和主动清理都在已持有素材及文件锁的事务中复用核验和入队逻辑。
type assetPurgeBatch struct {
	mode                      purgeMode
	userID, teamID, projectID int
	ids                       []int
	canRemove                 func(StorageFile) bool
	result                    AssetPurgeResult
}

func (b *assetPurgeBatch) execute(tx *gorm.DB) error {
	mode, userID, teamID, ids, canRemove := b.mode, b.userID, b.teamID, b.ids, b.canRemove
	automaticMedia := mode == purgeMedia || mode == reviewMedia
	confirmed := mode == purgeProjectSource || mode == purgeConfirmedSource
	source := mode == purgeRemovedSource || confirmed
	if confirmed && ((mode == purgeProjectSource && b.projectID <= 0) || userID <= 0 || teamID < 0 || len(ids) == 0 || len(ids) > AssetRemovalLimit ||
		canRemove == nil || !StorageTrackingEnabled(tx) || tx.Statement.SkipHooks || tx.DryRun) {
		return ErrAssetCheckIncomplete
	}
	result := &b.result
	*result = AssetPurgeResult{Purged: []int{}, Queued: []int{}, Retained: []int{}, Missing: []int{}, Protected: []int{}, Unresolved: []int{}}
	lock := clause.Locking{Strength: "UPDATE"}
	if mode != purgeManual && !confirmed {
		var owner User
		if err := tx.Select("id").Clauses(lock).Where("id=?", userID).Take(&owner).Error; err != nil {
			return wrapNotFound(err)
		}
	}
	if teamID > 0 && !confirmed {
		var member TeamMember
		if err := tx.Clauses(lock).Where("team_id=? AND user_id=?", teamID, userID).Take(&member).Error; err != nil {
			return wrapNotFound(err)
		}
		if member.EffectivePermission() == TeamPermViewer {
			return ErrNotFound
		}
	}
	var assets []Asset
	q := tx.Unscoped().Clauses(lock).Where("user_id=? AND team_id=? AND id IN ?", userID, teamID, ids)
	if !source {
		q = q.Where("deleted_at IS NOT NULL")
	}
	now := time.Now()
	switch mode {
	case purgeManual:
		q = visibleAssets(q)
	case purgeExpiredTrash:
		q = expiredTrash(visibleAssets(q), now)
	case purgeRemovedSource, purgeProjectSource, purgeConfirmedSource:
		q = b.sources(q, now)
	case purgeMedia:
		q = expiredMedia(q, now)
	case reviewMedia:
		q = unreviewedMedia(q, now)
	default:
		return ErrNotFound
	}
	if err := q.Order("id").Find(&assets).Error; err != nil {
		return err
	}
	owned := map[int]bool{}
	var fileIDs, candidates []int
	for _, a := range assets {
		if automaticMedia {
			if a.UserId != userID || a.TeamId != teamID || a.Id != ids[0] {
				return ErrNotFound
			}
			if mode == purgeMedia && !mediaPurgeEligible(a, now) {
				return errMediaReferenced
			}
			if mode == reviewMedia && (a.MediaPurgeProof != "" || a.MediaReviewedAt != 0 || !validMediaOrigin(a, now.Unix(), true)) {
				return errMediaReferenced
			}
		}
		owned[a.Id] = true
		candidates = append(candidates, a.Id)
		if a.FileId > 0 {
			fileIDs = append(fileIDs, a.FileId)
		}
		if a.CoverFileId > 0 {
			fileIDs = append(fileIDs, a.CoverFileId)
		}
	}
	for _, id := range ids {
		if !owned[id] {
			result.Missing = append(result.Missing, id)
		}
	}
	if len(assets) == 0 {
		return nil
	}
	var files []StorageFile
	if len(fileIDs) > 0 {
		if err := tx.Clauses(lock).Where("id IN ?", fileIDs).Order("id").Find(&files).Error; err != nil {
			return err
		}
	}
	byID := map[int]StorageFile{}
	for _, f := range files {
		if f.State == FileReady && validPurgeFile(f) && canRemove(f) {
			byID[f.Id] = f
		}
	}
	var refs []StorageFileRef
	if err := tx.Where("owner_type='asset' AND owner_id IN ? AND active=1", candidates).Find(&refs).Error; err != nil {
		return err
	}
	bindings := map[int]bindingSet{}
	for _, r := range refs {
		if bindings[r.OwnerId] == nil {
			bindings[r.OwnerId] = bindingSet{}
		}
		bindings[r.OwnerId][r.Slot] = r
	}
	blocked, err := blockedAssetIdsTx(tx, candidates)
	if err != nil {
		return err
	}
	protected := map[int]bool{}
	for _, id := range candidates {
		protected[id] = false
	}
	for _, id := range blocked {
		protected[id] = true
	}
	if err := legacyAssetProtection(tx, candidates, protected); err != nil {
		return err
	}
	if confirmed {
		// 已确认清理的原件不再等待解绑保护期，但当前仍有引用或未能复核的必须保留。
		state, err := lifecycleState(tx, candidates)
		if err != nil {
			return err
		}
		for _, id := range candidates {
			if flag, ok := state[id]; !ok || flag.Used {
				protected[id] = true
			}
		}
	} else if mode == purgeRemovedSource {
		if err := recheckSourceRetention(tx, assets, now.Unix(), protected); err != nil {
			return err
		}
	}
	groups := map[int][]int{}
	for _, a := range assets {
		if protected[a.Id] {
			result.Protected = append(result.Protected, a.Id)
			continue
		}
		refs := bindings[a.Id]
		hasCover := a.CoverUrl != "" || a.CoverFileId > 0
		if !matchesPurgeBinding(a, byID[a.FileId], refs["original"], false) ||
			hasCover && !matchesPurgeBinding(a, byID[a.CoverFileId], refs["cover"], true) ||
			(!hasCover && len(refs) != 1) || (hasCover && len(refs) != 2) {
			result.Unresolved = append(result.Unresolved, a.Id)
			continue
		}
		if a.Source == AssetSourceImport {
			var count int64
			grant := tx.Model(&AssetGrant{}).Where("asset_id=? AND from_asset_id=? AND team_id=? AND user_id=? AND purpose='import'", a.Id, a.ImportFrom, a.TeamId, a.UserId)
			if confirmed {
				grant = grant.Where("active=1")
			}
			if err := grant.Count(&count).Error; err != nil {
				return err
			}
			if count != 1 {
				result.Unresolved = append(result.Unresolved, a.Id)
				continue
			}
		}
		if source {
			if !confirmed && a.RetentionPolicy <= 0 && !ordinaryBindingsVerified(a, byID, refs) {
				result.Unresolved = append(result.Unresolved, a.Id)
				continue
			}
			if err := retireAssetOutputs(tx, a); err != nil {
				return err
			}
		}
		result.Purged = append(result.Purged, a.Id)
		groups[a.FileId] = append(groups[a.FileId], a.Id)
		if hasCover && a.CoverFileId != a.FileId {
			groups[a.CoverFileId] = append(groups[a.CoverFileId], a.Id)
		}
	}
	if len(result.Purged) == 0 {
		return nil
	}
	if automaticMedia {
		ok, err := recycleProof(tx, &assets[0], now.Unix())
		if err != nil {
			return err
		}
		if !ok {
			return errMediaReferenced
		}
		if mode == reviewMedia {
			result.Purged = nil
			return registerHistoricalMedia(tx, assets[0], files, time.Now())
		}
	} else {
		if err := tx.Model(&AssetGrant{}).Where("asset_id IN ?", result.Purged).Update("active", false).Error; err != nil {
			return err
		}
	}
	remove := tx.Unscoped()
	if source {
		remove = b.sources(remove, now).Where("id IN ? AND user_id=? AND team_id=?", result.Purged, userID, teamID)
	} else {
		remove = remove.Where("id IN ? AND deleted_at IS NOT NULL AND user_id=? AND team_id=?", result.Purged, userID, teamID)
	}
	res := remove.Delete(&Asset{})
	if res.Error != nil {
		return res.Error
	}
	if int(res.RowsAffected) != len(result.Purged) {
		return ErrAssetCheckIncomplete
	}
	retained, queued := map[int]bool{}, map[int]bool{}
	for _, f := range files {
		related := groups[f.Id]
		if len(related) == 0 {
			continue
		}
		keep, err := purgeReferences(tx, f, related)
		if err != nil {
			return err
		}
		if mode == purgeMedia {
			if !keep {
				keep, err = mediaFileUsage(tx, f, related[0], false)
				if err != nil {
					return err
				}
			}
			if keep {
				return errMediaReferenced
			}
			f.PurgeMediaId = related[0]
		}
		// 同批多条记录共用文件时，按加锁顺序选取一份真实的退役凭证。
		// 旧的 shared 标记不补授权。任何复核仍须检查文件的全部历史绑定。
		f.PurgeAssetId, f.PurgeSlot = 0, "shared"
		f.PurgeUserId, f.PurgeTeamId = userID, teamID
		if len(related) == 1 || source {
			f.PurgeAssetId = related[0]
			f.PurgeSlot = "original"
			if bindings[f.PurgeAssetId]["original"].FileId != f.Id {
				f.PurgeSlot = "cover"
			}
		}
		if keep && source {
			r := tx.Model(&StorageFile{}).Where("id=? AND state=? AND object_identity=?", f.Id, FileReady, f.ObjectIdentity).Updates(map[string]any{
				"purge_asset_id": f.PurgeAssetId, "purge_user_id": userID, "purge_team_id": teamID, "purge_slot": f.PurgeSlot, "purge_reason": "referenced",
			})
			if r.Error != nil {
				return r.Error
			}
			if r.RowsAffected != 1 {
				return ErrAssetCheckIncomplete
			}
		} else if !keep {
			if err := changePurgeState(tx, f, FilePurgePending); err != nil {
				return err
			}
			result.PendingFileIDs = append(result.PendingFileIDs, f.Id)
		}
		for _, id := range related {
			if keep {
				retained[id] = true
			} else {
				queued[id] = true
				if bindings[id]["original"].FileId == f.Id {
					result.OriginalQueued = append(result.OriginalQueued, id)
				}
			}
		}
	}
	for _, id := range result.Purged {
		if retained[id] {
			result.Retained = append(result.Retained, id)
		}
		if queued[id] {
			result.Queued = append(result.Queued, id)
		}
	}
	return nil
}

// 提前复核只接收本次锁定、确认且已移除最后入口的记录。普通巡检仍走原到期条件。
func (b *assetPurgeBatch) sources(q *gorm.DB, now time.Time) *gorm.DB {
	if b.mode == purgeConfirmedSource {
		return q.Where("deleted_at IS NULL AND source_removed_at>0 AND source_remove_reason IN ('manual','project') AND NOT "+inTrashProject).
			Where("file_id>0 AND COALESCE(library_category,'')='' AND COALESCE(purpose,'')='' AND source IN ?", []string{AssetSourceUpload, AssetSourceImport, AssetSourceGenerated, AssetSourceCompose}).
			Where("(retention_policy>0 OR (COALESCE(retention_policy,0)=0 AND COALESCE(source_expires_at,0)=0))")
	}
	if b.mode == purgeProjectSource {
		return q.Where("project_id=0 AND origin_project_id=? AND deleted_at IS NULL AND source_remove_reason='project' AND source_removed_at>0 AND retention_policy>0", b.projectID).
			Where("file_id>0 AND COALESCE(library_category,'')='' AND COALESCE(purpose,'')='' AND source IN ?", []string{AssetSourceUpload, AssetSourceImport, AssetSourceGenerated, AssetSourceCompose})
	}
	return expiredRemovedSources(q, now)
}

// 只检查显式挂载文件 ID、精确 URL 指纹和仍有效的独立副本授权。
// 真实清理前还会二次检查旧版 URL、封面、文档字段及未登记的历史副本。
func purgeReferences(tx *gorm.DB, f StorageFile, assetIDs []int) (bool, error) {
	return purgeReferencesExcept(tx, f, assetIDs, 0)
}

// 首次复核时原始行仍在。仅排除刚刚锁定且精确核验过的自身绑定，实际销毁时不排除任何行。
func purgeReferencesExcept(tx *gorm.DB, f StorageFile, assetIDs []int, self int) (bool, error) {
	var keep bool
	sqlText := "SELECT EXISTS(SELECT 1 FROM storage_file_ref r WHERE " + lifecycleLive + " AND (r.file_id=? OR r.url_hash=?)"
	args := []any{f.Id, f.URLHash}
	if self > 0 {
		sqlText += " AND NOT (owner_type='asset' AND owner_id=? AND slot IN ('original','cover'))"
		args = append(args, self)
	}
	sqlText += ") OR EXISTS(SELECT 1 FROM storage_file WHERE id<>? AND (url_hash=? OR (provider=? AND bucket=? AND storage_key=?))) OR " +
		"EXISTS(SELECT 1 FROM asset WHERE (file_id=? OR cover_file_id=?)"
	args = append(args, f.Id, f.URLHash, f.Provider, f.Bucket, f.StorageKey, f.Id, f.Id)
	if self > 0 {
		sqlText += " AND id<>?"
		args = append(args, self)
	}
	sqlText += ")"
	if len(assetIDs) > 0 {
		sqlText += " OR EXISTS(SELECT 1 FROM storage_file_ref r WHERE " + lifecycleLive + " AND r.asset_id IN ?) OR EXISTS(SELECT 1 FROM asset_grant WHERE active=1 AND from_asset_id IN ?) OR EXISTS(SELECT 1 FROM asset WHERE import_from IN ?)"
		args = append(args, assetIDs, assetIDs, assetIDs)
	}
	if self == 0 {
		// 副本可能已先后退役。只保存过素材 ID 的活跃引用、暂存引用或独立授权也必须保留。
		sqlText += " OR EXISTS(SELECT 1 FROM storage_file_ref b WHERE b.file_id=? AND b.url_hash=? AND b.owner_type='asset' AND b.active=0 AND b.slot IN ('original','cover') AND (" +
			"EXISTS(SELECT 1 FROM storage_file_ref r WHERE r.asset_id=b.owner_id AND " + lifecycleLive + ") OR " +
			"EXISTS(SELECT 1 FROM asset_grant g WHERE g.from_asset_id=b.owner_id AND g.active=1) OR " +
			"EXISTS(SELECT 1 FROM asset a WHERE a.import_from=b.owner_id)))"
		args = append(args, f.Id, f.URLHash)
	}
	err := tx.Raw(sqlText, args...).Row().Scan(&keep)
	return keep, err
}

func changePurgeState(tx *gorm.DB, f StorageFile, next string) error {
	changes := map[string]any{"state": next, "purge_reason": f.PurgeReason}
	if next != FilePurgePending {
		changes["storage_retry_at"] = nil
	}
	if next == FilePurgePending {
		changes["purge_reason"] = nil
		changes["purge_asset_id"] = f.PurgeAssetId
		changes["purge_user_id"] = f.PurgeUserId
		changes["purge_team_id"] = f.PurgeTeamId
		changes["purge_slot"] = f.PurgeSlot
	}
	if f.PurgeMediaId > 0 {
		if next == FileReady {
			changes["purge_media_id"] = nil
		} else if next == FilePurgePending {
			changes["purge_media_id"] = f.PurgeMediaId
		}
	}
	res := tx.Model(&StorageFile{}).Where("id=? AND state=? AND object_identity=?", f.Id, f.State, f.ObjectIdentity).Updates(changes)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return ErrAssetCheckIncomplete
	}
	return nil
}

// 两处都移除且保护期已满，才进入与旧回收流程相同的文件身份和业务引用核验。
// 候选查询、持锁复查、最终移除共用条件，重新收录或刚刚取消收录都会阻止本次回收。
func expiredRemovedSources(tx *gorm.DB, now time.Time) *gorm.DB {
	// 旧策略可能已将项目中的素材标记为 expired。项目仍在时也保护这些文件；
	// 已主动移除的记录继续按原来的引用和保护期复核。
	return tx.Where("deleted_at IS NULL AND source_removed_at > 0 AND source_removed_at <= ? AND recycle_after > 0 AND recycle_after <= ?",
		now.Add(-trashRetention).Unix(), now.Unix()).
		Where("((source_remove_reason IN ('manual','project') AND NOT "+inTrashProject+") OR (source_remove_reason='expired' AND retention_policy>0 AND NOT "+projectRetainsSource+"))").
		Where("COALESCE(library_category,'') = '' AND COALESCE(purpose,'') = '' AND source IN ?",
			[]string{AssetSourceUpload, AssetSourceImport, AssetSourceGenerated, AssetSourceCompose})
}

func PurgeRemovedAssetSources(ctx context.Context, after int, canRemove func(StorageFile) bool) (int, error) {
	q := expiredRemovedSources(DB.WithContext(ctx).Where("id>?", after), time.Now())
	return purgeAssetPage(ctx, q, after, purgeRemovedSource, canRemove)
}

// 限量、按 ID 前进，避免受保护的条目长期占满第一页。用户原有回收站没有过期凭证。
func PurgeExpiredUserTrash(ctx context.Context, after int, canRemove func(StorageFile) bool) (int, error) {
	q := expiredTrash(visibleAssets(DB.WithContext(ctx).Unscoped().Where("id>?", after)), time.Now())
	return purgeAssetPage(ctx, q, after, purgeExpiredTrash, canRemove)
}

func purgeAssetPage(ctx context.Context, q *gorm.DB, after int, mode purgeMode, canRemove func(StorageFile) bool) (int, error) {
	const limit = 32
	var assets []Asset
	if err := q.Select("id,user_id,team_id").Order("id").Limit(limit).Find(&assets).Error; err != nil {
		return after, err
	}
	groups := map[[2]int][]int{}
	for _, a := range assets {
		k := [2]int{a.UserId, a.TeamId}
		groups[k] = append(groups[k], a.Id)
	}
	var failure error
	for scope, ids := range groups {
		if _, err := purgeAssets(ctx, scope[0], scope[1], ids, mode, canRemove); err != nil && !errors.Is(err, ErrNotFound) {
			failure = err
		}
	}
	if len(assets) == limit {
		return assets[len(assets)-1].Id, failure
	}
	return 0, failure
}
