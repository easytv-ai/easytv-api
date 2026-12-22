package model

import (
	"context"
	"database/sql"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type RetentionPreview struct {
	Scanned    int   `json:"scanned"`
	Eligible   int   `json:"eligible"`
	Protected  int   `json:"protected"`
	Unresolved int   `json:"unresolved"`
	Bytes      int64 `json:"bytes"`
	Expiring   int   `json:"expiring"`
	Limited    bool  `json:"limited"`
}

// Only explicitly versioned, normal sources can expire. Legacy records and
// project-only/auxiliary files stay in their respective recovery programs.
func lifecycleCandidates(tx *gorm.DB, until int64) *gorm.DB {
	return tx.Model(&Asset{}).Where("retention_policy>0 AND source_expires_at>0 AND source_expires_at<=? AND source_removed_at IS NULL", until).
		Where("COALESCE(purpose,'')='' AND source IN ?", []string{AssetSourceGenerated, AssetSourceCompose, AssetSourceUpload, AssetSourceImport}).
		Where("COALESCE(project_id,0)=0 AND NOT " + projectRetainsSource)
}

func PreviewRetention(ctx context.Context) (RetentionPreview, error) {
	var preview RetentionPreview
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	p, err := ReadRetentionPolicy()
	if err != nil {
		return preview, err
	}
	now := time.Now().Unix()
	// Bound the dry run. It neither writes reservations nor advances the scanner.
	err = DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var rows []Asset
		until := now + int64(p.NoticeDays)*daySeconds
		if err := lifecycleCandidates(tx, until).Order("source_expires_at, id").Limit(501).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) > 500 {
			rows = rows[:500]
			preview.Limited = true
		}
		seen := map[int]bool{}
		for i := 0; i < len(rows); i += 50 {
			part := rows[i:min(i+50, len(rows))]
			if err := checkLifecyclePage(tx, p, now, part, &preview, seen); err != nil {
				return err
			}
		}
		return nil
	}, &sql.TxOptions{ReadOnly: true})
	return preview, err
}

func checkLifecyclePage(tx *gorm.DB, p RetentionPolicy, now int64, rows []Asset, preview *RetentionPreview, seen map[int]bool) error {
	if len(rows) == 0 {
		return nil
	}
	if !StorageTrackingEnabled(tx) {
		return ErrAssetCheckIncomplete
	}
	var ids, files []int
	for _, a := range rows {
		ids = append(ids, a.Id)
		files = append(files, a.FileId)
	}
	flags, err := lifecycleState(tx, ids)
	if err != nil {
		return err
	}
	protected := map[int]bool{}
	// The legacy document parser only marks IDs in its candidate set.
	for _, id := range ids {
		protected[id] = false
	}
	if err := legacyAssetProtection(tx, ids, protected); err != nil {
		return err
	}
	var physical []StorageFile
	if err := tx.Where("id IN ? AND state=?", files, FileReady).Find(&physical).Error; err != nil {
		return err
	}
	byID := map[int]StorageFile{}
	for _, f := range physical {
		byID[f.Id] = f
	}
	var refs []StorageFileRef
	if err := tx.Where("owner_type='asset' AND slot='original' AND owner_id IN ? AND active=1", ids).Find(&refs).Error; err != nil {
		return err
	}
	originals := map[int]StorageFileRef{}
	for _, r := range refs {
		originals[r.OwnerId] = r
	}
	// 旧项目封面、画布与时间线可能只存了 URL，没有素材 ID 或文件投影。
	// 仅对可能到期的这一小批文件核验，避免未能核实的记录先从历史消失。
	var verify []int
	for _, a := range rows {
		flag, known := flags[a.Id]
		if known && a.ProjectId == 0 && a.LibraryCategory == "" && !protected[a.Id] && !flag.Used && !flag.ProjectRetained &&
			matchesPurgeBinding(a, byID[a.FileId], originals[a.Id], false) {
			verify = append(verify, a.Id)
		}
	}
	verified := map[int]bool{}
	if len(verify) > 0 {
		urlSQL, args := legacyCanvasURL(nil)
		var checks []struct {
			Id     int
			Pinned bool
		}
		if err := tx.Model(&Asset{}).Select("id, ("+urlSQL+") AS pinned", args...).Where("id IN ?", verify).Where(legacyScopeSQL).Scan(&checks).Error; err != nil {
			return err
		}
		for _, c := range checks {
			protected[c.Id], verified[c.Id] = c.Pinned, true
		}
	}
	for _, a := range rows {
		flag, known := flags[a.Id]
		f := byID[a.FileId]
		deadline := retentionDeadline(a, flag.Released, p)
		if preview != nil {
			preview.Scanned++
		}
		switch {
		case protected[a.Id] || a.LibraryCategory != "" || flag.Used || flag.ProjectRetained:
			if preview != nil {
				preview.Protected++
			}
		case !known || !verified[a.Id] || deadline == 0:
			if preview != nil {
				preview.Unresolved++
			}
		case deadline > now:
			if preview != nil {
				if deadline <= now+int64(p.NoticeDays)*daySeconds {
					preview.Expiring++
				}
			} else if deadline > a.SourceExpiresAt {
				if err := tx.Model(&a).Updates(map[string]any{"last_unreferenced_at": max(a.LastUnreferencedAt, flag.Released), "source_expires_at": deadline}).Error; err != nil {
					return err
				}
			}
		case preview != nil:
			preview.Eligible++
			if !seen[f.Id] {
				// Exclude shared physical objects from the conservative estimate.
				var n int64
				if err := tx.Unscoped().Model(&Asset{}).Where("id<>? AND (file_id=? OR cover_file_id=?)", a.Id, f.Id, f.Id).Count(&n).Error; err != nil {
					return err
				}
				if n == 0 {
					preview.Bytes += f.Size
				}
				seen[f.Id] = true
			}
		default:
			if !p.Enabled {
				return ErrPurgePaused
			}
			res := lifecycleCandidates(tx, now).Where("id=? AND COALESCE(library_category,'')='' AND NOT "+lifecycleUsed, a.Id).
				Updates(map[string]any{"source_removed_at": now, "source_remove_reason": "expired", "recycle_after": gorm.Expr("GREATEST(COALESCE(recycle_after,0),?)", now+int64(p.GraceDays)*daySeconds)})
			if res.Error != nil {
				return res.Error
			}
		}
	}
	return nil
}

// Evaluate one page at a time. A skipped or protected row must not starve
// later rows. Locks and fresh reads prevent racing a library/graph save.
func SweepAssetSources(ctx context.Context, p RetentionPolicy, after int) (int, error) {
	if !p.AutomaticDue(time.Now().Unix()) || !StorageTrackingEnabled(DB) {
		return after, ErrPurgePaused
	}
	now := time.Now().Unix()
	var ids []int
	if err := lifecycleCandidates(DB.WithContext(ctx), now).Where("id>? AND COALESCE(library_category,'')=''", after).
		Order("id").Limit(50).Pluck("id", &ids).Error; err != nil {
		return after, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	next := 0
	if len(ids) == 50 {
		next = ids[len(ids)-1]
	}
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := checkSweepPolicy(tx, p); err != nil {
			return err
		}
		var rows []Asset
		if err := lifecycleCandidates(tx, now).Clauses(clause.Locking{Strength: "UPDATE"}).Where("id IN ?", ids).Order("id").Find(&rows).Error; err != nil {
			return err
		}
		return checkLifecyclePage(tx, p, now, rows, nil, nil)
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	return next, err
}
