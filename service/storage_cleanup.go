package service

import (
	"fmt"

	"easytv-api/common"
	"easytv-api/model"
)

// RemoveStored 保持旧清理入口的返回语义：在无法确认归属、引用与对象代次时，
// 只记待核对的 key，不调用存储服务。next_at=0 也不会被旧的定时进程自动拾取。
func RemoveStored(key string) bool {
	if key == "" {
		return false
	}
	if model.DB == nil {
		common.SysError(fmt.Sprintf("storage cleanup held without DB: key=%s", key))
		return false
	}
	if err := model.AddStorageGarbage(key, "资产保护期，待核验原始存储与文件引用", 0); err != nil {
		common.SysError(fmt.Sprintf("storage cleanup hold failed: key=%s err=%v", key, err))
	}
	return false
}

// RunStorageGarbageSweep 历史队列只有 key，不能据当前存储配置销账或重试。
func RunStorageGarbageSweep() (removed, failed int) { return 0, 0 }
