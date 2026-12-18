package main

import (
	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/service"
	"fmt"
	"time"
)

// Reconcile in the API process only. Repeated runs are safe. The old
// garbage queue, unverified files and legacy business rows are never replayed.
func monitorAssetStorage() {
	ticker := time.NewTicker(30 * time.Minute)
	defer ticker.Stop()
	cursor := 0
	for t := range ticker.C {
		if service.AutomaticRecycleEnabled() {
			next, count, recycleErr := model.RecycleUnusedMedia(cursor)
			cursor = next
			if recycleErr != nil {
				common.SysError("加工文件回收核验未完成，相关文件已保留")
			}
			if count > 0 {
				common.SysLog(fmt.Sprintf("已软回收 %d 个无引用的加工文件或附件", count))
			}
		}
		if n, err := model.QuarantineInterruptedUploads(t.Unix()); err != nil {
			common.SysError("文件上传对账失败")
		} else if n > 0 {
			common.SysError(fmt.Sprintf("已将 %d 个中断上传转为待核验", n))
		}
		report, err := model.StorageIncidents(nil, t.Unix())
		if err != nil {
			common.SysError("文件绑定对账失败")
			continue
		}
		if report.Unverified+report.Unbound+report.Unresolved > 0 {
			common.SysError(fmt.Sprintf("资产对账 未核验=%d 未绑定=%d 来源待核=%d 历史队列=%d", report.Unverified, report.Unbound, report.Unresolved, report.LegacyQueue))
		}
	}
}
