package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"easytv-api/common"
	"easytv-api/model"
	"gorm.io/gorm"
)

const directTicketVersion = 1

var (
	ErrDirectUnavailable = errors.New("当前存储不支持分片直传")
	errDirectExpired     = errors.New("直传凭证已失效，请重新上传")
)

// DirectUploadSession 浏览器直传一轮会话：预签名分片 URL + 服务端回执票。
type DirectUploadSession struct {
	Ticket    string             `json:"ticket"`
	Key       string             `json:"key"`
	UploadId  string             `json:"upload_id"`
	PartSize  int64              `json:"part_size"`
	PartCount int                `json:"part_count"`
	Parts     []DirectUploadPart `json:"parts"`
	ExpiresAt int64              `json:"expires_at"`
}

// DirectUploadPart 单个分片的 PUT 地址。
type DirectUploadPart struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
}

type directTicket struct {
	V         int    `json:"v"`
	UserId    int    `json:"uid"`
	TeamId    int    `json:"tid"`
	ProjectId int    `json:"pid"`
	Key       string `json:"key"`
	UploadId  string `json:"up"`
	Filename  string `json:"name"`
	Mime      string `json:"mime"`
	Source    string `json:"src"`
	Purpose   string `json:"pur"`
	Category  string `json:"cat"`
	Size      int64  `json:"size"`
	PartSize  int64  `json:"ps"`
	PartCount int    `json:"pc"`
	ReqHash   string `json:"rh"`
	Exp       int64  `json:"exp"`
}

func configuredOSS() *OSSStorage {
	s, _ := configuredStorage().(*OSSStorage)
	if s == nil || s.KeyId == "" || s.KeySecret == "" {
		return nil
	}
	return s
}

func signDirectTicket(t directTicket) (string, error) {
	raw, err := json.Marshal(t)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	return payload + "." + common.GenerateHMAC(payload), nil
}

func parseDirectTicket(token string, userId int) (*directTicket, error) {
	payload, sig, ok := strings.Cut(strings.TrimSpace(token), ".")
	if !ok || payload == "" || sig == "" || !hmacEqual(common.GenerateHMAC(payload), sig) {
		return nil, errDirectExpired
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil, errDirectExpired
	}
	var t directTicket
	if json.Unmarshal(raw, &t) != nil || t.V != directTicketVersion || t.UserId != userId || t.Key == "" || t.UploadId == "" {
		return nil, errDirectExpired
	}
	if t.Exp <= common.GetTimestamp() {
		return nil, errDirectExpired
	}
	return &t, nil
}

func hmacEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var v byte
	for i := range a {
		v |= a[i] ^ b[i]
	}
	return v == 0
}

func DirectTooLargeMessage() string {
	return fmt.Sprintf("文件超过大小限制（单个文件最大 %d MB）", UploadDirectMaxBytes>>20)
}

