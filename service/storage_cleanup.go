package service

import (
	"context"
	"fmt"
	"sync"
	"time"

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

func purgeEnabled() bool { return !common.GetEnvOrDefaultBool("ASSET_PURGE_DISABLED", false) }

// AutomaticRecycleEnabled 同时约束定时巡检和保存画布、任务结束时触发的软回收。
func AutomaticRecycleEnabled() bool {
	return !common.IsDevInstance() && purgeEnabled() && !common.GetEnvOrDefaultBool("ASSET_AUTO_PURGE_DISABLED", false)
}

func PurgeAssets(ctx context.Context, userID, teamID int, ids []int) (*model.AssetPurgeResult, error) {
	if !purgeEnabled() {
		return nil, model.ErrPurgePaused
	}
	result, err := model.PurgeUserAssets(ctx, userID, teamID, ids, false, canPurgeFile)
	if err == nil && len(result.PendingFileIDs) > 0 {
		wakeFilePurge(result.PendingFileIDs)
	}
	return result, err
}

// 不让联调或隔离进程代领其他实例的待清理文件。并发请求合并到本机的单一协程，
// 避免漏唤醒，持久授权仍以事务提交的 purge_pending 状态为准。
var purgeWorker = struct {
	sync.Mutex
	ids    []int
	active bool
}{}

func wakeFilePurge(ids []int) {
	purgeWorker.Lock()
	defer purgeWorker.Unlock()
	purgeWorker.ids = append(purgeWorker.ids, ids...)
	if purgeWorker.active {
		return
	}
	purgeWorker.active = true
	go func() {
		for {
			purgeWorker.Lock()
			if len(purgeWorker.ids) == 0 {
				purgeWorker.active = false
				purgeWorker.ids = nil
				purgeWorker.Unlock()
				return
			}
			n := min(len(purgeWorker.ids), 16)
			batch := purgeWorker.ids[:n:n]
			purgeWorker.ids = purgeWorker.ids[n:]
			purgeWorker.Unlock()
			collectFiles(context.Background(), batch)
		}
	}()
}

func collectFiles(ctx context.Context, ids []int) {
	if !purgeEnabled() {
		return
	}
	_, held, err := model.CollectPendingFiles(ctx, removeVerifiedFile, ids)
	if err != nil {
		common.SysError("资产文件回收核验失败，保留队列等待复核")
	}
	if held > 0 {
		common.SysError(fmt.Sprintf("资产文件回收有 %d 个对象需人工复核", held))
	}
}

// 仅优先处理管理员选中的失败项。文件仍由正常的五分钟清理队列消费。
func runStorageRetries(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if AutomaticRecycleEnabled() {
				processStorageRetries(ctx)
			}
		}
	}
}

func processStorageRetries(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	store := configuredStorage()
	if store == nil || !AutomaticRecycleEnabled() {
		return
	}
	if err := model.RetryStorageChecks(ctx, func(ctx context.Context, a model.Asset) ([]model.StorageFile, error) {
		return probeHistoricalAsset(ctx, store, a)
	}, func(f model.StorageFile) bool { return AutomaticRecycleEnabled() && canPurgeFile(f) }, func(f model.StorageFile) bool {
		return AutomaticRecycleEnabled() && confirmHistoricalFile(ctx, configuredStorage(), f)
	}); err != nil {
		common.SysError("手动核验未完成，已保留未确认的资产")
	}
	if ctx.Err() != nil || !AutomaticRecycleEnabled() {
		return
	}
	if err := model.RetryHeldFiles(ctx, func(ctx context.Context, f model.StorageFile) error {
		target := configuredStorage()
		key, ok := purgeDestination(target, f)
		if !ok {
			return model.CheckDestination
		}
		if err := verifyCurrentObject(ctx, target, key, f); err != nil {
			return err
		}
		if !AutomaticRecycleEnabled() || !canPurgeFile(f) {
			return model.ErrPurgePaused
		}
		return nil
	}); err != nil {
		common.SysError("文件清理重试未通过复核，已保留文件")
	}
}

// 非联调主节点负责过期巡检和持久队列恢复。主动删除和加工文件分别核验到期资格。
func RunAssetExpiry(ctx context.Context) {
	if common.IsDevInstance() {
		return
	}
	go runStorageRetries(ctx)
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	cursor, mediaCursor, reviewCursor, historyCursor := 0, 0, 0, 0
	var historyResume time.Time
	for {
		if purgeEnabled() {
			if AutomaticRecycleEnabled() {
				next, err := model.PurgeExpiredUserTrash(ctx, cursor, canPurgeFile)
				cursor = next
				if err != nil {
					common.SysError("部分回收站素材暂未能核验，已保留")
				}
				mediaCursor, err = model.PurgeExpiredMedia(ctx, mediaCursor, func(f model.StorageFile) bool {
					return confirmHistoricalFile(ctx, configuredStorage(), f)
				})
				if err != nil {
					common.SysError("部分加工文件或附件未能完成回收核验，已保留")
				}
				reviewCursor, err = model.ReviewHistoricalMedia(ctx, reviewCursor, canPurgeFile)
				if err != nil {
					common.SysError("历史加工文件或附件未通过复核，已保留")
				}
			}
			collectFiles(ctx, nil)
			// 补登排在本轮复核与消费之后，不能直接签发清理凭证。
			if AutomaticRecycleEnabled() && !time.Now().Before(historyResume) {
				historyCursor = reconcileHistory(ctx, historyCursor)
				if historyCursor == 0 {
					historyResume = time.Now().Add(6 * time.Hour)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
