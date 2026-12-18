package model

import (
	"context"
	"errors"
	"reflect"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 仅修复缺失的登记，绝不重写已有文件身份、删除时间、收录状态或清理凭证。
const missingRegistration = `id>? AND created_at>0 AND created_at<=? AND user_id>0 AND team_id>=0
 AND source IN ('media','upload','generated','compose') AND import_from=0
 AND media_purge_proof IS NULL AND media_reviewed_at IS NULL
 AND (COALESCE(file_id,0)=0 OR NOT EXISTS (SELECT 1 FROM storage_file_ref r WHERE r.owner_type='asset' AND r.owner_id=asset.id AND r.slot='original' AND r.file_id>0)
 OR (cover_url<>'' AND (COALESCE(cover_file_id,0)=0 OR NOT EXISTS (SELECT 1 FROM storage_file_ref r WHERE r.owner_type='asset' AND r.owner_id=asset.id AND r.slot='cover' AND r.file_id>0))))`

type HistoryProbe func(context.Context, Asset) ([]StorageFile, error)

// 无法核验和查询出错均跳过当前记录。游标循环，问题记录不会挡住下一页。
func ReconcileHistoricalAssets(ctx context.Context, after int, probe HistoryProbe, allowed func(StorageFile) bool) (next, registered, held int, err error) {
	if !StorageTrackingEnabled(DB) {
		return after, 0, 0, ErrPurgePaused
	}
	return reconcileHistoryPage(ctx, DB.WithContext(ctx).Unscoped(), after, probe, allowed)
}

func reconcileHistoryPage(ctx context.Context, q *gorm.DB, after int, probe HistoryProbe, allowed func(StorageFile) bool) (next, registered, held int, err error) {
	if !StorageTrackingEnabled(DB) || probe == nil || allowed == nil {
		return after, 0, 0, ErrPurgePaused
	}
	const page = 4
	var rows []Asset
	if err = q.Where(missingRegistration, after, time.Now().Unix()-MediaRetentionSeconds).Order("id").Limit(page).Find(&rows).Error; err != nil {
		return after, 0, 0, err
	}
	next = after
	for _, a := range rows {
		if ctx.Err() != nil {
			return next, registered, held, ctx.Err()
		}
		next = a.Id
		hold := func(reason string) {
			held++
			if logErr := recordStorageCheck(ctx, a, reason); logErr != nil {
				err = logErr
			}
		}
		if !historicalAssetEligible(a) {
			switch {
			case a.StorageKey == "" || a.Url == "":
				hold("missing_path")
			case a.Size <= 0:
				hold("missing_size")
			default:
				hold("unsupported")
			}
			continue
		}
		// 不持数据库锁读大文件。重新加锁后逐字段比对快照。
		files, readErr := probe(ctx, a)
		if readErr != nil {
			hold(storageReason(readErr, "read_failed"))
			continue
		}
		writeErr := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			return bindHistoricalAsset(tx, a, files, allowed)
		})
		if writeErr != nil {
			hold(storageReason(writeErr, "database"))
			var problem storageProblem
			if !errors.As(writeErr, &problem) && !errors.Is(writeErr, ErrAssetCheckIncomplete) && !errors.Is(writeErr, gorm.ErrRecordNotFound) {
				err = writeErr
			}
		} else {
			registered++
		}
	}
	if len(rows) < page {
		next = 0
	}
	return
}

func historicalAssetEligible(a Asset) bool {
	if a.Id <= 0 || a.UserId <= 0 || a.TeamId < 0 || a.CreatedAt <= 0 || a.Size <= 0 || a.ImportFrom != 0 ||
		a.FileId < 0 || a.CoverFileId < 0 || (a.CoverUrl == "" && a.CoverFileId != 0) ||
		a.StorageKey == "" || a.Url == "" || a.MediaPurgeProof != "" || a.MediaReviewedAt != 0 {
		return false
	}
	switch a.Source {
	case AssetSourceMedia:
		return a.Purpose == "" || a.IsAuxiliary()
	case AssetSourceUpload, AssetSourceGenerated, AssetSourceCompose:
		return a.Purpose == ""
	}
	return false
}

