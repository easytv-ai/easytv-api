package model

import (
	"bytes"
	"encoding/json"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"strconv"
	"strings"
)

// Do not expose the old download URL via the task centre or re-run candidates.
// Preserve the audit row, charge and successful completion state.
func MaskRemovedTaskOutputs(list []*GenerationTask) error {
	var ids, retired []int
	for _, t := range list {
		if t.ResultAssetId > 0 {
			ids = append(ids, t.ResultAssetId)
		} else if t.ResultExpired && t.Status == TaskStatusSucceeded && t.Id > 0 {
			retired = append(retired, t.Id)
		}
	}
	// 原件已退役后依据同事务的移除记录区分用户选择和自动到期。
	if len(retired) > 0 {
		var removed []int
		if err := DB.Model(&StorageChange{}).Where("owner_type='generation_task' AND action='result_removed' AND owner_id IN ?", retired).Pluck("owner_id", &removed).Error; err != nil {
			return err
		}
		byTask := map[int]bool{}
		for _, id := range removed {
			byTask[id] = true
		}
		for _, t := range list {
			if byTask[t.Id] {
				t.ResultRemoved, t.ResultExpired, t.ResultAssetId, t.ResultUrl = true, false, 0, ""
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var rows []Asset
	if err := DB.Select("id", "source_removed_at", "source_remove_reason").Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return err
	}
	byID := map[int]Asset{}
	for _, a := range rows {
		byID[a.Id] = a
	}
	for _, t := range list {
		a, ok := byID[t.ResultAssetId]
		if t.ResultAssetId > 0 && (!ok || a.SourceRemovedAt > 0) {
			t.ResultRemoved = a.SourceRemoveReason == "manual" || a.SourceRemoveReason == "project"
			t.ResultExpired = !t.ResultRemoved
			t.ResultAssetId = 0
			t.ResultUrl = ""
		}
	}
	return nil
}

// 只输出保护类型和版本数，不返回其他成员的版本名称或原始 ID。
type AssetProtection struct {
	Versions int
	Other    bool
	Known    bool
}

func AdditionalProtection(user, team, id int) (AssetProtection, error) {
	var kinds []struct {
		Kind  string
		Total int
	}
	err := DB.Model(&Asset{}).Where("asset.user_id=? AND asset.team_id=?", user, team).Joins("JOIN storage_file_ref r ON "+lifecycleMatch).
		Where("asset.id=? AND "+lifecycleLive+" AND "+lifecycleRef, id).
		Select("r.owner_type AS kind,COUNT(DISTINCT r.owner_id) AS total").Group("r.owner_type").Scan(&kinds).Error
	if err != nil {
		return AssetProtection{}, err
	}
	var result AssetProtection
	for _, k := range kinds {
		switch k.Kind {
		case "canvas_version", "subject_version", "work_version", "skill_version":
			result.Versions += k.Total
		case "canvas", "subject", "work", "canvas_timeline":
			result.Known = true
		default:
			result.Other = true
		}
	}
	return result, nil
}

// Drop only exact (asset id, URL) pairs. Keep other exports, job text and
// unknown JSON fields intact. Inconsistent legacy outputs fail closed.
func clearOutputFields(raw string, a Asset, pack bool) (string, bool, error) {
	if raw == "" {
		return raw, false, nil
	}
	var v any
	d := json.NewDecoder(bytes.NewBufferString(raw))
	d.UseNumber()
	if !json.Valid([]byte(raw)) || d.Decode(&v) != nil {
		return raw, false, ErrAssetCheckIncomplete
	}
	changed := false
	clear := func(o map[string]any, prefix string) error {
		id, key := prefix+"asset_id", prefix+"url"
		n, ok := o[id].(json.Number)
		addr, _ := o[key].(string)
		if !ok || n.String() != strconv.Itoa(a.Id) {
			return nil
		}
		if addr != "" && addr != a.Url {
			return ErrAssetCheckIncomplete
		}
		o[id], o[key] = 0, ""
		changed = true
		return nil
	}
	if pack {
		if obj, ok := v.(map[string]any); ok {
			for _, prefix := range []string{"master_", "srt_", "voice_", "manifest_"} {
				if err := clear(obj, prefix); err != nil {
					return raw, false, err
				}
			}
		}
	} else if arr, ok := v.([]any); ok {
		for _, entry := range arr {
			if obj, ok := entry.(map[string]any); ok {
				if err := clear(obj, ""); err != nil {
					return raw, false, err
				}
			}
		}
	}
	if !changed {
		return raw, false, nil
	}
	out, err := json.Marshal(v)
	return string(out), true, err
}

// The asset and file rows are already locked and verified by purgeAssets.
// Retire only terminal outputs in this same transaction, leaving other
// owners, independent imports and in-flight jobs untouched.
func retireAssetOutputs(tx *gorm.DB, a Asset) error {
	if a.Source == AssetSourceImport {
		return nil
	}
	if a.Source == AssetSourceGenerated {
		var tasks []GenerationTask
		if err := tx.Table("generation_task t").Select("t.id,t.team_id").Clauses(clause.Locking{Strength: "UPDATE"}).
			Joins("JOIN asset ON asset.id=t.result_asset_id").
			Where("t.user_id=? AND t.status=? AND t.result_asset_id=? AND BINARY t.result_url=? AND (t.team_id=? OR "+movedGenerationResult+")", a.UserId, TaskStatusSucceeded, a.Id, a.Url, a.TeamId).
			Order("t.id").Find(&tasks).Error; err != nil {
			return err
		}
		for _, t := range tasks {
			if err := tx.Model(&t).Updates(map[string]any{"result_asset_id": 0, "result_url": "", "result_expired": true}).Error; err != nil {
				return err
			}
			if a.SourceRemoveReason == "manual" || a.SourceRemoveReason == "project" {
				if err := tx.Create(&StorageChange{OwnerType: "generation_task", OwnerId: t.Id, TeamId: &t.TeamId, Action: "result_removed"}).Error; err != nil {
					return err
				}
			}
		}
	}
	var refs []StorageFileRef
	// 独立副本可能共用同一原件。已有明确素材 ID 的任务不能仅凭文件 ID 归到当前素材。
	if err := tx.Where("active=1 AND owner_type IN ? AND (asset_id=? OR (COALESCE(asset_id,0)=0 AND file_id=?))", []string{"compose_job", "media_job"}, a.Id, a.FileId).Find(&refs).Error; err != nil {
		return err
	}
	done := map[[2]int]bool{}
	for _, ref := range refs {
		pack := ref.OwnerType == "compose_job"
		key := [2]int{ref.OwnerId, 0}
		if pack {
			key[1] = 1
		}
		if done[key] {
			continue
		}
		done[key] = true
		var job any
		var raw, column, url string
		var id int
		q := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=? AND user_id=? AND status=2", ref.OwnerId, a.UserId)
		if pack {
			var c ComposeJob
			if err := q.Where("(team_id=? OR EXISTS (SELECT 1 FROM asset WHERE asset.id=? AND "+strings.ReplaceAll(movedComposeResult, "j.", "compose_job.")+"))", a.TeamId, a.Id).Take(&c).Error; err != nil {
				return err
			}
			job, raw, column, url, id = &c, c.PackageJSON, "package_json", c.OutputUrl, c.OutputAssetId
		} else {
			var m MediaJob
			if err := q.Where("team_id=?", a.TeamId).Take(&m).Error; err != nil {
				return err
			}
			job, raw, column, url, id = &m, m.Outputs, "outputs", m.OutputUrl, m.OutputAssetId
		}
		changes := map[string]any{}
		if id == a.Id && url == a.Url {
			changes["output_asset_id"] = 0
			changes["output_url"] = ""
		}
		updated, changed, err := clearOutputFields(raw, a, pack)
		if err != nil {
			return err
		}
		if changed {
			changes[column] = updated
		}
		if len(changes) > 0 {
			if err := tx.Model(job).Updates(changes).Error; err != nil {
				return err
			}
		}
	}
	return tx.Model(&GenerationBatch{}).Where("user_id=? AND team_id=? AND status IN ? AND output_asset_id=? AND BINARY output_url=?", a.UserId, a.TeamId, []string{BatchDone, BatchCancelled}, a.Id, a.Url).
		Updates(map[string]any{"output_url": "", "output_asset_id": 0}).Error
}
