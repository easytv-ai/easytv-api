package service

import (
	"context"
	"easytv-api/common"
	"easytv-api/model"
	"time"
)

// Policy is off until an operator has reviewed the read-only preview.
// Keep the scanner independent of the existing verified file queue.
func runRetention(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	var next time.Time
	var cursor, retained, retry int
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		p, err := model.ReadRetentionPolicy()
		if err != nil {
			common.SysError("读取素材保留策略失败，已暂停本轮过期检查")
		} else if !p.AutomaticDue(time.Now().Unix()) || !AutomaticRecycleEnabled() {
			next = time.Time{}
			cursor = 0
		} else if !time.Now().Before(next) {
			scan, cancel := context.WithTimeout(ctx, 2*time.Minute)
			retry, err = model.SweepRetryMedia(scan, p, retry)
			if err != nil {
				common.SysError("已保留未能核验的任务重试素材")
			}
			retained, err = model.RecheckRetainedFiles(scan, retained, p, func(f model.StorageFile) bool { return AutomaticRecycleEnabled() && canPurgeFile(f) })
			if err != nil {
				common.SysError("延迟文件复核未完成")
			}
			if cursor == 0 {
				if err := model.SweepExpiredProjects(scan, time.Now().Unix()-int64(p.ProjectDays)*86400); err != nil {
					common.SysError("部分回收站项目尚未通过彻删复核")
				}
			}
			for pages := 0; pages < 20 && scan.Err() == nil && AutomaticRecycleEnabled(); pages++ {
				cursor, err = model.SweepAssetSources(scan, p, cursor)
				if err != nil {
					common.SysError("部分来源到期检查失败，保留未确认的素材")
					break
				}
				if cursor == 0 {
					break
				}
			}
			cancel()
			if cursor == 0 {
				next = time.Now().Add(time.Duration(p.ScanMinutes) * time.Minute)
			}
		}
		timer.Reset(time.Minute)
	}
}
