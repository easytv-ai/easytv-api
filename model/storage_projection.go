package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Use a narrow projection of the persisted values. Never serialize the whole
// owner (which may contain customer content) into the reconciliation log.
var storageFields = map[string]string{
	"user":                  "setting",
	"asset":                 "user_id team_id source import_from file_id cover_file_id url cover_url deleted_at",
	"skill":                 "user_id team_id shared review_status review_revision status cover_asset_id video_asset_id cover_url video_url example_assets graph deleted_at",
	"skill_version":         "user_id cover_asset_id video_asset_id cover_url video_url example_assets graph",
	"work":                  "user_id snapshot_id canvas_id source_canvas_id asset_id cover_asset_id cover_url video_url status show_process open_source deleted_at",
	"work_version":          "user_id asset_id cover_asset_id cover_url video_url graph data",
	"project":               "team_id cover_url deleted_at",
	"canvas":                "user_id project_id version graph thumbnail_url deleted_at",
	"canvas_version":        "user_id canvas_id version graph",
	"canvas_timeline":       "user_id canvas_id version data",
	"canvas_workflow":       "user_id team_id graph cover_url deleted_at",
	"subject":               "user_id team_id version cover_asset_id voice_asset_id voice_url cover_url refs looks deleted_at",
	"subject_version":       "subject_id version cover_asset_id voice_asset_id voice_url cover_url refs looks",
	"generation_task":       "user_id team_id status inputs params result_asset_id result_url",
	"generation_batch_item": "batch_id status inputs depends params trim_asset_id asset_id",
	"media_job":             "user_id team_id status source_asset_id params output_asset_id output_url outputs",
	"compose_job":           "user_id team_id status clips bgm_asset_id output_asset_id output_url package_json",
	"style":                 "cover_url ref_urls deleted_at",
	"prompt":                "cover_url result_url deleted_at",
	"banner":                "cover_url video_url status deleted_at",
	"campaign":              "banner_url deleted_at",
}

type storageProjection struct {
	Setting                                                                                                   string
	RefUrls, ExampleAssets                                                                                    string
	ProjectId, SubjectId, BatchId                                                                             int
	priorAssets                                                                                               map[int]bool
	SnapshotId                                                                                                int
	Version, ReviewRevision                                                                                   *int64
	Outputs, PackageJSON                                                                                      string
	VideoAssetId, CanvasId, SourceCanvasId, OpenSource                                                        int
	ShowProcess                                                                                               bool
	Id, UserId, TeamId, ImportFrom                                                                            int
	FileId, CoverFileId                                                                                       int
	AssetId, CoverAssetId, VoiceAssetId, BgmAssetId, SourceAssetId, TrimAssetId, OutputAssetId, ResultAssetId int
	Status, Source                                                                                            string
	DeletedAt                                                                                                 gorm.DeletedAt
	Url, CoverUrl, VideoUrl, VoiceUrl, ThumbnailUrl, OutputUrl, ResultUrl, BannerUrl                          string
	Graph, Data, Refs, Looks, Inputs, Params, Clips, Depends                                                  string
}

type bindingSet map[string]StorageFileRef

// 老的拼图参数支持数字、数组、带空格的数字字符串和逗号分隔列表。
// 新绑定和未迁移文档的删除检查必须按同一规则拆分。
func forEachAssetID(v any, visit func(int)) {
	switch x := v.(type) {
	case float64:
		if id := int(x); id > 0 {
			visit(id)
		}
	case json.Number:
		if id, err := strconv.Atoi(x.String()); err == nil && id > 0 {
			visit(id)
		} else if n, err := x.Float64(); err == nil && int(n) > 0 {
			visit(int(n))
		}
	case string:
		for _, part := range strings.Split(x, ",") {
			if id, err := strconv.Atoi(strings.TrimSpace(part)); err == nil && id > 0 {
				visit(id)
			}
		}
	}
}

