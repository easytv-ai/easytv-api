package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/service"
	"easytv-api/service/providers"
)

// 独立进程不监听 HTTP，不执行账号初始化、账单、批次推进等 API 全局任务。
func runStandaloneMedia(concurrency int) error {
	if _, err := model.ReadRetentionPolicy(); err != nil {
		return err
	}
	if err := service.InitStorage(); err != nil {
		return err
	}
	service.ApplyMediaConfig()
	if !service.FFmpegAvailable() || !service.FFprobeAvailable() {
		return fmt.Errorf("media-worker requires ffmpeg and ffprobe")
	}
	providers.RegisterProviderFromSettings()
	if err := model.TouchMediaWorkerPool(); err != nil {
		return fmt.Errorf("media-worker heartbeat (start the updated API first): %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		service.ServeMediaQueue(ctx, concurrency)
	}()
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for i := 1; ; i++ {
		select {
		case <-ctx.Done():
			common.SysLog("media-worker stopping, draining active jobs")
			<-done
			return nil
		case <-tick.C:
			if i%6 == 0 {
				if _, err := model.ReadRetentionPolicy(); err != nil {
					common.SysError("读取素材保留策略失败，继续使用上一版本")
				}
				if err := model.SyncSettings(); err != nil {
					common.SysError(err.Error())
				} else {
					providers.RefreshProviderFromSettings()
					service.ApplyStorageConfig()
					service.ApplyMediaConfig()
				}
			}
			if !service.FFmpegAvailable() || !service.FFprobeAvailable() {
				stop()
				<-done
				return fmt.Errorf("media-worker lost ffmpeg or ffprobe")
			}
			if err := model.TouchMediaWorkerPool(); err != nil {
				common.SysError("media-worker heartbeat: " + err.Error())
			}
		}
	}
}
