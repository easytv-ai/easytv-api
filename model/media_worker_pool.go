package model

import "easytv-api/common"

// 每个 WORKER_TAG 一行，任一就绪实例刷新即可。使用 MySQL 时钟，避免跨主机时差。
type MediaWorkerPool struct {
	Tag      string `gorm:"type:varchar(32);primaryKey"`
	LastSeen int64  `gorm:"not null"`
}

func (MediaWorkerPool) TableName() string { return "media_worker_pool" }

const MediaWorkerTTL = 45

func TouchMediaWorkerPool() error {
	return DB.Exec("INSERT INTO media_worker_pool (tag,last_seen) VALUES (?, UNIX_TIMESTAMP()) ON DUPLICATE KEY UPDATE last_seen=UNIX_TIMESTAMP()", common.WorkerTag()).Error
}

func MediaWorkerOnline() bool {
	var n int64
	err := DB.Model(&MediaWorkerPool{}).Where("tag = ? AND last_seen >= UNIX_TIMESTAMP() - ?", common.WorkerTag(), MediaWorkerTTL).Count(&n).Error
	return err == nil && n > 0
}
