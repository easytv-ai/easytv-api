package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"easytv-api/model"
	"easytv-api/setting"

	"github.com/qiniu/go-sdk/v7/auth/qbox"
	"github.com/qiniu/go-sdk/v7/storage"
)

const errFileIdentity = model.CheckChanged

func canPurgeFile(f model.StorageFile) bool {
	_, ok := purgeDestination(configuredStorage(), f)
	return ok
}

// 只信任服务端配置的目标。旧存储后端、已变化的根目录、桶、前缀和公开域名
// 均不得自动重定向到当前存储。拒绝带查询、片段、转义和非规范路径的 key。
func purgeDestination(store Storage, f model.StorageFile) (string, bool) {
	key := f.StorageKey
	if !isSafeKey(key) || strings.ContainsAny(key, "?#%:\x00") || filepath.ToSlash(filepath.Clean(key)) != key || !filepath.IsLocal(key) {
		return "", false
	}
	var url string
	switch s := store.(type) {
	case *LocalStorage:
		dir, err := filepath.Abs(s.Dir)
		if err != nil || s.Dir == "" || f.Provider != "local" || dir != f.Instance || f.Bucket != "" {
			return "", false
		}
		url = s.BaseUrl + "/" + key
		if s.BaseUrl == "" {
			url = "/upload/" + key
		}
	case *OSSStorage:
		if f.Provider != "oss" || s.Endpoint != f.Instance || s.Bucket != f.Bucket || s.Endpoint == "" || s.Bucket == "" || s.KeyId == "" || s.KeySecret == "" {
			return "", false
		}
		url = s.BaseUrl + "/" + key
		if s.Prefix != "" {
			key = strings.TrimPrefix(key, s.Prefix+"/")
			if s.objectKey(key) != f.StorageKey || !isSafeKey(key) {
				return "", false
			}
		}
	case *QiniuStorage:
		if f.Provider != "qiniu" || f.Instance != "" || f.Bucket == "" || f.Bucket != setting.GetQiniuBucketName() || !setting.IsQiniuEnabled() {
			return "", false
		}
		url = BuildQiniuURL(key)
	default:
		return "", false
	}
	hash := sha256.Sum256([]byte(url))
	return key, hex.EncodeToString(hash[:]) == f.URLHash
}

func verifyPurgeContent(ctx context.Context, r io.Reader, f model.StorageFile) error {
	if f.Size <= 0 {
		return errFileIdentity
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(r, f.Size+1))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return model.CheckRead
	}
	if n != f.Size || hex.EncodeToString(hash.Sum(nil)) != f.Checksum {
		return errFileIdentity
	}
	return nil
}

// 对象读回可能耗时较长。调用实际删除前再检查一次，暂停时保留原有队列。
func checkRemovalAllowed(ctx context.Context) error {
	if !purgeEnabled() {
		return model.ErrPurgePaused
	}
	return ctx.Err()
}

func removeVerifiedFile(ctx context.Context, f model.StorageFile) error {
	if err := checkRemovalAllowed(ctx); err != nil {
		return err
	}
	if f.State != model.FilePurgePending {
		return errFileIdentity
	}
	store := configuredStorage()
	key, ok := purgeDestination(store, f)
	if !ok {
		return model.CheckDestination
	}
	switch s := store.(type) {
	case *LocalStorage:
		return removeVerifiedLocal(ctx, f, key)
	case *OSSStorage:
		return s.removeVerified(ctx, f, key)
	case *QiniuStorage:
		return removeVerifiedQiniu(ctx, f, key)
	default:
		return errFileIdentity
	}
}

func removeVerifiedLocal(ctx context.Context, f model.StorageFile, key string) error {
	root, err := os.OpenRoot(f.Instance)
	if err != nil {
		return err
	}
	defer root.Close()
	name := filepath.FromSlash(key)
	before, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !before.Mode().IsRegular() || before.Size() != f.Size || !sameHistoricalObject(f, before.ModTime(), "") {
		return errFileIdentity
	}
	// Windows 预览短暂打开文件时会阻止删除。仅重试共享冲突，每次核对最初的
	// 文件身份、内容和暂停开关。持续占用仍交给现有待复核流程。
	const windowsSharingViolation = syscall.Errno(32)
	for attempt := 0; ; attempt++ {
		if err := checkRemovalAllowed(ctx); err != nil {
			return err
		}
		err = removeCheckedLocal(ctx, root, name, before, f)
		if runtime.GOOS != "windows" || !errors.Is(err, windowsSharingViolation) || attempt >= 3 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After((25 * time.Millisecond) << attempt):
		}
	}
}

