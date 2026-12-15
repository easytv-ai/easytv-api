package service

import (
	"fmt"
	"time"

	"easytv-api/common"
	"easytv-api/model"
)

// 删文件失败后的重试：第一次 10 分钟后，之后每次翻倍，封顶一天；试满次数就停，留给人工。
const (
	storageGarbageFirstDelay = 10 * time.Minute
	storageGarbageMaxDelay   = 24 * time.Hour
	storageGarbageMaxTries   = 20
	storageGarbageBatch      = 100
)

// garbageStore 待删文件的账本。默认落库，测试里换成内存实现。
type garbageStore interface {
	Add(key, reason string, nextAt int64) error
	Due(now int64, limit int) ([]*model.StorageGarbage, error)
	Done(id int) error
	Defer(id, attempts int, reason string, nextAt int64) error
	Referenced(key string) bool
}

type dbGarbageStore struct{}

func (dbGarbageStore) Add(key, reason string, nextAt int64) error {
	return model.AddStorageGarbage(key, reason, nextAt)
}
func (dbGarbageStore) Due(now int64, limit int) ([]*model.StorageGarbage, error) {
	return model.DueStorageGarbage(now, limit)
}
func (dbGarbageStore) Done(id int) error { return model.DeleteStorageGarbage(id) }
func (dbGarbageStore) Defer(id, attempts int, reason string, nextAt int64) error {
	return model.DeferStorageGarbage(id, attempts, reason, nextAt)
}
func (dbGarbageStore) Referenced(key string) bool { return model.StorageKeyReferenced(key) }

var storageGarbage garbageStore = dbGarbageStore{}

// storageGarbageDelay 第 attempts 次失败之后隔多久再试。
func storageGarbageDelay(attempts int) time.Duration {
	d := storageGarbageFirstDelay
	for i := 1; i < attempts && d < storageGarbageMaxDelay; i++ {
		d *= 2
	}
	if d > storageGarbageMaxDelay {
		d = storageGarbageMaxDelay
	}
	return d
}

// RemoveStored 删掉存储里的一个文件。调用方已经把指向它的行删了（或者根本没写成），
// 所以这里删不掉就记到账本里等后台重试，不能悄悄丢开。返回这一次有没有删成。
func RemoveStored(key string) bool {
	if key == "" || DefaultStorage == nil {
		return false
	}
	err := DefaultStorage.Remove(key)
	if err == nil {
		return true
	}
	common.SysError(fmt.Sprintf("storage remove failed, queued for retry: key=%s err=%v", key, err))
	next := time.Now().Add(storageGarbageDelay(1)).Unix()
	if addErr := storageGarbage.Add(key, err.Error(), next); addErr != nil {
		// 库也写不进去（多半是数据库本身出了问题）：只能留日志，文件要人工清
		common.SysError(fmt.Sprintf("storage garbage record failed: key=%s err=%v", key, addErr))
	}
	return false
}

// RunStorageGarbageSweep 把到期的待删文件再删一遍，返回删成和仍然失败的数量。
func RunStorageGarbageSweep() (removed, failed int) {
	if DefaultStorage == nil {
		return 0, 0
	}
	now := time.Now()
	list, err := storageGarbage.Due(now.Unix(), storageGarbageBatch)
	if err != nil {
		common.SysError("storage garbage load failed: " + err.Error())
		return 0, 0
	}
	for _, row := range list {
		// 记账之后这个 key 又被资产行用上了就不能删，直接销账
		if storageGarbage.Referenced(row.StorageKey) {
			_ = storageGarbage.Done(row.Id)
			continue
		}
		rmErr := DefaultStorage.Remove(row.StorageKey)
		if rmErr == nil {
			if err := storageGarbage.Done(row.Id); err != nil {
				common.SysError(fmt.Sprintf("storage garbage settle failed: id=%d err=%v", row.Id, err))
			}
			removed++
			continue
		}
		failed++
		attempts := row.Attempts + 1
		var next int64
		if attempts < storageGarbageMaxTries {
			next = now.Add(storageGarbageDelay(attempts + 1)).Unix()
		} else {
			common.SysError(fmt.Sprintf("storage garbage gave up after %d tries, needs manual cleanup: key=%s err=%v", attempts, row.StorageKey, rmErr))
		}
		if err := storageGarbage.Defer(row.Id, attempts, rmErr.Error(), next); err != nil {
			common.SysError(fmt.Sprintf("storage garbage update failed: id=%d err=%v", row.Id, err))
		}
	}
	if removed > 0 || failed > 0 {
		common.SysLog(fmt.Sprintf("storage garbage sweep: removed %d, still failing %d", removed, failed))
	}
	return removed, failed
}
