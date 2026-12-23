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
	store := configuredStorage()
	if store == nil || !isSafeKey(key) {
		return "", errors.New("存储未初始化或文件路径无效")
	}
	if !model.StorageTrackingEnabled(model.DB) {
		return store.Save(key, r)
	}
	target, err := storageTarget(store, key)
	if err != nil {
		return "", err
	}
	return uploadTrackedObject(store, key, r, target)
}

func storageTarget(store Storage, key string) (model.StorageFile, error) {
	var provider, instance, bucket string
	objKey := key
	switch s := store.(type) {
	case *LocalStorage:
		provider = "local"
		dir, err := filepath.Abs(s.Dir)
		if err != nil {
			return model.StorageFile{}, err
		}
		instance = dir
	case *OSSStorage:
		provider, instance, bucket, objKey = "oss", s.Endpoint, s.Bucket, s.objectKey(key)
	case *QiniuStorage:
		provider, bucket = "qiniu", setting.GetQiniuBucketName()
	default:
		return model.StorageFile{}, errors.New("无法确认上传存储位置")
	}
	return model.NewStorageFile(provider, instance, bucket, objKey), nil
}

// RegisterRemoteObject 直传完成后登记已在对象存储中的文件（不经过本机中转）。
func RegisterRemoteObject(key, url, checksum string, size int64) error {
	store := configuredStorage()
	if store == nil || !isSafeKey(key) || strings.TrimSpace(url) == "" || size <= 0 {
		return errors.New("存储未初始化或文件路径无效")
	}
	if !model.StorageTrackingEnabled(model.DB) {
		return nil
	}
	target, err := storageTarget(store, key)
	if err != nil {
		return err
	}
	file, err := model.BeginStorageFile(model.DB, target.Provider, target.Instance, target.Bucket, target.StorageKey)
	if err != nil {
		return err
	}
	return model.FinishStorageFile(model.DB, file.Id, url, checksum, size, true)
}

func uploadTrackedObject(store Storage, key string, r io.Reader, target model.StorageFile) (string, error) {
	file, err := model.BeginStorageFile(model.DB, target.Provider, target.Instance, target.Bucket, target.StorageKey)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	var size uploadSize
	url, saveErr := store.Save(key, io.TeeReader(r, io.MultiWriter(hash, &size)))
	if saveErr == nil && (strings.TrimSpace(url) == "" || target.Provider == "qiniu" && target.Bucket != setting.GetQiniuBucketName()) {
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