func removeCheckedLocal(ctx context.Context, root *os.Root, name string, before os.FileInfo, f model.StorageFile) error {
	src, err := root.Open(name)
	if err != nil {
		return err
	}
	identity, err := src.Stat()
	if err != nil || !os.SameFile(before, identity) {
		_ = src.Close()
		if err != nil {
			return err
		}
		return errFileIdentity
	}
	err = verifyPurgeContent(ctx, src, f)
	closeErr := src.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	last, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !os.SameFile(last, before) || !last.ModTime().Equal(before.ModTime()) || last.Size() != before.Size() {
		return errFileIdentity
	}
	if err := checkRemovalAllowed(ctx); err != nil {
		return err
	}
	return root.Remove(name)
}

// 不通过 CDN 读回，不跟随重定向。仅处理应用以 forbid-overwrite 写入的单代对象。
// 版本化桶需要单独的版本登记，不能拿未带版本的 DELETE 代替。
func (s *OSSStorage) objectRequest(ctx context.Context, key, method, etag string) (*http.Response, error) {
	client := *s.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, method, s.objectURL(key), nil)
	if err != nil {
		return nil, err
	}
	if etag != "" {
		req.Header.Set("If-Match", etag)
	}
	req.Header.Set("Accept-Encoding", "identity")
	s.sign(req, nil, key)
	return client.Do(req)
}

func (s *OSSStorage) removeVerified(ctx context.Context, f model.StorageFile, key string) error {
	res, err := s.objectRequest(ctx, key, http.MethodGet, "")
	if err != nil {
		return err
	}
	etag := res.Header.Get("ETag")
	modified, _ := http.ParseTime(res.Header.Get("Last-Modified"))
	if res.StatusCode == http.StatusNotFound {
		_ = res.Body.Close()
		return model.CheckMissing
	}
	if res.Header.Get("x-oss-version-id") != "" {
		_ = res.Body.Close()
		return model.CheckVersion
	}
	if res.StatusCode != http.StatusOK {
		_ = res.Body.Close()
		return model.CheckRead
	}
	if !sameHistoricalObject(f, modified, etag) || res.ContentLength != f.Size || etag == "" || strings.HasPrefix(etag, "W/") {
		_ = res.Body.Close()
		return errFileIdentity
	}
	err = verifyPurgeContent(ctx, res.Body, f)
	_ = res.Body.Close()
	if err != nil {
		return err
	}
	if err := checkRemovalAllowed(ctx); err != nil {
		return err
	}
	res, err = s.objectRequest(ctx, key, http.MethodDelete, etag)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent || res.Header.Get("x-oss-delete-marker") != "" {
		return fmt.Errorf("oss delete status %d", res.StatusCode)
	}
	return nil
}

func removeVerifiedQiniu(ctx context.Context, f model.StorageFile, key string) error {
	mac := qbox.NewMac(setting.GetQiniuAccessKey(), setting.GetQiniuSecretKey())
	manager := storage.NewBucketManager(mac, &storage.Config{UseHTTPS: true})
	obj, err := manager.Get(f.Bucket, key, &storage.GetObjectInput{Context: ctx})
	if err != nil {
		return err
	}
	err = verifyPurgeContent(ctx, obj, f)
	_ = obj.Close()
	if err != nil {
		return err
	}
	info, err := manager.Stat(f.Bucket, key)
	if err != nil {
		return model.CheckRead
	}
	if !sameHistoricalObject(f, qiniuModified(info.PutTime), info.Hash) || info.Fsize != f.Size || info.Hash == "" || strings.Trim(obj.ETag, "\"") != info.Hash {
		return errFileIdentity
	}
	if err := checkRemovalAllowed(ctx); err != nil {
		return err
	}
	return manager.Delete(f.Bucket, key)
}
