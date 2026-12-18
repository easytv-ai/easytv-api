package service

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"path/filepath"
	"strings"

	"easytv-api/model"
	"easytv-api/setting"
)

// Keep the storage snapshot used for this transfer. Only a confirmed upload
// is eligible for binding. Timeout/DB failure leaves evidence for reconciliation.
func SaveStorageObject(key string, r io.Reader) (string, error) {
	store := DefaultStorage
	if store == nil || !isSafeKey(key) {
		return "", errors.New("存储未初始化或文件路径无效")
	}
	if !model.StorageTrackingEnabled(model.DB) {
		return store.Save(key, r)
	}
	var provider, instance, bucket string
	objKey := key
	switch s := store.(type) {
	case *LocalStorage:
		provider = "local"
		dir, err := filepath.Abs(s.Dir)
		if err != nil {
			return "", err
		}
		instance = dir
	case *OSSStorage:
		provider, instance, bucket, objKey = "oss", s.Endpoint, s.Bucket, s.objectKey(key)
	case *QiniuStorage:
		provider, bucket = "qiniu", setting.GetQiniuBucketName()
	default:
		return "", errors.New("无法确认上传存储位置")
	}
	file, err := model.BeginStorageFile(model.DB, provider, instance, bucket, objKey)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	var size uploadSize
	url, saveErr := store.Save(key, io.TeeReader(r, io.MultiWriter(hash, &size)))
	if saveErr == nil && (strings.TrimSpace(url) == "" || provider == "qiniu" && bucket != setting.GetQiniuBucketName()) {
		saveErr = errors.New("上传期间存储配置变化或未返回有效地址")
	}
	if err := model.FinishStorageFile(model.DB, file.Id, url, hex.EncodeToString(hash.Sum(nil)), int64(size), saveErr == nil); err != nil {
		return "", err
	}
	if saveErr != nil {
		return "", saveErr
	}
	return url, nil
}

type uploadSize int64

func (n *uploadSize) Write(p []byte) (int, error) { *n += uploadSize(len(p)); return len(p), nil }
