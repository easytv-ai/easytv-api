package model

import (
	"errors"
	"fmt"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// OutputSlot identifies an output of one worker execution. An old worker
// cannot create more assets after timeout or a pipeline task replacement.
type OutputSlot struct {
	MediaId, ComposeId, TaskId int
	Name                       string
}

var ErrJobClosed = errors.New("任务已结束或产物已登记")

func (slot OutputSlot) lock(tx *gorm.DB, owner int) error {
	var ids []int
	q := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("user_id = ?", owner)
	if slot.MediaId > 0 {
		q = q.Model(&MediaJob{}).Where("id = ? AND task_id = ? AND status = ?", slot.MediaId, slot.TaskId, MediaStatusRunning)
	} else {
		q = q.Model(&ComposeJob{}).Where("id = ? AND status = ?", slot.ComposeId, ComposeStatusRunning)
	}
	if err := q.Pluck("id", &ids).Error; err != nil {
		return err
	}
	if len(ids) != 1 {
		return ErrJobClosed
	}
	return nil
}

func (slot OutputSlot) Insert(a *Asset) error {
	if slot.MediaId == 0 && slot.ComposeId == 0 {
		return a.Insert()
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		if err := slot.lock(tx, a.UserId); err != nil {
			return err
		}
		key := digest(fmt.Sprintf("%d/%d/%d/%s", slot.MediaId, slot.ComposeId, slot.TaskId, slot.Name))
		var existing []int
		if err := tx.Unscoped().Model(&Asset{}).Where("output_key = ?", key).Pluck("id", &existing).Error; err != nil {
			return err
		}
		if len(existing) > 0 {
			return ErrJobClosed
		}
		a.OutputKey = &key
		return a.InsertTx(tx)
	})
}

// The final video and the transition to done must either both commit or
// both roll back. Uploading the file and generating extras precede the lock.
func CompleteComposeOutput(id int, asset *Asset, fields map[string]any) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		if err := (OutputSlot{ComposeId: id}).lock(tx, asset.UserId); err != nil {
			return err
		}
		if err := asset.InsertTx(tx); err != nil {
			return err
		}
		fields["output_asset_id"] = asset.Id
		fields["output_url"] = asset.Url
		fields["status"] = ComposeStatusDone
		return tx.Model(&ComposeJob{}).Where("id = ?", id).Updates(fields).Error
	})
}