func (b bindingSet) put(slot string, id int, url string, require bool) {
	url = strings.TrimSpace(url)
	if id <= 0 && url == "" {
		return
	}
	ref := StorageFileRef{Slot: slot, AssetId: id, RequiresAsset: require && id > 0, Active: true}
	if url != "" {
		ref.URLHash = digest(url)
		if i := strings.IndexAny(url, "?#"); i > 0 {
			ref.baseURLHash = digest(url[:i])
		}
	}
	b[slot] = ref
}

// Repeated node uses share one retention edge per owner and asset. Moving
// nodes or changing text alone therefore causes no reference rewrites.
func (b bindingSet) collect(value any, key string) {
	switch v := value.(type) {
	case []any:
		for _, child := range v {
			b.collect(child, key)
		}
	case map[string]any:
		for k, child := range v {
			b.collect(child, strings.ToLower(strings.ReplaceAll(k, "_", "")))
		}
	case string, float64, json.Number:
		s, _ := v.(string)
		if strings.HasSuffix(key, "assetid") || strings.HasSuffix(key, "assetids") {
			forEachAssetID(v, func(id int) {
				b.put(fmt.Sprintf("asset.%d", id), id, "", true)
			})
		} else if (key == "content" || key == "src" || strings.HasSuffix(key, "url")) &&
			(strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "/upload/")) {
			b.put("media."+digest(s), 0, s, false)
		}
	}
}

func (p *storageProjection) bindings(table string) (bindingSet, bool) {
	b := bindingSet{}
	if table == "user" {
		// 头像只有 URL，写入也必须与清理竞争同一文件锁。格式异常时保留旧引用。
		avatar, valid := parseSettingAvatar(p.Setting)
		if !valid {
			return b, true
		}
		b.put("avatar", 0, avatar, false)
		if i := strings.IndexAny(avatar, "?#"); i > 0 {
			b.put("avatar.base", 0, avatar[:i], false)
		}
		return b, false
	}
	// Trash for projects/canvases/assets remains recoverable. Never drop
	// those bindings merely because the owner is hidden from the library.
	if p.DeletedAt.Valid && table != "asset" && table != "project" && table != "canvas" {
		return b, false
	}
	b.put("original", 0, p.Url, false)
	isSkill := table == "skill" || table == "skill_version"
	isWork := table == "work" || table == "work_version"
	b.put("cover", p.CoverAssetId, p.CoverUrl, !isSkill && !isWork)
	if isSkill {
		b.put("video", p.VideoAssetId, p.VideoUrl, false)
	} else {
		b.put("video", p.AssetId, p.VideoUrl, isWork)
	}
	b.put("voice", p.VoiceAssetId, p.VoiceUrl, true)
	b.put("thumbnail", 0, p.ThumbnailUrl, false)
	b.put("banner", 0, p.BannerUrl, false)
	b.put("output", p.OutputAssetId, p.OutputUrl, false)
	b.put("result", p.ResultAssetId, p.ResultUrl, false)
	// A completed job can own several files in addition to the first result.
	// Keep those files bound without retaining all inputs of a finished job.
	incomplete := false
	if isSkill && p.ExampleAssets != "" {
		// “试一试”会把示例图作为输入附件，既使用原件地址，也使用素材编号。
		// 只在示例图数组中识别裸 id，其他文档中的 id 可能只是节点编号。
		var examples []SkillExampleAsset
		if json.Unmarshal([]byte(p.ExampleAssets), &examples) != nil {
			incomplete = true
		} else {
			for i, item := range examples {
				b.put("example."+strconv.Itoa(i), item.Id, item.URL, true)
			}
		}
	}
	if p.RefUrls != "" {
		var urls []string
		if json.Unmarshal([]byte(p.RefUrls), &urls) != nil {
			incomplete = true
		}
		for _, url := range urls {
			b.put("reference."+digest(url), 0, url, false)
		}
	}
	for _, raw := range []string{p.Outputs, p.PackageJSON} {
		if raw == "" {
			continue
		}
		var v any
		if json.Unmarshal([]byte(raw), &v) != nil {
			incomplete = true
			continue
		}
		out := bindingSet{}
		out.collect(v, "")
		for slot, ref := range out {
			ref.Slot, ref.RequiresAsset = "output."+slot, false
			b[ref.Slot] = ref
		}
	}
	switch table {
	case "generation_task":
		if p.Status == TaskStatusSucceeded {
			return b, false
		}
	case "compose_job", "media_job":
		if p.Status == "2" || p.Status == "-1" {
			return b, incomplete
		}
	case "generation_batch_item":
		if p.Status == "succeeded" || p.Status == "cancelled" || p.Status == "skipped" {
			return b, false
		}
	}
	b.put("source", p.SourceAssetId, "", true)
	b.put("music", p.BgmAssetId, "", true)
	b.put("trim", p.TrimAssetId, "", true)
	for _, raw := range []string{p.Graph, p.Data, p.Refs, p.Looks, p.Inputs, p.Params, p.Clips, p.Depends} {
		if raw == "" {
			continue
		}
		var v any
		if json.Unmarshal([]byte(raw), &v) != nil {
			incomplete = true
			continue
		}
		b.collect(v, "")
	}
	return b, incomplete
}

