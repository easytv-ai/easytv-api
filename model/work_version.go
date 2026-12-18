package model

import (
	"encoding/json"
	"gorm.io/gorm"
)

// WorkVersion 独立于编辑画布。Graph 为只读过程的公开白名单结果，Data 为去敏后的做同款模板。
// 只保留实际获准的公开范围，未授权的一侧不得填入画布内容。
type WorkVersion struct {
	Id             int
	WorkId         int `gorm:"index"`
	UserId         int `gorm:"index"`
	AssetId        int
	CoverAssetId   int
	CoverUrl       string `gorm:"type:varchar(1000)"`
	VideoUrl       string `gorm:"type:varchar(1000)"`
	CanvasId       int
	SourceCanvasId int
	Graph          string `gorm:"type:longtext"`
	Data           string `gorm:"type:longtext"`
	CloneHints     string `json:"-" gorm:"type:longtext"`
	CreatedAt      int64
}

func (WorkVersion) TableName() string { return "work_version" }

// WorkSnapshot 不能通过一个孤立版本 ID 获取他人的快照。
func WorkSnapshot(tx *gorm.DB, w *Work) (*WorkVersion, error) {
	if w.SnapshotId <= 0 {
		return nil, ErrNotFound
	}
	var v WorkVersion
	err := tx.Where("id = ? AND work_id = ? AND user_id = ?", w.SnapshotId, w.Id, w.UserId).First(&v).Error
	if err != nil {
		return nil, wrapNotFound(err)
	}
	return &v, nil
}

func (w *Work) ProcessCanvasId() int {
	if w.CanvasId == 0 && w.CanClone() {
		return w.SourceCanvasId
	}
	return w.CanvasId
}

// CloneSource 仅真实历史记录允许走实时画布。快照丢失时绝不能泄露作者后续编辑。
func (w *Work) CloneSource() (*Canvas, error) {
	if w.Status != WorkStatusPublished || !w.CanClone() {
		return nil, ErrNotFound
	}
	if w.SnapshotId == 0 {
		return w.LegacyPublicCanvas(true)
	}
	v, err := WorkSnapshot(DB, w)
	if err != nil {
		return nil, err
	}
	if v.SourceCanvasId != w.SourceCanvasId || !json.Valid([]byte(v.Data)) {
		return nil, ErrNotFound
	}
	return &Canvas{Id: v.SourceCanvasId, UserId: w.UserId, Name: w.Title, Graph: v.Data, CloneHints: v.CloneHints, UpdatedAt: v.CreatedAt}, nil
}
