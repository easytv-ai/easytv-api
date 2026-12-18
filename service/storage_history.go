package service

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/setting"
	"github.com/qiniu/go-sdk/v7/auth/qbox"
	"github.com/qiniu/go-sdk/v7/storage"
)

func reconcileHistory(parent context.Context, after int) int {
	ctx, cancel := context.WithTimeout(parent, time.Minute)
	defer cancel()
	store := configuredStorage()
	if store == nil {
		return after
	}
	next, registered, held, err := model.ReconcileHistoricalAssets(ctx, after, func(ctx context.Context, a model.Asset) ([]model.StorageFile, error) {
		return probeHistoricalAsset(ctx, store, a)
	}, func(f model.StorageFile) bool { return AutomaticRecycleEnabled() && canPurgeFile(f) })
	if err != nil {
		common.SysError("历史文件登记未完成，未核验记录已保留")
	}
	if registered > 0 || held > 0 {
		common.SysLog(fmt.Sprintf("历史文件核验：补登 %d 条，待核验 %d 条", registered, held))
	}
	return next
}

// 唯一允许自动发现的旧路径来自 NewStorageKey；不枚举桶，不抓取业务行中的 URL。
var historicalKey = regexp.MustCompile(`^([0-9]{4}/[0-9]{2}/[0-9]{2})/([0-9]{13})[a-zA-Z0-9]{6}(\.[a-z0-9]{1,9})?$`)

func evidenceHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
func historicalStamp(modified time.Time, tag string) string {
	return evidenceHash(fmt.Sprintf("%d:%s", modified.UnixNano(), tag))
}
func sameHistoricalObject(f model.StorageFile, modified time.Time, tag string) bool {
	return f.HistoricalStamp == "" || (!modified.IsZero() && f.HistoricalStamp == historicalStamp(modified, tag))
}
func qiniuModified(t int64) time.Time {
	if t <= 0 {
		return time.Time{}
	}
	return time.Unix(t/1e7, t%1e7*100)
}

