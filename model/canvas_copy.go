package model

import (
	"encoding/json"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 分享链接只允许查看。副本中的媒体必须来自接收人本来就能使用的个人素材，
// 或已通过源团队复制策略的素材。做同款单独核对在架版本的授权及文件绑定。
func copySharedMedia(tx *gorm.DB, userID int, src *Canvas, workID int) (string, error) {
	if userID <= 0 || src == nil {
		return "", ErrNotFound
	}
	ids := map[int]int{}
	urls := map[string]bool{}
	if workID > 0 {
		if err := copyTemplateMedia(tx, userID, src, workID, urls); err != nil {
			return "", err
		}
	} else {
		teamID, err := LockAssetImportScope(tx, userID, 0)
		if err != nil {
			return "", err
		}
		var locked Canvas
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id=? AND user_id=? AND share_enabled=1 AND share_token<>'' AND share_token=?", src.Id, src.UserId, src.ShareToken).
			First(&locked).Error; err != nil {
			return "", wrapNotFound(err)
		}
		if locked.Version != src.Version || locked.Graph != src.Graph {
			return "", ErrCanvasVersionConflict
		}
		// 只接受原画布上已完整登记、授权且仍然有效的 ID 绑定，不信任图中自报的 ID。
		var refs []StorageFileRef
		if err := tx.Where("owner_type='canvas' AND owner_id=? AND active=1 AND asset_id>0 AND file_id>0", src.Id).Order("asset_id").Limit(201).Find(&refs).Error; err != nil {
			return "", err
		}
		if len(refs) > 200 {
			return "", ErrAssetCheckIncomplete
		}
		byAsset := map[int]int{}
		for _, ref := range refs {
			byAsset[ref.AssetId] = ref.FileId
		}
		if len(byAsset) > 0 {
			originals, err := LockImportSources(tx, userID, teamID, moveIDs(byAsset))
			if err != nil {
				return "", err
			}
			var importIDs []int
			for _, id := range moveIDs(originals) {
				a := originals[id]
				if a.FileId != byAsset[id] || a.Url == "" || a.IsAuxiliary() || a.SourceRemoveReason == "expired" {
					continue
				}
				if a.TeamId == 0 && a.UserId == userID && a.UserId == src.UserId {
					ids[id] = id
				} else if teamID > 0 && a.TeamId == teamID && a.ImportFrom == 0 {
					importIDs = append(importIDs, id)
				} else {
					continue
				}
				urls[a.Url] = true
				if a.CoverUrl != "" {
					urls[a.CoverUrl] = true
				}
			}
			existing, err := ImportedAssetIds(tx, userID, 0, importIDs)
			if err != nil {
				return "", err
			}
			for _, id := range importIDs {
				target := existing[id]
				if target == 0 {
					row := originals[id].NewImportCopy(userID, 0, id)
					if err := row.InsertTx(tx); err != nil {
						return "", err
					}
					target = row.Id
				}
				ids[id] = target
			}
		}
	}
	return materializeSharedGraph(src.Graph, ids, urls)
}

// 仅允许当前发布的做同款快照明确使用、且有独立文件绑定的作者个人原件。
// 不读取作品后续私稿，不向副本复制作者的文件名、原任务、额外封面或私有 ID。
func copyTemplateMedia(tx *gorm.DB, userID int, src *Canvas, workID int, urls map[string]bool) error {
	var graph map[string]any
	if json.Unmarshal([]byte(src.Graph), &graph) != nil {
		return ErrAssetCheckIncomplete
	}
	media := bindingSet{}
	media.collect(graph, "")
	var hashes []string
	for _, ref := range media {
		if ref.URLHash != "" {
			hashes = append(hashes, ref.URLHash)
		}
	}
	if len(hashes) == 0 {
		return nil
	}
	if len(hashes) > 200 || !StorageTrackingEnabled(tx) {
		return ErrAssetCheckIncomplete
	}
	lock := clause.Locking{Strength: "UPDATE"}
	var w Work
	if err := tx.Clauses(lock).Where("id=? AND user_id=? AND status=? AND open_source=1 AND source_canvas_id=?", workID, src.UserId, WorkStatusPublished, src.Id).First(&w).Error; err != nil {
		return wrapNotFound(err)
	}
	if w.SnapshotId == 0 {
		return nil
	}
	v, err := WorkSnapshot(tx, &w)
	if err != nil || v.SourceCanvasId != src.Id || v.Data != src.Graph {
		return ErrNotFound
	}
	var sources []Asset
	err = tx.Clauses(lock).Model(&Asset{}).Select("asset.*").
		Joins("JOIN storage_file_ref r ON r.owner_type='work_version' AND r.owner_id=? AND r.active=1 AND r.slot LIKE 'media.%' AND r.file_id=asset.file_id", v.Id).
		Joins("JOIN storage_file f ON f.id=r.file_id AND f.state=? AND f.url_hash=r.url_hash AND f.url_hash=SHA2(asset.url,256) AND f.checksum<>''", FileReady).
		Where("asset.user_id=? AND asset.team_id=0 AND COALESCE(asset.import_from,0)=0 AND COALESCE(asset.purpose,'')='' AND r.url_hash IN ?", src.UserId, hashes).
		Order("asset.id").Limit(201).Find(&sources).Error
	if err != nil {
		return err
	}
	if len(sources) > 200 {
		return ErrAssetCheckIncomplete
	}
	var ids []int
	for _, a := range sources {
		if a.SourceRemoveReason == "expired" || a.IsProjectMedia() {
			continue
		}
		urls[a.Url] = true
		if userID != src.UserId {
			ids = append(ids, a.Id)
		}
	}
	existing, err := ImportedAssetIds(tx, userID, 0, ids)
	if err != nil {
		return err
	}
	for _, a := range sources {
		if !urls[a.Url] || userID == src.UserId || existing[a.Id] > 0 {
			continue
		}
		copy := a.NewImportCopy(userID, 0, a.Id)
		copy.Name, copy.CoverFileId, copy.CoverUrl = "公开模板素材", 0, ""
		if err := copy.InsertTx(tx); err != nil {
			return err
		}
		existing[a.Id] = copy.Id
	}
	return nil
}

func materializeSharedGraph(raw string, ids map[int]int, urls map[string]bool) (string, error) {
	if raw == "" {
		return EmptyCanvasGraph, nil
	}
	var graph map[string]any
	if err := json.Unmarshal([]byte(raw), &graph); err != nil || graph == nil {
		return "", ErrAssetCheckIncomplete
	}
	nodes, _ := graph["nodes"].([]any)
	delete(graph, "nodes")
	filterCopiedMedia(graph, ids, urls)
	graph["nodes"] = nodes
	for _, item := range nodes {
		node, _ := item.(map[string]any)
		delete(node, "selected")
		data, _ := node["data"].(map[string]any)
		if filterCopiedMedia(node, ids, urls) && data != nil {
			data["requiresMediaSelection"] = true
		}
	}
	out, err := json.Marshal(graph)
	if len(out) > CanvasGraphMaxBytes {
		return "", ErrAssetCheckIncomplete
	}
	return string(out), err
}

func filterCopiedMedia(v any, ids map[int]int, urls map[string]bool) bool {
	missing := false
	switch obj := v.(type) {
	case map[string]any:
		for k, child := range obj {
			key := strings.ToLower(strings.ReplaceAll(k, "_", ""))
			switch {
			case strings.HasPrefix(key, "task"), strings.HasSuffix(key, "subjectid"), strings.HasSuffix(key, "subjectids"), strings.HasSuffix(key, "jobid"):
				delete(obj, k)
			case strings.HasSuffix(key, "assetid"), strings.HasSuffix(key, "assetids"):
				var targets []int
				visit := func(id int) {
					if ids[id] > 0 {
						targets = append(targets, ids[id])
					} else {
						missing = true
					}
				}
				if list, ok := child.([]any); ok {
					for _, id := range list {
						forEachAssetID(id, visit)
					}
				} else {
					forEachAssetID(child, visit)
				}
				if len(targets) == 0 {
					delete(obj, k)
				} else if strings.HasSuffix(key, "assetids") {
					obj[k] = targets
				} else {
					obj[k] = targets[0]
				}
			case key == "src", strings.HasSuffix(key, "url"), strings.HasSuffix(key, "urls"), key == "content":
				authorized := func(s string) bool {
					if s == "" || urls[s] {
						return true
					}
					return key == "content" && !strings.HasPrefix(s, "/upload/") && !strings.HasPrefix(s, "https://") && !strings.HasPrefix(s, "http://") && !strings.HasPrefix(s, "data:") && !strings.HasPrefix(s, "blob:")
				}
				if s, ok := child.(string); ok {
					if !authorized(s) {
						delete(obj, k)
						missing = true
					}
				} else if list, ok := child.([]any); ok {
					filtered := make([]any, 0, len(list))
					for _, value := range list {
						if s, ok := value.(string); ok && !authorized(s) {
							missing = true
							continue
						}
						if filterCopiedMedia(value, ids, urls) {
							missing = true
						}
						filtered = append(filtered, value)
					}
					obj[k] = filtered
				} else if filterCopiedMedia(child, ids, urls) {
					missing = true
				}
			default:
				if filterCopiedMedia(child, ids, urls) {
					missing = true
				}
			}
		}
	case []any:
		for _, item := range obj {
			if filterCopiedMedia(item, ids, urls) {
				missing = true
			}
		}
	}
	return missing
}
