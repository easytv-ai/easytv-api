package model

import (
	"context"
	"errors"
	"time"

	"easytv-api/common"
	"gorm.io/gorm"
)

// The ledger counts each storage_file once. A file can have many asset rows
// (including cross-space imports) and references. Group both before joining.
type StorageDay struct {
	Day      string `json:"day"`
	Added    int64  `json:"added"`
	Released int64  `json:"released"`
}

type AdminStorageReport struct {
	Files          int64              `json:"files"`
	Bytes          int64              `json:"bytes"`
	LibraryBytes   int64              `json:"library_bytes"`
	ProtectedBytes int64              `json:"protected_bytes"`
	PendingBytes   int64              `json:"pending_bytes"`
	Held           int64              `json:"held"`
	Unverified     int64              `json:"unverified"`
	BySource       map[string]int64   `json:"by_source"`
	ByType         map[string]int64   `json:"by_type"`
	Days           []StorageDay       `json:"days"`
	Scope          *StorageScopeUsage `json:"scope,omitempty"`
}

type StorageScopeUsage struct {
	UserID int   `json:"user_id"`
	TeamID int   `json:"team_id"`
	Files  int64 `json:"files"`
	Bytes  int64 `json:"bytes"`
}

// Primary file usage and type have one representative per file. A native
// binding outranks an import. Files with no asset row include operational
// uploads, covers and unattached objects and must not imply orphan status.
const adminFileTotals = `
SELECT f.state, COALESCE(a.kind,'other') AS kind, COALESCE(a.src,'other') AS src,
 COUNT(*) AS files, COALESCE(SUM(f.size),0) AS bytes,
 COALESCE(SUM(IF(a.saved=1,f.size,0)),0) AS library_bytes,
 COALESCE(SUM(IF(a.saved=1 OR r.file_id IS NOT NULL,f.size,0)),0) AS protected_bytes
FROM storage_file f
LEFT JOIN (
 SELECT file_id,
 MAX(IF(type IN ('image','audio','video'),type,'other')) AS kind,
 COALESCE(MAX(CASE WHEN source IN ('generated','compose') THEN 'generated'
 WHEN source='upload' THEN 'upload' WHEN purpose='auxiliary' THEN 'auxiliary'
 WHEN source='media' OR purpose='project' THEN 'media' END),'other') AS src,
 MAX(IF(deleted_at IS NULL AND library_category<>'',1,0)) AS saved
 FROM asset WHERE file_id>0 GROUP BY file_id
) a ON a.file_id=f.id
LEFT JOIN (
 SELECT DISTINCT file_id FROM storage_file_ref WHERE active=1 AND requires_asset=1 AND file_id>0
) r ON r.file_id=f.id
WHERE f.state<>'purged'
GROUP BY f.state, a.kind, a.src`

// Time buckets use UTC+8 regardless of the MySQL connection time zone.
// A release only exists after the storage service confirms deletion.
const adminStorageTrend = `
SELECT (ts-?) DIV 86400 AS bucket, SUM(added) AS added, SUM(released) AS released
FROM (
 SELECT created_at AS ts, size AS added, 0 AS released FROM storage_file
 WHERE created_at>=? AND state IN ('ready','purge_pending','purge_hold','purged')
 UNION ALL
 SELECT updated_at AS ts, 0 AS added, size AS released FROM storage_file
 WHERE updated_at>=? AND state='purged'
) events GROUP BY bucket`

func StorageOverview(ctx context.Context, days, userID, teamID int) (AdminStorageReport, error) {
	var report AdminStorageReport
	if (days != 7 && days != 30 && days != 90) || userID < 0 || teamID < 0 || (userID > 0 && teamID > 0) {
		return report, errors.New("invalid storage scope")
	}
	report.BySource = make(map[string]int64)
	report.ByType = make(map[string]int64)
	report.Days = make([]StorageDay, days)
	now := time.Now().In(time.FixedZone("UTC+8", 8*3600))
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).AddDate(0, 0, 1-days)
	for i := range report.Days {
		report.Days[i].Day = start.AddDate(0, 0, i).Format("2006-01-02")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var totals []struct {
			State, Kind, Src                           string
			Files, Bytes, LibraryBytes, ProtectedBytes int64
		}
		if err := tx.Raw(adminFileTotals).Scan(&totals).Error; err != nil {
			return err
		}
		for _, row := range totals {
			switch row.State {
			case FilePurgeHold:
				report.Held += row.Files
			case FilePurgePending:
				report.PendingBytes += row.Bytes
			case FileReady:
			default:
				report.Unverified += row.Files
				continue
			}
			report.Bytes += row.Bytes
			report.Files += row.Files
			report.LibraryBytes += row.LibraryBytes
			report.ProtectedBytes += row.ProtectedBytes
			report.BySource[row.Src] += row.Bytes
			report.ByType[row.Kind] += row.Bytes
		}
		var trend []struct {
			Bucket          int
			Added, Released int64
		}
		if err := tx.Raw(adminStorageTrend, start.Unix(), start.Unix(), start.Unix()).Scan(&trend).Error; err != nil {
			return err
		}
		for _, t := range trend {
			if t.Bucket >= 0 && t.Bucket < days {
				report.Days[t.Bucket].Added = t.Added
				report.Days[t.Bucket].Released = t.Released
			}
		}
		if userID > 0 || teamID > 0 {
			// Filter BEFORE deduplication. A shared object may appear in
			// multiple spaces; never sum the logical scope totals globally.
			scope := &StorageScopeUsage{UserID: userID, TeamID: teamID}
			assets := func(col string) *gorm.DB {
				return inAssetLibrarySpace(tx.Model(&Asset{}), userID, teamID).Select(col).Where(col + " > 0")
			}
			if err := tx.Model(&StorageFile{}).Select("COUNT(*) AS files, COALESCE(SUM(size),0) AS bytes").
				Where("state=? AND (id IN (?) OR id IN (?))", FileReady, assets("file_id"), assets("cover_file_id")).Scan(scope).Error; err != nil {
				return err
			}
			report.Scope = scope
		}
		return nil
	})
	return report, err
}

