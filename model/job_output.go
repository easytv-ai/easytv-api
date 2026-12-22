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

// ComposeOutputCanvas 只用于已提交作业的落库，不授予对已删除画布的访问权。
func ComposeOutputCanvas(job *ComposeJob) (*Canvas, error) {
	if job == nil || job.CanvasId <= 0 || job.UserId <= 0 || job.TeamId < 0 {
		return nil, ErrNotFound
	}
	var cv Canvas
	q := DB.Unscoped().Model(&Canvas{}).Select("canvas.id,canvas.name,canvas.project_id,canvas.user_id").
		Joins("LEFT JOIN project p ON p.id=canvas.project_id").Where("canvas.id=?", job.CanvasId)
	if job.TeamId > 0 {
		q = q.Where("p.team_id=?", job.TeamId)
	} else {
		q = q.Where("canvas.user_id=? AND (COALESCE(canvas.project_id,0)=0 OR (p.user_id=? AND p.team_id=0))", job.UserId, job.UserId)
	}
	if err := q.Take(&cv).Error; err != nil {
		return nil, wrapNotFound(err)
	}
	return &cv, nil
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