// Revalidate inside the write transaction so concurrent canvas removal
// cannot race a publication which was checked by the controller earlier.
func (p *storageProjection) checkWorkSources(tx *gorm.DB) error {
	if p.SnapshotId > 0 || p.DeletedAt.Valid || p.Status != strconv.Itoa(WorkStatusPublished) {
		return nil
	}
	var ids []int
	if (p.ShowProcess || p.OpenSource == 1) && p.CanvasId > 0 {
		ids = append(ids, p.CanvasId)
	}
	if p.OpenSource == 1 && p.SourceCanvasId > 0 && p.SourceCanvasId != p.CanvasId {
		ids = append(ids, p.SourceCanvasId)
	}
	if len(ids) == 0 {
		return nil
	}
	var rows []Canvas
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").Where("user_id = ? AND id IN ?", p.UserId, ids).Order("id").Find(&rows).Error; err != nil {
		return err
	}
	if len(rows) != len(ids) {
		return ErrNotFound
	}
	return nil
}

func syncStorageOwners(tx *gorm.DB, table string, ids []int, action string, prior map[int]map[int]bool) error {
	var rows []storageProjection
	cols := append([]string{"id"}, strings.Fields(storageFields[table])...)
	if err := tx.Unscoped().Table(table).Select(cols).Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return err
	}
	found := make(map[int]bool, len(rows))
	changes := make([]StorageChange, 0, len(ids))
	for i := range rows {
		p := &rows[i]
		p.priorAssets = prior[p.Id]
		found[p.Id] = true
		if table == "work" {
			if err := p.checkWorkSources(tx); err != nil {
				return err
			}
		}
		bindings, partial := p.bindings(table)
		if err := p.syncRefs(tx, table, bindings, partial, action == "create"); err != nil {
			return err
		}
		if err := syncStorageCoverage(tx, table, p, partial); err != nil {
			return err
		}
		op := action
		if partial {
			op = "unresolved"
		}
		change := StorageChange{OwnerType: table, OwnerId: p.Id, OwnerVersion: p.Version, Action: op}
		switch table {
		case "skill":
			// skill.team_id is the sharing target, not ownership.
			change.OwnerVersion = p.ReviewRevision
		case "asset", "project", "subject", "generation_task", "compose_job", "media_job":
			change.TeamId = &p.TeamId
		}
		changes = append(changes, change)
	}
	for _, id := range ids {
		if found[id] {
			continue
		}
		if action != "delete" {
			return errors.New("无法读取素材关联记录")
		}
		// A pruned version loses only its own binding, never the object.
		if err := tx.Model(&StorageFileRef{}).Where("owner_type = ? AND owner_id = ? AND active=1", table, id).Update("active", false).Error; err != nil {
			return err
		}
		changes = append(changes, StorageChange{OwnerType: table, OwnerId: id, Action: action})
	}
	if table == "work" && action == "delete" {
		// 快照仍保留文件引用，已删除作品的历史版本不再要求原资产留在资产库。
		versions := tx.Model(&WorkVersion{}).Select("id").Where("work_id IN ?", ids)
		if err := tx.Model(&StorageFileRef{}).Where("owner_type = ? AND owner_id IN (?) AND requires_asset = ?", "work_version", versions, true).
			Update("requires_asset", false).Error; err != nil {
			return err
		}
	}
	return tx.CreateInBatches(&changes, 200).Error
}

