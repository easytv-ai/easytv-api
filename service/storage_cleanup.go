package service

import (
	"context"
	"fmt"
	"slices"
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

// 项目及资产只消费各自事务提交的文件 ID，共用同一并发上限。
var confirmedFileWorkers = make(chan struct{}, 2)

func PurgeProjectWithFiles(ctx context.Context, actor, team, project int, revision string) error {
	ids, err := model.ConfirmProjectFilePurge(ctx, actor, team, project, revision, canPurgeFile)
	if err != nil {
		return err
	}
	scheduleConfirmedFiles(ids)
	return nil
}

func RemoveAssets(ctx context.Context, actor, team int, req model.AssetRemovalRequest) (*model.AssetRemoval, error) {
	return finishAssetRemoval(req.Apply(ctx, actor, team, canPurgeFile))
}

func ConfirmAssetCleanup(ctx context.Context, actor, team int, filters model.AssetCleanupFilters, ids []int, purgeFiles bool) (*model.AssetRemoval, error) {
	if !purgeFiles {
		return model.ConfirmAssetCleanup(ctx, actor, team, filters, ids)
	}
	return finishAssetRemoval(model.ConfirmAssetCleanupWithFiles(ctx, actor, team, filters, ids, canPurgeFile))
}

func finishAssetRemoval(result *model.AssetRemoval, err error) (*model.AssetRemoval, error) {
	if err != nil {
		return nil, err
	}
	result.FilesPaused = scheduleConfirmedFiles(result.PendingFileIDs)
	return result, nil
}

var confirmedFileBacklog = make(chan struct{}, 32)

// 返回 true 表示本次有待处理的文件，但物理清理已暂停。
func scheduleConfirmedFiles(ids []int) bool {
	if len(ids) == 0 {
		return false
	}
	if !purgeEnabled() {
		return true
	}
	// 清理任务已持久化。即使源站缓慢，也不能为每次提交无限创建等待协程。
	select {
	case confirmedFileBacklog <- struct{}{}:
	default:
		return false
	}
	go func() {
		confirmedFileWorkers <- struct{}{}
		<-confirmedFileBacklog
		defer func() { <-confirmedFileWorkers }()
		// 移除已提交，关闭弹窗或断开连接不能取消文件复核。进程中断时由主节点续处理。
		collectConfirmedFiles(context.Background(), ids, model.CollectPendingFiles)
	}()
	return false
}

func collectConfirmedFiles(ctx context.Context, ids []int, collect func(context.Context, func(context.Context, model.StorageFile) error, []int) (int, int, error)) {
	// nil 会选择全局队列，禁止将空请求传给消费者。
	for group := range slices.Chunk(ids, model.FilePurgeBatchSize) {
		if ctx.Err() != nil || !purgeEnabled() {
			return
		}
		_, held, err := collect(ctx, removeVerifiedFile, group)
		if err != nil || held > 0 {
			common.SysError("记录已移除，部分原文件仍需复核")
		}
	}
}

// AutomaticRecycleEnabled 同时约束定时巡检和保存画布、任务结束时触发的软回收。
func AutomaticRecycleEnabled() bool {
	return !common.IsDevInstance() && purgeEnabled() && !common.GetEnvOrDefaultBool("ASSET_AUTO_PURGE_DISABLED", false)
}

func QueueConsumerAvailable() bool {
	return !common.IsDevInstance() && purgeEnabled() && model.StorageTrackingEnabled(model.DB)
}

// 已提交的文件队列与过期扫描分别运行。整批均处理完时继续拉取积压，失败时退避。
func runPendingQueue(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		delay := 5 * time.Minute
		if QueueConsumerAvailable() {
			done, held, err := model.CollectPendingFiles(ctx, removeVerifiedFile, nil)
			if err != nil {
				common.SysError("资产文件回收核验失败，保留队列等待复核")
			} else if done+held == model.FilePurgeBatchSize {
				delay = time.Second
			}
			if held > 0 {
				common.SysError(fmt.Sprintf("资产文件回收有 %d 个对象需人工复核", held))
			}
		}
		timer.Reset(delay)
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
	go runPendingQueue(ctx)
	go runRetention(ctx)
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	cursor, sourceCursor, mediaCursor, reviewCursor, historyCursor := 0, 0, 0, 0, 0
	var historyResume time.Time
	for {
		if purgeEnabled() {
			if AutomaticRecycleEnabled() {
				next, err := model.PurgeExpiredUserTrash(ctx, cursor, canPurgeFile)
				cursor = next
				if err != nil {
					common.SysError("部分历史软删除素材暂未能核验，已保留")
				}
				sourceCursor, err = model.PurgeRemovedAssetSources(ctx, sourceCursor, canPurgeFile)
				if err != nil {
					common.SysError("已移除来源的素材暂未能核验，已保留")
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
			// 补登排在本轮复核之后，不能直接签发清理凭证。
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
