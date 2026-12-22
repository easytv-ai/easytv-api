package model

import (
	"bytes"
	"encoding/json"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"strconv"
)

// Do not expose the old download URL via the task centre or re-run candidates.
// Preserve the audit row, charge and successful completion state.
func MaskRemovedTaskOutputs(list []*GenerationTask) error {
	var ids []int
	for _, t := range list {
		if t.ResultAssetId > 0 {
			ids = append(ids, t.ResultAssetId)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var available []int
	if err := DB.Model(&Asset{}).Where("id IN ? AND source_removed_at IS NULL", ids).Pluck("id", &available).Error; err != nil {
		return err
	}
	allowed := map[int]bool{}
	for _, id := range available {
		allowed[id] = true
	}
	for _, t := range list {
		if t.ResultAssetId > 0 && !allowed[t.ResultAssetId] {
			t.ResultExpired = true
			t.ResultAssetId = 0
			t.ResultUrl = ""
		}
	}
	return nil
}

// Only opaque reasons for non-browsable dependencies. Never send foreign
// titles, owner ids, hidden version details or workflow contents.
func AdditionalProtection(user, team, id int) ([]string, error) {
	var kinds []string
	err := DB.Model(&Asset{}).Where("asset.user_id=? AND asset.team_id=?", user, team).Joins("JOIN storage_file_ref r ON "+lifecycleMatch).
		Where("asset.id=? AND r.active=1 AND "+lifecycleRef, id).
		Distinct("r.owner_type").Pluck("r.owner_type", &kinds).Error
	if err != nil {
		return nil, err
	}
	var result []string
	version, other := false, false
	for _, k := range kinds {
		switch k {
		case "canvas_version", "subject_version", "work_version", "skill_version":
			version = true
		case "canvas", "subject", "work", "canvas_timeline":
		default:
			other = true
		}
	}
	if version {
		result = append(result, "version")
	}
	if other {
		result = append(result, "protected")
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
		res := tx.Model(&GenerationTask{}).Where("user_id=? AND team_id=? AND status=? AND result_asset_id=? AND BINARY result_url=?", a.UserId, a.TeamId, TaskStatusSucceeded, a.Id, a.Url).
			Updates(map[string]any{"result_asset_id": 0, "result_url": "", "result_expired": true})
		if res.Error != nil {
			return res.Error
		}
	}
	var refs []StorageFileRef
	if err := tx.Where("active=1 AND owner_type IN ? AND (asset_id=? OR file_id=?)", []string{"compose_job", "media_job"}, a.Id, a.FileId).Find(&refs).Error; err != nil {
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
		q := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=? AND user_id=? AND team_id=? AND status=2", ref.OwnerId, a.UserId, a.TeamId)
		if pack {
			var c ComposeJob
			if err := q.Take(&c).Error; err != nil {
				return err
			}
			job, raw, column, url, id = &c, c.PackageJSON, "package_json", c.OutputUrl, c.OutputAssetId
		} else {
			var m MediaJob
			if err := q.Take(&m).Error; err != nil {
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
