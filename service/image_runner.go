package service

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"easytv-api/common"
	"easytv-api/model"

	"github.com/gofrs/flock"
	"gorm.io/gorm"
)

// 只在启动 HTTP 服务和批量 worker 之前初始化一次，网关配置热更新不改变它。
var imageRunner string

func ImageRunner() string { return imageRunner }

// InitImageRunner 同步图片请求随进程退出而丢失。仅接管本地同标签、同端口
// 上次启动留下的标记，不能根据共享库里的运行时间或进度判断进程是否退出。
func InitImageRunner() (func(), error) {
	tag := sha256.Sum256([]byte(common.WorkerTag()))
	path := filepath.Join(common.LogDir, fmt.Sprintf(".image-runner-%x-%d", tag[:8], common.Port))
	runner, release, err := claimImageRunner(path)
	if err != nil {
		return nil, err
	}
	imageRunner = runner
	return release, nil
}

func claimImageRunner(path string) (string, func(), error) {
	lock := flock.New(path + ".lock")
	ok, err := lock.TryLock()
	if err != nil {
		return "", nil, err
	}
	if !ok {
		return "", nil, errors.New("图片生成进程仍在运行")
	}
	release := func() { _ = lock.Unlock() }
	runner, err := rotateImageRunner(path)
	if err != nil {
		release()
		return "", nil, err
	}
	return runner, release, nil
}

func rotateImageRunner(path string) (string, error) {
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if len(old) > 0 {
		if _, err := hex.DecodeString(string(old)); err != nil || len(old) != 32 {
			return "", errors.New("图片生成进程标记无效")
		}
		// 退分失败时保留原标记，下一次启动可以安全重试。
		if err := recoverInterruptedImages(string(old)); err != nil {
			return "", err
		}
	}
	var id [16]byte
	rand.Read(id[:])
	runner := hex.EncodeToString(id[:])
	return runner, os.WriteFile(path, []byte(runner), 0600)
}

// 在查询和事务内的状态更新上复用同一条件，防止查询后任务已结束或已获得网关任务号。
func interruptedImages(db *gorm.DB, runner string) *gorm.DB {
	return db.Where("image_runner = ? AND type = ? AND status = ? AND provider_task_id = '' AND result_asset_id = 0",
		runner, model.TaskTypeImage, model.TaskStatusRunning)
}

func recoverInterruptedImages(runner string) error {
	if runner == "" {
		return nil
	}
	var ids []int
	if err := interruptedImages(model.DB.Model(&model.GenerationTask{}), runner).Pluck("id", &ids).Error; err != nil {
		return err
	}
	var failures []error
	for _, id := range ids {
		err := failTask(id, "服务重启中断了图片生成，预扣积分已退回，请重新生成", runner)
		if err != nil && !errors.Is(err, model.ErrTaskStatus) {
			failures = append(failures, fmt.Errorf("图片任务 #%d: %w", id, err))
		}
	}
	return errors.Join(failures...)
}
