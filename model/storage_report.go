package model

import (
	"errors"
	"time"

	"easytv-api/common"
	"gorm.io/gorm"
)

type AssetImpact struct {
	*AssetTrashResult
	LegacyBytes     int64 `json:"legacy_bytes"`
	RetainedBytes   int64 `json:"retained_bytes"`
	UnresolvedCount int64 `json:"unresolved_count"`
	ReleasableBytes int64 `json:"releasable_bytes"`
}

// Size describes logical rows. No promise of reclaiming shared or historical
// files is made while physical collection is disabled.
func PreviewAssetImpact(userId, teamId int, ids []int) (*AssetImpact, error) {
	result, err := PreviewUserAssets(userId, teamId, ids)
	if err != nil {
		return nil, err
	}
	info := &AssetImpact{AssetTrashResult: result}
	owned := append(append([]int{}, result.Trashed...), result.Protected...)
	if len(owned) == 0 {
		return info, nil
	}
	var rows []Asset
	err = ownedSpaceAssets(userId, teamId).Select("id", "size", "file_id").Where("id IN ?", owned).Find(&rows).Error
	if err != nil {
		return nil, err
	}
	if len(rows) != len(owned) {
		return nil, errors.New("asset selection changed")
	}
	locked := map[int]bool{}
	for _, id := range result.Protected {
		locked[id] = true
	}
	for _, a := range rows {
		info.LegacyBytes += a.Size
		if locked[a.Id] {
			info.RetainedBytes += a.Size
		}
		if a.FileId <= 0 {
			info.UnresolvedCount++
		}
	}
	return info, nil
}

type StorageSummary struct {
	BillableBytes   int64 `json:"billable_bytes"`
	ProjectBytes    int64 `json:"project_bytes"`
	AuxiliaryBytes  int64 `json:"auxiliary_bytes"`
	LegacyBytes     int64 `json:"legacy_bytes"`
	TrackedBytes    int64 `json:"tracked_bytes"`
	TrashBytes      int64 `json:"trash_bytes"`
	UnresolvedCount int64 `json:"unresolved_count"`
	ProtectedCount  int64 `json:"protected_count"`
}

// Scope before deduplication. The same physical file can be charged to two
// independent spaces without revealing the other space's holdings.
func SpaceStorage(userId, teamId int) (StorageSummary, error) {
	var info StorageSummary
	if userId <= 0 || teamId < 0 {
		return info, ErrNotFound
	}
	rows := inAssetLibrarySpace(DB.Unscoped().Model(&Asset{}), userId, teamId).
		Select("id, size, file_id, deleted_at, source, purpose, library_category")
	groups := DB.Table("(?) a", rows).
		Joins("LEFT JOIN storage_file f ON f.id=a.file_id AND f.state = ?", FileReady).
		Select(`f.id, MAX(f.size) AS file_size, MAX(a.deleted_at IS NULL) AS live,
 SUM(IF(a.deleted_at IS NULL,a.size,0)) AS raw_size, SUM(f.id IS NULL) AS missing,
 SUM(IF(a.deleted_at IS NULL AND a.purpose='auxiliary',a.size,0)) AS auxiliary_size,
 SUM(IF(a.deleted_at IS NULL AND COALESCE(a.library_category,'')='' AND COALESCE(a.purpose,'')<>'auxiliary'
 AND (a.source='media' OR a.purpose='project'),a.size,0)) AS project_size,
 SUM(a.deleted_at IS NULL AND EXISTS (SELECT 1 FROM storage_file_ref r
 WHERE r.asset_id=a.id AND r.active=1 AND r.requires_asset=1)) AS protected_rows`).Group("f.id")
	err := DB.Table("(?) summary", groups).Select(`COALESCE(SUM(raw_size),0) AS legacy_bytes,
 COALESCE(SUM(project_size),0) AS project_bytes,COALESCE(SUM(auxiliary_size),0) AS auxiliary_bytes,
 COALESCE(SUM(IF(live=1,file_size,0)),0) AS tracked_bytes,
 COALESCE(SUM(IF(live=0,file_size,0)),0) AS trash_bytes,
 COALESCE(SUM(missing),0) AS unresolved_count,COALESCE(SUM(protected_rows),0) AS protected_count`).Scan(&info).Error
	info.BillableBytes = info.LegacyBytes - info.ProjectBytes - info.AuxiliaryBytes
	return info, err
}