// BeginDirectUpload 预占额度、在 OSS 创建分片任务并签发各分片 PUT 地址。
func BeginDirectUpload(asset *model.Asset, idempotencyKey string) (*DirectUploadSession, *model.Asset, error) {
	oss := configuredOSS()
	if oss == nil {
		return nil, nil, ErrDirectUnavailable
	}
	if asset == nil || asset.Size <= 0 {
		return nil, nil, errors.New("文件为空")
	}
	if asset.Size > UploadDirectMaxBytes {
		return nil, nil, errors.New(DirectTooLargeMessage())
	}
	reservation, existing, err := ReserveDirectUpload(asset, idempotencyKey)
	if err != nil {
		return nil, nil, err
	}
	if existing != nil {
		return nil, existing, nil
	}
	uploadId, err := oss.BeginMultipart(asset.StorageKey, asset.Mime)
	if err != nil {
		reservation.Release()
		return nil, nil, err
	}
	partCount := DirectPartCount(asset.Size, DirectPartSize)
	if partCount < 1 || partCount > 10000 {
		_ = oss.AbortMultipart(asset.StorageKey, uploadId)
		reservation.Release()
		return nil, nil, errors.New("文件分片数量无效")
	}
	ttl := time.Until(time.Unix(reservationExpiry(reservation), 0))
	if ttl < time.Minute {
		ttl = time.Minute
	}
	parts := make([]DirectUploadPart, partCount)
	for i := 0; i < partCount; i++ {
		u, err := oss.PresignPart(asset.StorageKey, uploadId, i+1, ttl)
		if err != nil {
			_ = oss.AbortMultipart(asset.StorageKey, uploadId)
			reservation.Release()
			return nil, nil, err
		}
		parts[i] = DirectUploadPart{Number: i + 1, URL: u}
	}
	exp := reservationExpiry(reservation)
	ticket, err := signDirectTicket(directTicket{
		V: directTicketVersion, UserId: asset.UserId, TeamId: asset.TeamId, ProjectId: asset.ProjectId,
		Key: asset.StorageKey, UploadId: uploadId, Filename: asset.Name, Mime: asset.Mime,
		Source: asset.Source, Purpose: asset.Purpose, Category: asset.LibraryCategory,
		Size: asset.Size, PartSize: DirectPartSize, PartCount: partCount,
		ReqHash: reservationHash(reservation), Exp: exp,
	})
	if err != nil {
		_ = oss.AbortMultipart(asset.StorageKey, uploadId)
		reservation.Release()
		return nil, nil, err
	}
	return &DirectUploadSession{
		Ticket: ticket, Key: asset.StorageKey, UploadId: uploadId,
		PartSize: DirectPartSize, PartCount: partCount, Parts: parts, ExpiresAt: exp,
	}, nil, nil
}

func reservationExpiry(r *UploadReservation) int64 {
	if r == nil || r.row == nil {
		return common.GetTimestamp() + int64(uploadReservationTTL/time.Second)
	}
	return r.row.ExpiresAt
}

func reservationHash(r *UploadReservation) string {
	if r == nil || r.row == nil {
		return ""
	}
	return r.row.RequestHash
}

// CompleteDirectUpload 合并分片、核验大小与媒体头、写入资产。
func CompleteDirectUpload(userId int, ticket string) (*model.Asset, error) {
	oss := configuredOSS()
	if oss == nil {
		return nil, ErrDirectUnavailable
	}
	t, err := parseDirectTicket(ticket, userId)
	if err != nil {
		return nil, err
	}
	asset := ticketAsset(t)
	reservation, existing, err := resumeDirectReservation(t)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return existing, nil
	}
	// 已用相同请求键重开的上传不能沿用旧票据，也不能让旧票据释放当前预占。
	if reservation == nil || (reservation.row != nil && reservation.row.Attempt != uploadDigest(t.Key)) {
		return nil, errDirectExpired
	}
	trackedVideo := reservation.row != nil && asset.Type == model.AssetTypeVideo
	if trackedVideo {
		oss, err = oss.withVideoInternalEndpoint()
		if err != nil {
			return nil, errStorageCheck
		}
		// 仅限制合并期间的短请求。后台整片校验使用独立客户端。
		client := *oss.client
		if client.Timeout == 0 || client.Timeout > 30*time.Second {
			client.Timeout = 30 * time.Second
		}
		oss.client = &client
	}
	defer func() {
		if reservation != nil {
			reservation.Release()
		}
	}()

	url, etag, err := assembleDirectObject(oss, t, trackedVideo)
	if err != nil {
		return nil, err
	}
	asset.Url = url
	if trackedVideo {
		if err := oss.readVideoHeader(context.Background(), asset, etag); err != nil {
			return nil, err
		}
		err = reservation.commitUpload(asset, func(tx *gorm.DB) error {
			f, err := model.BeginStorageFile(tx, "oss", oss.Endpoint, oss.Bucket, oss.objectKey(t.Key))
			if err != nil {
				return err
			}
			asset.FileId = f.Id
			return finishVideoFile(tx, f.Id, url, etag, t.Size)
		})
	} else if err = RegisterRemoteObject(t.Key, url, etag, asset.Size); err == nil {
		err = reservation.Commit(asset)
	}
	if err != nil {
		return nil, err
	}
	reservation = nil
	if asset.Type == model.AssetTypeVideo {
		coverAsset := *asset
		go EnsureAssetCover(&coverAsset)
	}
	return asset, nil
}

