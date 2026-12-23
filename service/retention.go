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
	var next, enrollment, sourceEnrollment, noticeAt time.Time
	var noticeCursor int
	var projectCursor, sourceCursor int
	var cursor, retained, retry int
	var revision int64
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		p, err := model.ReadRetentionPolicy()
		if err != nil {
			common.SysError("读取素材保留策略失败，已暂停本轮过期检查")
		} else if !p.Enabled || !AutomaticRecycleEnabled() {
			noticeAt, noticeCursor = time.Time{}, 0
			next, enrollment, sourceEnrollment = time.Time{}, time.Time{}, time.Time{}
			cursor, projectCursor, sourceCursor = 0, 0, 0
			retained, retry = 0, 0
		} else {
			if p.Revision != revision {
				noticeAt, noticeCursor = time.Time{}, 0
				// 保存后及时采用新的巡检间隔。启用提醒期仍由 AutomaticDue 限制。
				next, enrollment, sourceEnrollment = time.Time{}, time.Time{}, time.Time{}
				revision = p.Revision
			}
			if !time.Now().Before(enrollment) {
				scan, cancel := context.WithTimeout(ctx, time.Minute)
				projectCursor, err = model.EnrollLegacyTrash(scan, projectCursor)
				if err != nil {
					common.SysError("旧回收站项目补登记未完成，将重新核验")
				}
				cancel()
				if projectCursor == 0 {
					enrollment = time.Now().Add(time.Duration(p.ScanMinutes) * time.Minute)
				}
			}
			// 只补未来期限，启用等待期内也能处理已彻删项目的旧来源。
			if !time.Now().Before(sourceEnrollment) {
				scan, cancel := context.WithTimeout(ctx, time.Minute)
				sourceCursor, err = model.EnrollRetiredProjectSources(scan, sourceCursor)
				cancel()
				if err != nil {
					common.SysError("已清理项目的历史来源补登记未完成，将重新核验")
				} else if sourceCursor == 0 {
					sourceEnrollment = time.Now().Add(time.Duration(p.ScanMinutes) * time.Minute)
				}
			}
			// 启用后的等待期也要发提醒，不能等第一次清理才通知。
			if !time.Now().Before(noticeAt) {
				scan, cancel := context.WithTimeout(ctx, time.Minute)
				for pages := 0; pages < 20 && scan.Err() == nil && AutomaticRecycleEnabled(); pages++ {
					noticeCursor, err = model.NotifyExpiringAssets(scan, p, noticeCursor)
					if err != nil {
						common.SysError("素材到期提醒未完成，下轮重试")
						break
					}
					if noticeCursor == 0 {
						noticeAt = time.Now().Add(time.Duration(p.ScanMinutes) * time.Minute)
						break
					}
				}
				cancel()
			}
			if !p.AutomaticDue(time.Now().Unix()) || time.Now().Before(next) {
				timer.Reset(time.Minute)
				continue
			}
			scan, cancel := context.WithTimeout(ctx, 2*time.Minute)
			retry, err = model.SweepRetryMedia(scan, p, retry)
			if err != nil {
				common.SysError("已保留未能核验的任务重试素材")
			}
			retained, err = model.RecheckRetainedFiles(scan, retained, p, func(f model.StorageFile) bool { return AutomaticRecycleEnabled() && canPurgeFile(f) })
			if err != nil {
				common.SysError("延迟文件复核未完成")
			}
			cancel()
			if cursor == 0 {
				projects, stop := context.WithTimeout(ctx, 2*time.Minute)
				if err := model.SweepExpiredProjects(projects, time.Now().Unix()-int64(p.ProjectDays)*86400); err != nil {
					common.SysError("部分回收站项目尚未通过彻删复核")
				}
				stop()
			}
			// 即使部分项目复核耗尽预算，普通来源也能独立推进下一页。
			scan, cancel = context.WithTimeout(ctx, 2*time.Minute)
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
