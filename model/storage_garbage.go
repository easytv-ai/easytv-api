package model

import (
	"easytv-api/common"

	"gorm.io/gorm/clause"
)

// StorageGarbage 数据库里的行已经删了、存储里的文件却没删掉的 key。
// 删文件失败（对象存储抖动、超时）时记一行，后台按退避重试，删成功才销账；
// 不记的话这份文件没有任何行指向它，会一直占着存储没人管。
type StorageGarbage struct {
	Id         int    `json:"id"`
	StorageKey string `json:"storage_key" gorm:"type:varchar(255);uniqueIndex;comment:待删除的存储 key"`
	Attempts   int    `json:"attempts" gorm:"comment:已重试次数"`
	LastError  string `json:"last_error" gorm:"type:varchar(255);comment:最近一次失败原因"`
	// NextAt 下次重试时间；0 表示重试次数用完，留给人工处理
	NextAt    int64 `json:"next_at" gorm:"bigint;index;comment:下次重试时间"`
	CreatedAt int64 `json:"created_at" gorm:"bigint"`
}

func (StorageGarbage) TableName() string { return "storage_garbage" }

// AddStorageGarbage 记一个没删掉的 key；同一个 key 已经记过就不重复记。
func AddStorageGarbage(key, reason string, nextAt int64) error {
	if key == "" {
		return nil
	}
	row := &StorageGarbage{StorageKey: key, LastError: garbageReason(reason), NextAt: nextAt, CreatedAt: common.GetTimestamp()}
	return DB.Clauses(clause.OnConflict{DoNothing: true}).Create(row).Error
}

// DueStorageGarbage 到了重试时间的记录，最早到期的在前。
func DueStorageGarbage(now int64, limit int) ([]*StorageGarbage, error) {
	var list []*StorageGarbage
	err := DB.Where("next_at > 0 AND next_at <= ?", now).Order("next_at ASC").Limit(limit).Find(&list).Error
	return list, err
}

// DeleteStorageGarbage 文件删掉了（或者不该删了），销账。
func DeleteStorageGarbage(id int) error {
	return DB.Delete(&StorageGarbage{}, id).Error
}

// DeferStorageGarbage 这次又没删掉：记下次数和原因，推到 nextAt 再试（0 = 不再自动重试）。
func DeferStorageGarbage(id, attempts int, reason string, nextAt int64) error {
	return DB.Model(&StorageGarbage{}).Where("id = ?", id).Updates(map[string]any{
		"attempts":   attempts,
		"last_error": garbageReason(reason),
		"next_at":    nextAt,
	}).Error
}

// StorageKeyReferenced 还有没有资产行（回收站里的也算）用着这个 key。
func StorageKeyReferenced(key string) bool {
	if key == "" {
		return false
	}
	var n int64
	DB.Unscoped().Model(&Asset{}).Where("storage_key = ?", key).Count(&n)
	return n > 0
}

// garbageReason 失败原因截到列宽以内（按字符，不切坏多字节字）。
func garbageReason(s string) string {
	r := []rune(s)
	if len(r) > 255 {
		return string(r[:255])
	}
	return s
}
