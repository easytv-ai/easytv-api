package service

import (
	"context"
	"fmt"
	"sync"
	"time"

	"easytv-api/common"
	"easytv-api/model"
)

// 仅对队列任务使用远程能力。封面、首尾帧等同步操作仍检测当前机器。
func MediaProcessingAvailable() bool {
	if common.ProcessRole() == common.RoleAPIOnly {
		return model.MediaWorkerOnline()
	}
	return FFmpegAvailable() && FFprobeAvailable()
}

type mediaClaim func() func()

// 每个槽位完成一项再领取下一项。轮流从裁剪、合成、复合作业取任务。
func serveMediaSlot(ctx context.Context, claims []mediaClaim, next int, idle time.Duration) {
	for ctx.Err() == nil {
		var run func()
		for i := 0; i < len(claims) && ctx.Err() == nil; i++ {
			claim := claims[next]
			next = (next + 1) % len(claims)
			if run = claim(); run != nil {
				break
			}
		}
		if run != nil {
			run()
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(idle):
		}
	}
}

func claimMediaRun(claim func() *model.MediaJob) mediaClaim {
	return func() func() {
		j := claim()
		if j == nil {
			return nil
		}
		return func() {
			defer func() {
				if r := recover(); r != nil {
					common.SysError(fmt.Sprintf("media job %d panic: %v", j.Id, r))
					finishMediaFail(j, "处理异常")
				}
			}()
			if j.Engine == model.MediaEnginePipeline {
				runPipelineJob(j)
				return
			}
			runMediaJob(j)
		}
	}
}

func claimComposeRun() func() {
	j := model.ClaimComposeJob()
	if j == nil {
		return nil
	}
	return func() {
		defer func() {
			if r := recover(); r != nil {
				common.SysError(fmt.Sprintf("compose job %d panic: %v", j.Id, r))
				finishComposeFail(j, "合成异常")
			}
		}()
		runComposeJob(j)
	}
}

func ServeMediaQueue(ctx context.Context, concurrency int) {
	common.SysLog(fmt.Sprintf("media queue started: concurrency=%d", concurrency))
	claims := []mediaClaim{claimMediaRun(model.ClaimMediaJob), claimComposeRun, claimMediaRun(claimReadyPipelineJob)}
	var wg sync.WaitGroup
	for n := 0; n < concurrency; n++ {
		wg.Add(1)
		go func() { defer wg.Done(); serveMediaSlot(ctx, claims, n%len(claims), 2*time.Second) }()
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		ResetStaleMediaJobs()
		ResetStaleComposeJobs()
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case <-ticker.C:
		}
	}
}