type AdminAssetUsage struct {
	AssetID         int    `json:"asset_id"`
	RefCount        int64  `json:"references"`
	FileState       string `json:"file_state"`
	TrashedProject  bool   `json:"trashed_project"`
	ProjectRetained bool   `json:"project_retained"`
	SourceProjectID int    `json:"source_project_id"`
	DraftHeld       bool   `json:"draft_held"`
	ReviewAfter     int64  `json:"review_after"`
	ExpiryPaused    bool   `json:"expiry_paused"`
	Bucket          int    `json:"-"`
	SourceName      string `json:"-"`
	Released        int64  `json:"-"`
	ExpiresAt       int64  `json:"source_expires_at"`
}

// Reuse the expiry predicates. Completed task output and independent file
// bindings still appear in the detail dialog, but don't pin this source.
func AdminAssetRetention(ctx context.Context, list []*Asset) (map[int]AdminAssetUsage, error) {
	byID := make(map[int]AdminAssetUsage, len(list))
	if len(list) == 0 {
		return byID, nil
	}
	ids := make([]int, 0, len(list))
	for _, a := range list {
		ids = append(ids, a.Id)
	}
	var rows []AdminAssetUsage
	err := DB.WithContext(ctx).Raw(`
 SELECT asset.id AS asset_id, COALESCE(f.state,'unverified') AS file_state,
 src_deleted IS NOT NULL AS trashed_project, `+assetGroupKey+` AS bucket, (src_id IS NOT NULL OR COALESCE(asset.project_id,0)<>0) AS project_retained, src_id AS source_project_id,
 EXISTS(SELECT 1 FROM storage_file_ref r WHERE `+draftRefActive+` AND `+lifecycleMatch+`) AS draft_held,
 COALESCE(src_name,asset.origin_project_name,'') AS source_name, `+lifecycleLast+` AS released,
 (SELECT COUNT(*) FROM storage_file_ref r WHERE r.active=1 AND `+lifecycleMatch+` AND `+lifecycleRef+`) AS ref_count
 FROM asset `+assetOriginJoin+` LEFT JOIN storage_file f ON f.id=asset.file_id WHERE asset.id IN ?`, ids).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		byID[row.AssetID] = row
	}
	p := CurrentRetentionPolicy()
	for _, a := range list {
		row, ok := byID[a.Id]
		if !ok || a.DeletedAt.Valid || row.DraftHeld || row.RefCount != 0 || a.LibraryCategory != "" || row.TrashedProject {
			continue
		}
		switch {
		case a.SourceRemovedAt == 0 && p.Enabled && !row.ProjectRetained:
			row.ExpiresAt = retentionDeadline(*a, row.Released, p)
		case a.SourceRemovedAt > 0 && a.RecycleAfter > 0 && a.Purpose == "":
			// 主动移除和过期清理的暂停规则不同。展示最早可复核时间，不能把它当作删除时间。
			switch a.SourceRemoveReason {
			case "manual", "project":
				row.ReviewAfter = removedSourceDeadline(*a, row.Released, p)
			case "expired":
				row.ExpiryPaused = !p.Enabled
				if p.Enabled && !row.ProjectRetained && a.RetentionPolicy > 0 {
					row.ReviewAfter = max(p.AutoAfter, removedSourceDeadline(*a, row.Released, p))
				}
			}
		}
		byID[a.Id] = row
	}
	return byID, nil
}

type AdminFileBinding struct {
	OwnerType     string `json:"owner_type"`
	OwnerID       int    `json:"owner_id"`
	FileID        int    `json:"file_id"`
	RequiresAsset bool   `json:"requires_asset"`
	UpdatedAt     int64  `json:"updated_at"`
}

// Report only owner IDs and states. Raw URLs, hashes, storage locations,
// user-entered slots and task bodies are deliberately not exposed.
func StorageAssetRefs(ctx context.Context, id int, page *common.PageInfo) ([]AdminFileBinding, int64, error) {
	rows := []AdminFileBinding{}
	var total int64
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var a Asset
		if err := tx.Unscoped().Select("id,file_id,cover_file_id,url,cover_url").First(&a, id).Error; err != nil {
			return wrapNotFound(err)
		}
		files := []int{}
		for _, f := range []int{a.FileId, a.CoverFileId} {
			if f > 0 {
				files = append(files, f)
			}
		}
		links := tx.Where("asset_id=?", id)
		if len(files) > 0 {
			links = links.Or("file_id IN ?", files)
		}
		for _, url := range []string{a.Url, a.CoverUrl} {
			if url != "" {
				links = links.Or("url_hash=?", digest(url))
			}
		}
		q := tx.Model(&StorageFileRef{}).Where("active=1 AND NOT (owner_type='asset' AND owner_id=?)", id).Where(links)
		if err := q.Count(&total).Error; err != nil {
			return err
		}
		if total == 0 {
			return nil
		}
		return q.Select("owner_type,owner_id,file_id,requires_asset,updated_at").Order("requires_asset DESC, updated_at DESC, id DESC").
			Offset(page.GetStartIdx()).Limit(page.GetPageSize()).Scan(&rows).Error
	})
	return rows, total, err
}