func (p *storageProjection) syncRefs(tx *gorm.DB, table string, next bindingSet, partial, creating bool) error {
	var previous []StorageFileRef
	if err := tx.Where("owner_type = ? AND owner_id = ? AND active = ?", table, p.Id, true).Find(&previous).Error; err != nil {
		return err
	}
	// A malformed legacy field must not silently release the last good refs.
	if partial {
		for _, r := range previous {
			if _, ok := next[r.Slot]; !ok {
				next[r.Slot] = r
			}
		}
	}
	pending := make(bindingSet, len(next))
	for k, v := range next {
		pending[k] = v
	}
	var retire []int
	var replaced []StorageFileRef
	for _, old := range previous {
		r, ok := next[old.Slot]
		if !ok {
			retire = append(retire, old.Id)
			continue
		}
		if old.AssetId == r.AssetId && old.URLHash == r.URLHash && old.RequiresAsset == r.RequiresAsset {
			next[r.Slot] = old
			delete(pending, r.Slot)
		} else if table != "asset" && (old.AssetId != r.AssetId || old.URLHash != r.URLHash) {
			// 固定槽位（封面、缩略图等）会被原位覆盖，另存旧绑定的最后解绑时间。
			old.Slot = "released." + digest(fmt.Sprintf("%s/%d/%s", old.Slot, old.AssetId, old.URLHash))
			old.Id, old.Active, old.UpdatedAt = 0, false, 0
			replaced = append(replaced, old)
		}
	}
	if len(pending) > 0 {
		if err := p.resolveFileRefs(tx, table, pending, creating); err != nil {
			return err
		}
		// Imports explicitly copy identity from the authorized source. An
		// ambiguous URL must not erase or replace this stronger evidence.
		if table == "asset" && p.Source == AssetSourceImport && len(previous) == 0 {
			for slot, id := range map[string]int{"original": p.FileId, "cover": p.CoverFileId} {
				if ref, ok := pending[slot]; ok && id > 0 {
					ref.FileId = id
					pending[slot] = ref
				}
			}
		}
		upserts := make([]StorageFileRef, 0, len(pending)+len(replaced))
		upserts = append(upserts, replaced...)
		for _, ref := range pending {
			ref.OwnerType, ref.OwnerId = table, p.Id
			next[ref.Slot] = ref
			upserts = append(upserts, ref)
		}
		if err := tx.Clauses(clause.OnConflict{DoUpdates: clause.AssignmentColumns([]string{"file_id", "asset_id", "url_hash", "requires_asset", "active", "updated_at"})}).CreateInBatches(&upserts, 200).Error; err != nil {
			return err
		}
	}
	if len(retire) > 0 {
		if err := tx.Model(&StorageFileRef{}).Where("id IN ?", retire).Update("active", false).Error; err != nil {
			return err
		}
	}
	if table == "canvas" && len(pending) > 0 && !creating && !partial && !p.DeletedAt.Valid {
		var saved []int
		for _, ref := range pending {
			if ref.Active && ref.AssetId > 0 && ref.FileId > 0 {
				saved = append(saved, ref.AssetId)
			}
		}
		// 正式引用写入和临时保护移交同一个事务，未保存的其他素材继续受保护。
		if len(saved) > 0 {
			q := tx.Where("owner_type='canvas_draft' AND owner_id=? AND active=0", p.Id)
			if err := q.Where("(asset_id IN ? OR updated_at<=UNIX_TIMESTAMP()-600)", saved).Delete(&StorageFileRef{}).Error; err != nil {
				return err
			}
		}
	}
	if table == "asset" {
		file, cover := next["original"].FileId, next["cover"].FileId
		if file != p.FileId || cover != p.CoverFileId {
			if err := tx.Table("asset").Where("id = ?", p.Id).Updates(map[string]any{"file_id": file, "cover_file_id": cover}).Error; err != nil {
				return err
			}
		}
		if p.Source == AssetSourceImport {
			grant := AssetGrant{AssetId: p.Id, FromAssetId: p.ImportFrom, UserId: p.UserId, TeamId: p.TeamId, Purpose: "import", Active: !p.DeletedAt.Valid}
			return tx.Clauses(clause.OnConflict{DoUpdates: clause.AssignmentColumns([]string{"team_id", "active", "updated_at"})}).Create(&grant).Error
		}
	}
	return nil
}

