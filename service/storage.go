package service

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/setting"
)

// Storage 文件存储抽象；用哪个实现由 ApplyStorageConfig 决定。
type Storage interface {
	// Save 写入文件，返回可访问的 URL。key 形如 "2026/09/08/xxx.png"。
	Save(key string, r io.Reader) (url string, err error)
	// Remove 兼容旧接口，当前禁止物理删除。
	Remove(key string) error
}

var (
	storageConfigMu sync.RWMutex
	// DefaultStorage 当前生效的存储实现。
	DefaultStorage Storage
	// UploadDir 本地上传目录（供 main.go 挂静态路由）。
	UploadDir = "./upload"
	// UploadBaseUrl 上传文件对外前缀；为空表示由本服务 /upload/ 提供。
	UploadBaseUrl = ""
	// UploadMaxBytes 单文件上限（走 API 中转的整文件上传）。
	UploadMaxBytes int64 = 200 * 1024 * 1024
	// UploadDirectMaxBytes 浏览器直传 OSS 的单文件上限（分片不经 API 请求体）。
	UploadDirectMaxBytes int64 = 2048 * 1024 * 1024
)

// DirectPartSize 浏览器直传每片大小。除最后一片外须 ≥ 100 KiB，这里用 8 MiB。
const DirectPartSize int64 = 8 << 20

// InitStorage 初始化存储（在 common.InitEnv 之后、setting 加载之后调用）。
func InitStorage() error {
	UploadDir = common.GetEnvOrDefaultString("UPLOAD_DIR", UploadDir)
	UploadMaxBytes = int64(common.GetEnvOrDefault("UPLOAD_MAX_MB", 200)) * 1024 * 1024
	UploadDirectMaxBytes = int64(common.GetEnvOrDefault("UPLOAD_DIRECT_MAX_MB", 2048)) * 1024 * 1024
	if UploadDirectMaxBytes < UploadMaxBytes {
		UploadDirectMaxBytes = UploadMaxBytes
	}
	if err := os.MkdirAll(UploadDir, 0o755); err != nil {
		return fmt.Errorf("create upload dir failed: %w", err)
	}
	ApplyStorageConfig()
	return nil
}

// ApplyStorageConfig 按当前配置重建 DefaultStorage（启动时与配置热更新后调用）。
// 优先级：OSS（env）> 七牛（DB setting）> 本地磁盘；UploadBaseUrl 来自 setting（回退 env）。
func ApplyStorageConfig() {
	storageConfigMu.Lock()
	defer storageConfigMu.Unlock()
	UploadBaseUrl = strings.TrimRight(setting.GetUploadBaseUrl(), "/")
	if oss := NewOSSStorageFromEnv(common.GetEnvOrDefaultString, common.GetEnvOrDefaultBool); oss != nil {
		DefaultStorage = oss
		common.SysLog(fmt.Sprintf("storage: aliyun oss bucket=%s base=%s", oss.Bucket, oss.BaseUrl))
		return
	}
	if setting.IsQiniuEnabled() {
		DefaultStorage = NewQiniuStorage()
		common.SysLog("storage: qiniu cloud " + setting.GetQiniuDomain())
		return
	}
	DefaultStorage = &LocalStorage{Dir: UploadDir, BaseUrl: UploadBaseUrl}
	common.SysLog("storage: local disk " + UploadDir)
}

func configuredStorage() Storage {
	storageConfigMu.RLock()
	defer storageConfigMu.RUnlock()
	return DefaultStorage
}

// LocalStorage 本地磁盘存储。
type LocalStorage struct {
	Dir     string
	BaseUrl string
}

func (s *LocalStorage) Save(key string, r io.Reader) (string, error) {
	if !isSafeKey(key) {
		return "", errors.New("invalid storage key")
	}
	full := filepath.Join(s.Dir, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return "", err
	}
	// 旧对象可能尚未登记。即使上传 key 撞名也不能截断或移除原文件。
	f, err := os.OpenFile(full, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o666)
	if err != nil {
		return "", err
	}
	_, copyErr := io.Copy(f, r)
	closeErr := f.Close()
	if copyErr != nil {
		return "", copyErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	if s.BaseUrl != "" {
		return s.BaseUrl + "/" + key, nil
	}
	return "/upload/" + key, nil
}

func (s *LocalStorage) Remove(key string) error { return model.ErrPurgePaused }

// NewStorageKey 生成按日期分目录的存储 key，保留原扩展名。
func NewStorageKey(filename string) string {
	ext := strings.ToLower(path.Ext(filename))
	if len(ext) > 10 {
		ext = ""
	}
	now := time.Now()
	return fmt.Sprintf("%s/%d%s%s", now.Format("2006/01/02"), now.UnixNano()/1e6, common.GetRandomString(6), ext)
}

// isSafeKey 禁止路径穿越与绝对路径。
func isSafeKey(key string) bool {
	if key == "" || strings.HasPrefix(key, "/") || strings.Contains(key, "..") || strings.Contains(key, "\\") {
		return false
	}
	return true
}
