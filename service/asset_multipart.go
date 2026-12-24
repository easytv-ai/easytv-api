package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"easytv-api/common"
	"easytv-api/model"
	"gorm.io/gorm"
)

type VideoUploadRequest struct {
	UploadKey       string `json:"upload_key"`
	Name            string `json:"name"`
	Mime            string `json:"mime"`
	Source          string `json:"source"`
	Size            int64  `json:"size"`
	ProjectId       int    `json:"project_id"`
	CanvasId        int    `json:"canvas_id"`
	LibraryCategory string `json:"library_category"`
}

type VideoUploadStatus struct {
	Enabled    bool         `json:"enabled"`
	Expired    bool         `json:"expired,omitempty"`
	Processing bool         `json:"processing,omitempty"`
	SessionId  string       `json:"session_id,omitempty"`
	PartSize   int64        `json:"part_size,omitempty"`
	Parts      []int        `json:"parts"`
	Asset      *model.Asset `json:"asset,omitempty"`
}

var (
	errMultipartDisabled = errors.New("分片上传暂不可用")
	errMultipartAccess   = errors.New("上传任务不存在或所属空间已变化")
	errMultipartBusy     = errors.New("上传任务正在处理中，请稍后重试")
	videoKeyPattern      = regexp.MustCompile(`^[!-~]{16,128}$`)
	videoSessionPattern  = regexp.MustCompile(`^[a-f0-9]{32}$`)
	videoPrefixPattern   = regexp.MustCompile(`^[a-zA-Z0-9._~/-]*$`)
	verifyVideoSlots     = make(chan struct{}, 2)
)

func videoStore() (*OSSStorage, error) {
	if !common.GetEnvOrDefaultBool("OSS_MULTIPART_ENABLED", false) || !model.StorageTrackingEnabled(model.DB) {
		return nil, errMultipartDisabled
	}
	return videoOSSStore()
}

// 内网地址只用于服务端。存储登记、浏览器签名与对外访问始终使用原有配置。
func videoOSSStore() (*OSSStorage, error) {
	s, ok := configuredStorage().(*OSSStorage)
	if !ok || s == nil || s.KeyId == "" || s.KeySecret == "" ||
		!ossEndpointPattern.MatchString(s.Endpoint) || strings.HasSuffix(s.Endpoint, "-internal.aliyuncs.com") ||
		!videoPrefixPattern.MatchString(s.Prefix) || strings.Contains(s.Prefix, "..") {
		return nil, errMultipartDisabled
	}
	return s.withVideoInternalEndpoint()
}

func (s *OSSStorage) withVideoInternalEndpoint() (*OSSStorage, error) {
	store := *s
	if internal := strings.TrimSpace(os.Getenv("OSS_INTERNAL_ENDPOINT")); internal != "" {
		if !ossEndpointPattern.MatchString(store.Endpoint) || internal != strings.TrimSuffix(store.Endpoint, ".aliyuncs.com")+"-internal.aliyuncs.com" {
			return nil, errMultipartDisabled
		}
		store.apiBase = "https://" + store.Bucket + "." + internal
	}
	return &store, nil
}

func (req VideoUploadRequest) session(user, team int) (*model.AssetMultipartUpload, error) {
	if user <= 0 || team < 0 || req.ProjectId < 0 || req.CanvasId < 0 || !videoKeyPattern.MatchString(req.UploadKey) {
		return nil, errMultipartAccess
	}
	req.Name = path.Base(strings.TrimSpace(req.Name))
	ext := strings.ToLower(path.Ext(req.Name))
	if req.Size <= 0 || req.Size > videoMaxSize || utf8.RuneCountInString(req.Name) > 200 || !((ext == ".mp4" && req.Mime == "video/mp4") || (ext == ".mov" && req.Mime == "video/quicktime")) {
		return nil, errors.New("分片上传仅支持不超过 2 GiB 的 MP4 或 MOV 视频")
	}
	if req.Source == "" {
		req.Source = model.AssetSourceUpload
	}
	switch req.Source {
	case model.AssetSourceUpload, model.AssetSourceCompose, model.AssetSourceMedia:
	default:
		return nil, errors.New("无效的上传用途")
	}
	if req.LibraryCategory != "" && (req.Source != model.AssetSourceUpload || !model.ValidLibraryCategory(req.LibraryCategory)) {
		return nil, errors.New("无效的资产收录分类")
	}
	u := &model.AssetMultipartUpload{UserId: user, RequestTeamId: team, TeamId: team, ProjectId: req.ProjectId, CanvasId: req.CanvasId, Bytes: req.Size, Source: req.Source, Mime: req.Mime, Name: req.Name, LibraryCategory: req.LibraryCategory}
	u.RequestHash = uploadDigest(fmt.Sprintf("video:%d:%d:%s", user, team, req.UploadKey))
	if err := checkVideoTarget(u, true); err != nil {
		return nil, err
	}
	return u, nil
}