func probeHistoricalAsset(ctx context.Context, store Storage, a model.Asset) ([]model.StorageFile, error) {
	match := historicalKey.FindStringSubmatch(a.StorageKey)
	if match == nil {
		return nil, model.CheckPath
	}
	if a.Size <= 0 || a.Size > UploadMaxBytes {
		return nil, model.CheckSize
	}
	ms, err := strconv.ParseInt(match[2], 10, 64)
	issued := time.UnixMilli(ms)
	if err != nil || issued.Format("2006/01/02") != match[1] || a.CreatedAt < issued.Unix() || a.CreatedAt > issued.Unix()+3600 {
		return nil, model.CheckTime
	}
	keys := []string{a.StorageKey}
	if a.CoverUrl != "" {
		if a.Type != model.AssetTypeVideo {
			return nil, model.CheckCover
		}
		// 旧版 coverKeyFor 的确定性派生规则。独立随机 URL 不能证明封面所有权。
		keys = append(keys, strings.TrimSuffix(a.StorageKey, path.Ext(a.StorageKey))+"_cover.jpg")
	}
	var files []model.StorageFile
	for i, key := range keys {
		f, err := storageTarget(store, key)
		if err != nil {
			return nil, err
		}
		url := a.Url
		if i == 1 {
			url = a.CoverUrl
		}
		f.URLHash = evidenceHash(url)
		if actual, ok := purgeDestination(store, f); !ok || actual != key {
			if i == 1 {
				return nil, model.CheckCover
			}
			return nil, model.CheckDestination
		}
		check := func(r io.Reader, n int64, modified time.Time, tag string) error {
			if n <= 0 {
				return model.CheckSize
			}
			if modified.IsZero() || modified.Unix() < issued.Unix()-2 {
				return model.CheckTime
			}
			if i == 0 {
				if n != a.Size {
					return model.CheckSize
				}
				if modified.Unix() > a.CreatedAt+2 {
					return model.CheckTime
				}
			} else {
				if n > 8<<20 || modified.Unix() > a.CreatedAt+3600 {
					return model.CheckCover
				}
				reader := bufio.NewReader(r)
				header, _ := reader.Peek(512)
				if http.DetectContentType(header) != "image/jpeg" {
					return model.CheckCover
				}
				r = reader
			}
			h := sha256.New()
			read, err := io.Copy(h, io.LimitReader(r, n+1))
			if err != nil || read != n {
				return model.CheckRead
			}
			f.Checksum = hex.EncodeToString(h.Sum(nil))
			f.Size = n
			f.State = model.FileReady
			f.HistoricalStamp = historicalStamp(modified, tag)
			return ctx.Err()
		}
		if err := readHistoricalObject(ctx, store, key, f, check); err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	return files, nil
}

func confirmHistoricalFile(parent context.Context, store Storage, f model.StorageFile) bool {
	key, ok := purgeDestination(store, f)
	if !ok {
		return false
	}
	if f.HistoricalStamp == "" {
		return true
	}
	return verifyCurrentObject(parent, store, key, f) == nil
}

// 包括尚未记录历史版本戳的普通上传，重试时也必须从源站重新读取全部字节。
func verifyCurrentObject(parent context.Context, store Storage, key string, f model.StorageFile) error {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	return readHistoricalObject(ctx, store, key, f, func(r io.Reader, n int64, modified time.Time, tag string) error {
		if n != f.Size || !sameHistoricalObject(f, modified, tag) {
			return errFileIdentity
		}
		return verifyPurgeContent(ctx, r, f)
	})
}

type historyReader func(io.Reader, int64, time.Time, string) error

func readHistoricalObject(ctx context.Context, store Storage, key string, f model.StorageFile, check historyReader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	switch s := store.(type) {
	case *LocalStorage:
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
		if !before.Mode().IsRegular() {
			return errFileIdentity
		}
		src, err := root.Open(name)
		if err != nil {
			return err
		}
		defer src.Close()
		info, err := src.Stat()
		if err != nil || !os.SameFile(before, info) {
			return errFileIdentity
		}
		if err := check(src, info.Size(), info.ModTime(), ""); err != nil {
			return err
		}
		last, err := root.Lstat(name)
		if err != nil || !os.SameFile(last, info) || !last.ModTime().Equal(info.ModTime()) || last.Size() != info.Size() {
			return errFileIdentity
		}
		return nil
	case *OSSStorage:
		if s.client == nil {
			return errFileIdentity
		}
		res, err := s.objectRequest(ctx, key, http.MethodGet, "")
		if err != nil {
			return err
		}
		defer res.Body.Close()
		tag := res.Header.Get("ETag")
		modified, err := http.ParseTime(res.Header.Get("Last-Modified"))
		if res.StatusCode == http.StatusNotFound {
			return model.CheckMissing
		}
		if res.StatusCode != http.StatusOK {
			return model.CheckRead
		}
		if err != nil || res.Header.Get("x-oss-version-id") != "" || tag == "" || strings.HasPrefix(tag, "W/") {
			return model.CheckVersion
		}
		return check(res.Body, res.ContentLength, modified, tag)
	case *QiniuStorage:
		mac := qbox.NewMac(setting.GetQiniuAccessKey(), setting.GetQiniuSecretKey())
		manager := storage.NewBucketManager(mac, &storage.Config{UseHTTPS: true})
		obj, err := manager.Get(f.Bucket, key, &storage.GetObjectInput{Context: ctx})
		if err != nil {
			return err
		}
		defer obj.Close()
		info, err := manager.Stat(f.Bucket, key)
		modified := qiniuModified(info.PutTime)
		if err != nil || info.Hash == "" || info.Hash != strings.Trim(obj.ETag, "\"") || info.Fsize != obj.ContentLength || modified.Unix() != obj.LastModified.Unix() {
			return errFileIdentity
		}
		return check(obj, info.Fsize, modified, info.Hash)
	}
	return errFileIdentity
}