func ticketAsset(t *directTicket) *model.Asset {
	return &model.Asset{
		LibraryCategory: t.Category,
		UserId:          t.UserId,
		TeamId:          t.TeamId,
		ProjectId:       t.ProjectId,
		Type:            model.AssetTypeFromMime(t.Mime),
		Name:            t.Filename,
		StorageKey:      t.Key,
		Mime:            t.Mime,
		Size:            t.Size,
		Source:          t.Source,
		Purpose:         t.Purpose,
	}
}

func assembleDirectObject(oss *OSSStorage, t *directTicket, trackedVideo bool) (url, etag string, err error) {
	parts, listErr := oss.ListParts(t.Key, t.UploadId)
	if listErr == nil {
		var total int64
		for i, p := range parts {
			if p.PartNumber != i+1 || p.ETag == "" {
				return "", "", errors.New("分片不完整，请重新上传")
			}
			total += p.Size
		}
		if total != t.Size || len(parts) != t.PartCount {
			return "", "", errors.New("上传大小与文件不符，请重新上传")
		}
		url, err = oss.CompleteMultipart(t.Key, t.UploadId, parts)
		if err != nil {
			return "", "", err
		}
	} else {
		// 合并可能已成功，凭证重试时按对象 HEAD 恢复。
		url = oss.BaseUrl + "/" + oss.objectKey(t.Key)
	}
	headSize, etag, ok, headErr := oss.HeadObject(t.Key)
	if headErr != nil || !ok || headSize != t.Size {
		if listErr != nil {
			return "", "", listErr
		}
		return "", "", errors.New("对象未完整写入，请重新上传")
	}
	checkMedia := t.Source == model.AssetSourceMedia || t.Source == model.AssetSourceCompose
	if checkMedia && !trackedVideo {
		head, readErr := oss.ReadObjectPrefix(t.Key, 512)
		if readErr != nil || !uploadMatchesMediaBytes(head, t.Mime) {
			return "", "", errors.New("无法识别文件或内容与媒体类型不符")
		}
	}
	return url, etag, nil
}

// 在后台按合并时记录的对象版本流式计算校验和。
func videoChecksum(ctx context.Context, oss *OSSStorage, key string, size int64, etag string) (string, error) {
	if etag == "" || strings.HasPrefix(etag, "W/") || size <= 0 {
		return "", errStorageCheck
	}
	res, err := oss.objectRequest(ctx, key, http.MethodGet, "\""+etag+"\"")
	if err != nil {
		return "", errStorageCheck
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.ContentLength != size || strings.Trim(res.Header.Get("ETag"), "\"") != etag {
		return "", errStorageCheck
	}
	hash := sha256.New()
	if n, err := io.Copy(hash, io.LimitReader(res.Body, size+1)); err != nil || n != size {
		return "", errStorageCheck
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// AbortDirectUpload 取消 OSS 分片并释放预占。
func AbortDirectUpload(userId int, ticket string) error {
	oss := configuredOSS()
	t, err := parseDirectTicket(ticket, userId)
	if err != nil {
		return err
	}
	if oss != nil {
		_ = oss.AbortMultipart(t.Key, t.UploadId)
	}
	if t.ReqHash != "" {
		ReleaseDirectReservation(t.ReqHash, t.Key)
	}
	return nil
}

func uploadMatchesMediaBytes(header []byte, mimeType string) bool {
	return UploadMatchesMedia(bytes.NewReader(header), mimeType)
}