// 和普通上传保持同一项目、空间、画布权限。续传与合并不能沿用已失效的授权。
func checkVideoTarget(u *model.AssetMultipartUpload, initial bool) error {
	project, team := u.ProjectId, u.RequestTeamId
	if u.CanvasId > 0 {
		cv, perm, err := CanvasAccess(u.UserId, u.CanvasId)
		if err != nil || !CanvasWritable(perm) || (project != cv.ProjectId && (!initial || project != 0)) {
			return errMultipartAccess
		}
		project = cv.ProjectId
		if project == 0 && team != 0 {
			return errMultipartAccess
		}
	}
	if project > 0 {
		p, ok := CanUploadToProject(u.UserId, project)
		if !ok || (u.CanvasId > 0 && p.TeamId != team) {
			return errMultipartAccess
		}
		team = p.TeamId
	} else if team > 0 {
		m := MembershipOf(u.UserId)
		if m == nil || m.TeamId != team {
			return errMultipartAccess
		}
	}
	if !initial && u.TeamId != team {
		return errMultipartAccess
	}
	u.ProjectId, u.TeamId = project, team
	return nil
}

func videoPayload(u *model.AssetMultipartUpload) string {
	return uploadDigest(fmt.Sprintf("%d:%d:%d:%d:%q:%q:%q:%q", u.ProjectId, u.TeamId, u.CanvasId, u.Bytes, u.Name, u.Mime, u.Source, u.LibraryCategory))
}

func (s *OSSStorage) videoDestination(u *model.AssetMultipartUpload) string {
	return uploadDigest(fmt.Sprintf("%q:%q:%q:%q:%t", s.Endpoint, s.Bucket, s.objectKey(u.StorageKey), s.BaseUrl, s.PublicRead))
}

func (s *OSSStorage) videoAsset(u *model.AssetMultipartUpload) *model.Asset {
	return &model.Asset{UserId: u.UserId, TeamId: u.TeamId, ProjectId: u.ProjectId, Type: model.AssetTypeVideo, Name: u.Name, Source: u.Source, Mime: u.Mime, Size: u.Bytes, StorageKey: u.StorageKey, Url: s.BaseUrl + "/" + s.objectKey(u.StorageKey), FileId: u.FileId, LibraryCategory: u.LibraryCategory}
}

func (s *OSSStorage) openVideo(ctx context.Context, u *model.AssetMultipartUpload) error {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return errStorageCheck
	}
	u.Id = hex.EncodeToString(random[:])
	u.StorageKey = NewStorageKey(u.Name)
	u.DestinationHash = s.videoDestination(u)
	row := &model.StorageReservation{UserId: u.UserId, TeamId: u.TeamId, ProjectId: u.ProjectId, Bytes: u.Bytes, Internal: s.videoAsset(u).InternalStorage(), State: model.ReservationHeld, Attempt: uploadDigest(u.StorageKey), RequestHash: u.RequestHash, PayloadHash: videoPayload(u)}
	r := &UploadReservation{row: row}
	err := model.DB.Transaction(func(tx *gorm.DB) error {
		existing, e := reserveUploadTx(tx, row)
		if e != nil {
			return e
		}
		if existing != nil {
			return errMultipartBusy
		}
		row.ExpiresAt = common.GetTimestamp() + 86400
		result := r.pending(tx).Update("expires_at", row.ExpiresAt)
		if result.Error != nil || result.RowsAffected != 1 {
			return errStorageCheck
		}
		f, e := model.BeginStorageFile(tx, "oss", s.Endpoint, s.Bucket, s.objectKey(u.StorageKey))
		if e != nil {
			return errStorageCheck
		}
		u.FileId = f.Id
		return nil
	})
	if err != nil {
		return err
	}
	// 不在数据库事务内等待 OSS。并发 init 由同一用户的预占行排斥。
	err = s.startVideo(ctx, u)
	if err == nil && model.DB.Create(u).Error != nil {
		err = errStorageCheck
		_ = s.videoXML(ctx, u, "DELETE", "?uploadId="+u.UploadId, nil, nil, nil)
	}
	if err != nil {
		r.Release()
		_ = model.FinishStorageFile(model.DB, u.FileId, "", "", 0, false)
	}
	return err
}