func bindHistoricalAsset(tx *gorm.DB, snapshot Asset, files []StorageFile, allowed func(StorageFile) bool) error {
	if !historicalAssetEligible(snapshot) || len(files) != 1 && len(files) != 2 || (snapshot.CoverUrl != "") != (len(files) == 2) {
		return ErrAssetCheckIncomplete
	}
	lock := clause.Locking{Strength: "UPDATE"}
	var user User
	if err := tx.Clauses(lock).Select("id").Where("id=? AND status=1", snapshot.UserId).Take(&user).Error; err != nil {
		return err
	}
	if snapshot.TeamId > 0 {
		var team Team
		if err := tx.Clauses(lock).Select("id").Where("id=? AND owner_id=?", snapshot.TeamId, user.Id).Take(&team).Error; err != nil {
			return err
		}
		var member TeamMember
		if err := tx.Clauses(lock).Where("team_id=? AND user_id=?", team.Id, user.Id).Take(&member).Error; err != nil {
			return err
		}
		if member.EffectivePermission() == TeamPermViewer {
			return CheckScope
		}
	}
	var a Asset
	if err := tx.Unscoped().Clauses(lock).Where("id=?", snapshot.Id).Take(&a).Error; err != nil {
		return err
	}
	if !reflect.DeepEqual(a, snapshot) {
		return CheckSnapshot
	}
	var before []StorageFileRef
	if err := tx.Clauses(lock).Where("owner_type='asset' AND owner_id=?", a.Id).Find(&before).Error; err != nil {
		return err
	}
	previous := bindingSet{}
	for _, r := range before {
		if !r.Active || r.AssetId != 0 || r.RequiresAsset || r.Slot != "original" && (r.Slot != "cover" || a.CoverUrl == "") {
			return CheckBinding
		}
		previous[r.Slot] = r
	}
	fields := map[string]any{"storage_check": "registered", "storage_checked_at": time.Now().Unix(), "storage_retry_at": nil}
	for i, f := range files {
		slot, column, id, url := "original", "file_id", a.FileId, a.Url
		if i == 1 {
			slot, column, id, url = "cover", "cover_file_id", a.CoverFileId, a.CoverUrl
		}
		if f.Id != 0 || f.State != FileReady || f.PurgeMediaId != 0 || f.URLHash != digest(url) || len(f.HistoricalStamp) != 64 || !allowed(f) {
			return CheckDestination
		}
		prior, exists := previous[slot]
		if exists && prior.URLHash != f.URLHash {
			return CheckBinding
		}
		var matches []StorageFile
		if err := tx.Clauses(lock).Where("object_identity=? OR url_hash=? OR (provider=? AND bucket=? AND storage_key=?)", f.ObjectIdentity, f.URLHash, f.Provider, f.Bucket, f.StorageKey).Limit(2).Find(&matches).Error; err != nil {
			return err
		}
		switch len(matches) {
		case 0:
			if id != 0 || prior.FileId != 0 {
				return CheckBinding
			}
			if err := tx.Create(&f).Error; err != nil {
				return err
			}
		case 1:
			old := matches[0]
			if old.State != FileReady || old.PurgeMediaId != 0 || old.ObjectIdentity != f.ObjectIdentity || old.URLHash != f.URLHash || old.Checksum != f.Checksum || old.Size != f.Size ||
				(old.HistoricalStamp != "" && old.HistoricalStamp != f.HistoricalStamp) || (id != 0 && old.Id != id) || (prior.FileId != 0 && old.Id != prior.FileId) {
				return CheckConflict
			}
			// 原件已登记、但资产行或引用缺失时，同样保留本次源站证据。
			// 不允许覆盖已有代次或改变文件状态。
			if old.HistoricalStamp == "" {
				res := tx.Model(&StorageFile{}).Where("id=? AND state=? AND COALESCE(historical_stamp,'')=''", old.Id, FileReady).UpdateColumn("historical_stamp", f.HistoricalStamp)
				if res.Error != nil {
					return res.Error
				}
				if res.RowsAffected != 1 {
					return ErrAssetCheckIncomplete
				}
				old.HistoricalStamp = f.HistoricalStamp
			}
			f = old
		default:
			return CheckAmbiguous
		}
		if i == 0 {
			a.FileId = f.Id
		} else {
			a.CoverFileId = f.Id
		}
		ref := StorageFileRef{OwnerType: "asset", OwnerId: a.Id, Slot: slot, FileId: f.Id, URLHash: f.URLHash, Active: true}
		if !matchesPurgeBinding(a, f, ref, i == 1) {
			return CheckBinding
		}
		if id == 0 {
			fields[column] = f.Id
		}
		if !exists {
			if err := tx.Create(&ref).Error; err != nil {
				return err
			}
		} else if prior.FileId == 0 {
			res := tx.Model(&StorageFileRef{}).Where("id=? AND active=1 AND COALESCE(file_id,0)=0", prior.Id).Update("file_id", f.Id)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				return ErrAssetCheckIncomplete
			}
		}
	}
	// 已显式登记核验过的绑定，不让投影回调按 URL 重新推断。
	res := tx.Session(&gorm.Session{SkipHooks: true}).Table("asset").Where("id=?", a.Id).Updates(fields)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return ErrAssetCheckIncomplete
	}
	return tx.Create(&StorageChange{OwnerType: "asset", OwnerId: a.Id, TeamId: &a.TeamId, Action: "auto_reconcile"}).Error
}