func (p *storageProjection) resolveFileRefs(tx *gorm.DB, table string, refs bindingSet, creating bool) error {
	var ids []int
	var hashes []string
	for _, ref := range refs {
		if ref.AssetId > 0 {
			ids = append(ids, ref.AssetId)
		}
		if ref.URLHash != "" {
			hashes = append(hashes, ref.URLHash)
			if ref.baseURLHash != "" && table != "user" {
				// 头像有独立的 avatar.base 引用，其余地址只额外锁定，不能据此认领文件。
				hashes = append(hashes, ref.baseURLHash)
			}
		}
	}
	assets := map[int]Asset{}
	if len(ids) > 0 {
		sort.Ints(ids)
		var rows []Asset
		if err := tx.Unscoped().Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "user_id", "team_id", "file_id", "source", "purpose", "library_category", "source_remove_reason", "deleted_at").Where("id IN ?", ids).Order("id").Find(&rows).Error; err != nil {
			return err
		}
		for _, a := range rows {
			assets[a.Id] = a
		}
		if table == "canvas" || table == "canvas_timeline" {
			if err := p.checkRetiredInputs(tx, refs, assets); err != nil {
				return err
			}
		}
	}
	if err := p.checkAssetScope(tx, table, refs, assets); err != nil {
		return err
	}
	byURL := map[string]int{}
	if len(hashes) > 0 {
		var files []StorageFile
		// 引用写入与回收按相同顺序锁定文件。等待回收事务结束后必须读取最新状态，
		// 不能把已进入回收的 URL 当作未登记的历史地址重新写入。
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "url_hash", "state").
			Where("url_hash IN ? AND state IN (?, 'purge_pending','purged','purge_hold')", hashes, FileReady).
			Order("id").Find(&files).Error; err != nil {
			return err
		}
		for _, f := range files {
			if f.State == FilePurgePending || f.State == FilePurged || f.State == FilePurgeHold {
				return ErrAssetInTrash
			}
			if _, duplicate := byURL[f.URLHash]; duplicate {
				byURL[f.URLHash] = 0
			} else {
				byURL[f.URLHash] = f.Id
			}
		}
	}
	if err := p.filterGraphFiles(tx, table, refs, byURL); err != nil {
		return err
	}
	for slot, r := range refs {
		if !r.Active {
			continue
		}
		a := assets[r.AssetId]
		if a.SourceRemoveReason == "expired" && r.RequiresAsset {
			return ErrAssetInTrash
		}
		// Old graphs may already contain unavailable assets. Preserve their
		// bindings on save, without reviving them or granting new access.
		if r.RequiresAsset && a.DeletedAt.Valid && !a.IsTemporaryMedia() {
			strict := table == "generation_task" || table == "compose_job" || table == "media_job" || (table == "work" && creating)
			if table == "canvas" || table == "canvas_timeline" || table == "subject" || table == "canvas_workflow" {
				strict = creating
				if !creating {
					var n int64
					if err := tx.Model(&StorageCoverage{}).Where("owner_type=? AND owner_id=? AND fingerprint<>''", table, p.Id).Count(&n).Error; err != nil {
						return err
					}
					strict = n != 0
				}
			}
			if strict {
				return ErrAssetInTrash
			}
		}
		r.FileId = a.FileId
		if r.FileId == 0 {
			r.FileId = byURL[r.URLHash]
		}
		refs[slot] = r
	}
	return nil
}