func loadVideoReservation(u *model.AssetMultipartUpload) (*UploadReservation, *model.Asset, error) {
	var row model.StorageReservation
	err := model.DB.Where("request_hash = ? AND attempt = ?", u.RequestHash, uploadDigest(u.StorageKey)).Take(&row).Error
	if err != nil || row.UserId != u.UserId || row.PayloadHash != videoPayload(u) {
		return nil, nil, errStorageCheck
	}
	if row.State == model.ReservationCommitted {
		var a model.Asset
		err = model.DB.Where("id = ? AND user_id = ? AND team_id = ? AND project_id = ?", row.AssetId, u.UserId, u.TeamId, u.ProjectId).Take(&a).Error
		if err != nil || a.SourceRemoveReason == "expired" || a.StorageKey != u.StorageKey {
			return nil, nil, errMultipartAccess
		}
		a.SourceExpiresAt = 0
		return nil, &a, nil
	}
	if row.State != model.ReservationHeld || row.ExpiresAt <= common.GetTimestamp() {
		return nil, nil, errUploadExpired
	}
	return &UploadReservation{row: &row}, nil, nil
}

func InitVideoUpload(ctx context.Context, user, team int, req VideoUploadRequest) (*VideoUploadStatus, error) {
	s, err := videoStore()
	if err != nil || !FFprobeAvailable() {
		return &VideoUploadStatus{}, nil
	}
	u, err := req.session(user, team)
	if err != nil {
		return nil, err
	}
	var saved model.AssetMultipartUpload
	err = model.DB.Where("request_hash = ? AND user_id = ? AND request_team_id = ?", u.RequestHash, user, team).Take(&saved).Error
	status := &VideoUploadStatus{Enabled: true, PartSize: videoPartSize, Parts: []int{}}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if err = s.openVideo(ctx, u); err != nil {
			return nil, err
		}
		status.SessionId = u.Id
		return status, nil
	}
	if err != nil {
		return nil, errStorageCheck
	}
	if videoPayload(u) != videoPayload(&saved) || saved.DestinationHash != s.videoDestination(&saved) {
		return nil, errMultipartAccess
	}
	status.SessionId = saved.Id
	_, status.Asset, err = loadVideoReservation(&saved)
	if errors.Is(err, errUploadExpired) {
		status.Expired = true
		return status, nil
	}
	if err != nil || status.Asset != nil {
		return status, err
	}
	// 浏览器或代理先超时后，用同一请求键轮询。已完成和已过期优先，
	// 持有合并租约时无需再访问 OSS，也无需重新签名或合并。
	if saved.LeaseUntil > common.GetTimestamp() {
		status.Processing = true
		return status, nil
	}
	parts, err := s.videoParts(ctx, &saved)
	if errors.Is(err, errMultipartMissing) {
		if err = s.checkMergedVideo(ctx, &saved); errors.Is(err, errMultipartMissing) {
			status.Expired = true
			return status, nil
		}
		if err == nil {
			for n := 1; n <= videoPartCount(saved.Bytes); n++ {
				status.Parts = append(status.Parts, n)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	for _, part := range parts {
		status.Parts = append(status.Parts, part.PartNumber)
	}
	return status, nil
}

func videoSession(user, team int, id string) (*OSSStorage, *model.AssetMultipartUpload, error) {
	s, err := videoStore()
	if err != nil {
		return nil, nil, err
	}
	var u model.AssetMultipartUpload
	if user <= 0 || team < 0 || !videoSessionPattern.MatchString(id) || model.DB.Where("id = ? AND user_id = ? AND request_team_id = ?", id, user, team).Take(&u).Error != nil ||
		u.DestinationHash != s.videoDestination(&u) || checkVideoTarget(&u, false) != nil {
		return nil, nil, errMultipartAccess
	}
	return s, &u, nil
}

type VideoPartSignatures struct {
	URL  string         `json:"url"`
	URLs map[int]string `json:"urls,omitempty"`
}

// 兼容单片请求。断点续传可一次签发最多六个不连续分片，共用同一次权限及预占核验。
func SignVideoParts(user, team int, id string, first int, parts []int) (*VideoPartSignatures, error) {
	batch := parts != nil
	if !batch {
		parts = []int{first}
	}
	if len(parts) == 0 || len(parts) > 6 || (first != 0 && first != parts[0]) {
		return nil, errMultipartSize
	}
	urls := make(map[int]string, len(parts))
	for _, part := range parts {
		if _, exists := urls[part]; exists || part <= 0 || part > videoPartCount(videoMaxSize) {
			return nil, errMultipartSize
		}
		urls[part] = ""
	}
	s, u, err := videoSession(user, team, id)
	if err != nil {
		return nil, err
	}
	_, asset, err := loadVideoReservation(u)
	if err != nil {
		return nil, err
	}
	if asset != nil || u.LeaseUntil > common.GetTimestamp() {
		return nil, errMultipartBusy
	}
	now := time.Now()
	for _, part := range parts {
		urls[part], err = s.signVideoPart(u, part, now)
		if err != nil {
			return nil, err
		}
	}
	result := &VideoPartSignatures{URL: urls[parts[0]]}
	if batch {
		result.URLs = urls
	}
	return result, nil
}

// 合并、校验和取消互斥，进程异常退出后可自动重试。计费结转另由事务保障。
func leaseVideo(u *model.AssetMultipartUpload) (func(), error) {
	now := common.GetTimestamp()
	until := now + 900
	result := model.DB.Model(u).Where("lease_until <= ?", now).Update("lease_until", until)
	if result.Error != nil || result.RowsAffected != 1 {
		return nil, errMultipartBusy
	}
	return func() { model.DB.Model(u).Where("lease_until = ?", until).Update("lease_until", 0) }, nil
}

func CompleteVideoUpload(ctx context.Context, user, team int, id string) (*model.Asset, error) {
	s, u, err := videoSession(user, team, id)
	if err != nil {
		return nil, err
	}
	release, err := leaseVideo(u)
	if err != nil {
		return nil, err
	}
	defer release()
	r, asset, err := loadVideoReservation(u)
	if err != nil || asset != nil {
		return asset, err
	}
	select {
	case verifyVideoSlots <- struct{}{}:
		defer func() { <-verifyVideoSlots }()
	default:
		return nil, errMultipartBusy
	}
	// 客户端超时可重试；一旦开始合并尽量完成登记，不重复拉取整部视频。
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 12*time.Minute)
	defer cancel()
	if err = s.mergeVideo(ctx, u); err != nil {
		return nil, err
	}
	asset = s.videoAsset(u)
	hash, err := s.verifyVideo(ctx, u, asset)
	if err != nil {
		return nil, err
	}
	if err = checkVideoTarget(u, false); err != nil {
		return nil, err
	}
	err = r.commitUpload(asset, func(tx *gorm.DB) error {
		return model.FinishStorageFile(tx, u.FileId, asset.Url, hash, u.Bytes, true)
	})
	if err != nil {
		return nil, errStorageCheck
	}
	coverAsset := *asset
	go EnsureAssetCover(&coverAsset)
	return asset, nil
}

func AbortVideoUpload(ctx context.Context, user, team int, id string) error {
	s, u, err := videoSession(user, team, id)
	if err != nil {
		return err
	}
	release, err := leaseVideo(u)
	if err != nil {
		return err
	}
	defer release()
	r, asset, err := loadVideoReservation(u)
	if errors.Is(err, errUploadExpired) || asset != nil {
		return nil
	}
	if err != nil {
		return err
	}
	err = s.videoXML(ctx, u, "DELETE", "?uploadId="+u.UploadId, nil, nil, nil)
	if err != nil && !errors.Is(err, errMultipartMissing) {
		return err
	}
	r.Release()
	_ = model.FinishStorageFile(model.DB, u.FileId, "", "", 0, false)
	return nil
}