type StorageIssue struct {
	Id        int    `json:"id"`
	State     string `json:"state"`
	Provider  string `json:"provider"`
	Size      int64  `json:"size"`
	CreatedAt int64  `json:"created_at"`
	Reason    string `json:"reason"`
	OwnerType string `json:"owner_type,omitempty"`
	OwnerId   int    `json:"owner_id,omitempty"`
}

type StorageReport struct {
	PurgePending int64          `json:"purge_pending"`
	PurgeHold    int64          `json:"purge_hold"`
	Uploading    int64          `json:"uploading"`
	Unverified   int64          `json:"unverified"`
	Unbound      int64          `json:"unbound"`
	Unresolved   int64          `json:"unresolved"`
	LegacyQueue  int64          `json:"legacy_queue"`
	Total        int64          `json:"total"`
	Items        []StorageIssue `json:"items" gorm:"-"`
}

// Derive incidents from the same database snapshot. Pending uploads are
// visible immediately. Give completed transfers time to bind to their owner.
func StorageIncidents(page *common.PageInfo, now int64) (StorageReport, error) {
	report := StorageReport{Items: []StorageIssue{}}
	err := DB.Transaction(func(tx *gorm.DB) error {
		issues := `SELECT f.id, f.state, f.provider, f.size, f.created_at, IF(f.state='ready','unbound',f.state) AS reason, '' AS owner_type, 0 AS owner_id
  FROM storage_file f WHERE f.state IN ('uploading','unverified','purge_pending','purge_hold') OR
  (f.state='ready' AND f.updated_at<=? AND NOT EXISTS
  (SELECT 1 FROM storage_file_ref r WHERE r.file_id=f.id AND r.active=1))
  UNION ALL SELECT id,'unresolved','',0,updated_at,'unresolved',owner_type,owner_id
  FROM storage_file_ref WHERE active=1 AND COALESCE(file_id,0)=0`
		cutoff := now - int64((15 * time.Minute).Seconds())
		if err := tx.Raw(`SELECT COALESCE(SUM(reason='uploading'),0) AS uploading,
    COALESCE(SUM(reason='unverified'),0) AS unverified,COALESCE(SUM(reason='unbound'),0) AS unbound,
    COALESCE(SUM(reason='purge_pending'),0) AS purge_pending, COALESCE(SUM(reason='purge_hold'),0) AS purge_hold,
    COALESCE(SUM(reason='unresolved'),0) AS unresolved,COUNT(*) AS total
    FROM (`+issues+`) AS i`, cutoff).Scan(&report).Error; err != nil {
			return err
		}
		if err := tx.Model(&StorageGarbage{}).Count(&report.LegacyQueue).Error; err != nil {
			return err
		}
		if page == nil || report.Total == 0 {
			return nil
		}
		return tx.Raw("SELECT * FROM ("+issues+") AS i ORDER BY created_at DESC, reason, id DESC LIMIT ? OFFSET ?", cutoff, page.GetPageSize(), page.GetStartIdx()).Scan(&report.Items).Error
	})
	return report, err
}

// A timed-out transfer is quarantined for review. No worker infers ownership,
// revives a deleted asset, retries an upload, or removes a storage object.
func QuarantineInterruptedUploads(now int64) (int64, error) {
	res := DB.Model(&StorageFile{}).Where("state = ? AND updated_at < ?", FileUploading, now-24*60*60).Limit(200).Update("state", FileUnverified)
	return res.RowsAffected, res.Error
}
