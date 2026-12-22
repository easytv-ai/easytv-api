package model

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Remove media fields from a terminal retry snapshot. Keep non-media
// parameters, precise numbers and all accounting fields. Invalid JSON holds
// the original bindings until an operator can investigate it.
func redactRetryMedia(raw string) (string, bool, error) {
	if raw == "" {
		return raw, false, nil
	}
	var root any
	d := json.NewDecoder(bytes.NewBufferString(raw))
	d.UseNumber()
	if !json.Valid([]byte(raw)) || d.Decode(&root) != nil {
		return raw, false, ErrAssetCheckIncomplete
	}
	changed := false
	var visit func(any)
	visit = func(value any) {
		switch v := value.(type) {
		case []any:
			for _, child := range v {
				visit(child)
			}
		case map[string]any:
			for k, child := range v {
				name := strings.ToLower(strings.ReplaceAll(k, "_", ""))
				addr, _ := child.(string)
				if strings.HasSuffix(name, "assetid") || strings.HasSuffix(name, "assetids") ||
					((name == "src" || name == "content" || strings.HasSuffix(name, "url")) &&
						(strings.HasPrefix(addr, "/upload/") || strings.HasPrefix(addr, "https://") || strings.HasPrefix(addr, "http://"))) {
					delete(v, k)
					changed = true
				} else {
					visit(child)
				}
			}
		}
	}
	visit(root)
	if !changed {
		return raw, false, nil
	}
	b, err := json.Marshal(root)
	return string(b), true, err
}

// The retention period is stamped at submission. Existing jobs, active jobs,
// jobs in an unsettled state and tasks without tracked media are excluded.
func SweepRetryMedia(ctx context.Context, p RetentionPolicy, after int) (int, error) {
	if !p.AutomaticDue(time.Now().Unix()) || !StorageTrackingEnabled(DB) {
		return after, ErrPurgePaused
	}
	now := time.Now().Unix()
	const due = `retry_media_days>0 AND result_expired=0 AND finished_at>0 AND finished_at+retry_media_days*86400<=? AND status IN ('failed','cancelled') AND points_frozen=0 AND EXISTS(SELECT 1 FROM storage_file_ref r WHERE r.owner_type='generation_task' AND r.owner_id=generation_task.id AND r.active=1)`
	var ids []int
	if err := DB.WithContext(ctx).Model(&GenerationTask{}).Where(due, now).Where("id>?", after).Order("id").Limit(50).Pluck("id", &ids).Error; err != nil {
		return after, err
	}
	for _, id := range ids {
		err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			active, err := readPolicy(tx)
			if err != nil {
				return err
			}
			if !active.Enabled || active.Revision != p.Revision {
				return ErrRetentionConflict
			}
			var tasks []GenerationTask
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=?", id).Where(due, now).Find(&tasks).Error; err != nil {
				return err
			}
			if len(tasks) != 1 {
				return nil
			}
			t := tasks[0]
			inputs, first, err := redactRetryMedia(t.Inputs)
			if err != nil {
				return err
			}
			params, second, err := redactRetryMedia(t.Params)
			if err != nil || (!first && !second) {
				return err
			}
			return tx.Model(&t).Updates(map[string]any{"inputs": inputs, "params": params, "result_expired": true}).Error
		})
		if err != nil {
			return id, err
		}
	}
	if len(ids) < 50 {
		return 0, nil
	}
	return ids[len(ids)-1], nil
}
