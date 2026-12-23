package providers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/service"
)

// 只持久化本机临时文件的随机文件名和已上传对象的凭据，不把临时签名地址下发到画布。
type deliveryObject struct {
	Temp, Key, URL, Mime, Ext, Digest string
	Size                              int64
}

func (o deliveryObject) path(id int) string {
	if filepath.Base(o.Temp) != o.Temp || !strings.HasPrefix(o.Temp, fmt.Sprintf("easytv-result-%d-", id)) {
		return ""
	}
	return filepath.Join(os.TempDir(), o.Temp)
}
func (o deliveryObject) release(id int) {
	if f := o.path(id); f != "" {
		_ = os.Remove(f)
	}
}

func retryDelivery(t *model.GenerationTask, now int64) error {
	if now >= t.DeliveryUntil {
		err := service.FailDelivery(t, model.DeliveryMissed, "生成结果暂时无法保存，预扣积分已退回")
		if err == nil {
			var o deliveryObject
			if json.Unmarshal([]byte(t.DeliveryObject), &o) == nil {
				o.release(t.Id)
				if o.Key != "" {
					service.RemoveStored(o.Key)
				}
			}
		}
		return err
	}
	return model.UpdateDelivery(model.DB, t, map[string]any{"delivery_next": min(now+30, t.DeliveryUntil)})
}

// 首次成功后单独计保存时限。转存失败优先使用原文件，已写入对象时只重试核验与入库。
func (p *EasyAPIProvider) saveMedia(t *model.GenerationTask, s mediaState, now int64) error {
	var o deliveryObject
	if t.DeliveryObject != "" {
		if err := json.Unmarshal([]byte(t.DeliveryObject), &o); err != nil {
			return retryDelivery(t, now)
		}
	}
	if t.DeliveryState != model.DeliverySaving && t.DeliveryState != model.DeliveryStored {
		t.DeliveryUntil = now + int64(min(max(common.GetEnvOrDefault("TASK_SAVE_MINUTES", 30), 5), 180))*60
	}
	checkpoint := func(state string, lease int64) error {
		data, err := json.Marshal(o)
		if err != nil {
			return err
		}
		if o.Temp == "" && o.URL == "" {
			data = nil // 下载失败时，下次重新取同一任务的结果地址。
		}
		fields := map[string]any{"delivery_state": state, "delivery_until": t.DeliveryUntil, "delivery_next": lease, "delivery_object": string(data), "progress": 98}
		if err := model.UpdateDelivery(model.DB, t, fields); err != nil {
			return err
		}
		t.DeliveryObject = string(data)
		t.DeliveryState = state
		t.DeliveryNext = lease
		return nil
	}
	if o.URL == "" {
		var file *os.File
		if o.path(t.Id) != "" {
			file, _ = os.Open(o.path(t.Id))
			if file != nil {
				h := sha256.New()
				n, err := io.Copy(h, file)
				if err != nil || n != o.Size || fmt.Sprintf("%x", h.Sum(nil)) != o.Digest {
					file.Close()
					file = nil
				}
			}
		}
		if file == nil {
			if s.Status != videoStatusSucceeded {
				if now >= t.DeliveryUntil {
					return retryDelivery(t, now)
				}
				// 实例切换或暂存文件丢失，重新取同一份生成结果。
				return model.UpdateDelivery(model.DB, t, map[string]any{"delivery_object": "", "delivery_next": now + 2})
			}
			if err := checkpoint(model.DeliverySaving, now+660); err != nil {
				return err
			}
			var err error
			file, o, err = p.downloadMedia(t, s)
			if err != nil {
				logDeliveryError(t.Id, err)
				return retryDelivery(t, common.GetTimestamp())
			}
		}
		if err := checkpoint(model.DeliverySaving, common.GetTimestamp()+670); err != nil {
			file.Close()
			if s.Status == videoStatusSucceeded {
				o.release(t.Id)
			}
			return err
		}
		if _, err := file.Seek(0, 0); err != nil {
			file.Close()
			return retryDelivery(t, common.GetTimestamp())
		}
		key := service.NewStorageKey(t.TaskNo + o.Ext)
		counter := &limitedCounter{r: file, limit: easyAPIDownloadLimit}
		target, err := service.SaveStorageObject(key, counter)
		file.Close()
		if err != nil || target == "" || counter.n != o.Size {
			service.RemoveStored(key)
			logDeliveryError(t.Id, err)
			return retryDelivery(t, common.GetTimestamp())
		}
		o.Key = key
		o.URL = target
		if err := checkpoint(model.DeliveryStored, common.GetTimestamp()+180); err != nil {
			return err
		}
	}
	if !o.readable() {
		return retryDelivery(t, common.GetTimestamp())
	}
	asset := &model.Asset{UserId: t.UserId, TeamId: t.TeamId, ProjectId: t.ProjectId, Type: t.Type, Name: t.TaskNo + o.Ext, Url: o.URL, StorageKey: o.Key, Mime: o.Mime, Size: o.Size, Source: model.AssetSourceGenerated, TaskId: t.Id}
	if err := service.CompleteDelivery(t, asset, p.deliveryCharge(t)); err != nil {
		if errors.Is(err, model.ErrTaskStatus) {
			return err
		}
		logDeliveryError(t.Id, err)
		return retryDelivery(t, common.GetTimestamp())
	}
	o.release(t.Id)
	go func() {
		service.EnsureAssetMediaInfo(asset)
		if asset.Type == model.AssetTypeVideo {
			service.EnsureAssetCover(asset)
		}
	}()
	return nil
}

func (o deliveryObject) readable() bool {
	if o.Size <= 0 || o.Key == "" {
		return false
	}
	if strings.HasPrefix(o.URL, "/upload/") {
		if filepath.Clean(o.Key) != filepath.FromSlash(o.Key) || !filepath.IsLocal(o.Key) || o.URL != "/upload/"+o.Key {
			return false
		}
		info, err := os.Stat(filepath.Join(service.UploadDir, o.Key))
		return err == nil && info.Mode().IsRegular() && info.Size() == o.Size
	}
	// 通过用户访问的地址核验，不能把 OSS 接收成功但 CDN 仍返回错误页的对象交给用户。
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.URL, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Range", "bytes=0-511")
	res, err := resultHTTP.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	if res.StatusCode == 206 {
		if !strings.HasSuffix(res.Header.Get("Content-Range"), fmt.Sprintf("/%d", o.Size)) {
			return false
		}
	} else if res.StatusCode != 200 || res.ContentLength >= 0 && res.ContentLength != o.Size {
		return false
	}
	header, err := io.ReadAll(io.LimitReader(res.Body, 512))
	if err != nil || int64(len(header)) != min(o.Size, 512) {
		return false
	}
	return service.UploadMatchesMedia(bytes.NewReader(header), o.Mime)
}

func (p *EasyAPIProvider) downloadMedia(t *model.GenerationTask, s mediaState) (file *os.File, o deliveryObject, err error) {
	var body io.ReadCloser
	switch {
	case s.Base64 != "":
		body = io.NopCloser(base64.NewDecoder(base64.StdEncoding, strings.NewReader(s.Base64)))
	case s.Url != "":
		body, err = openResult(s.Url)
	case t.Type == model.TaskTypeVideo:
		body, err = p.openVideoContent(t.ProviderTaskId)
	default:
		err = errors.New("图片缺少内容")
	}
	if err != nil {
		return
	}
	defer body.Close()
	file, err = os.CreateTemp("", fmt.Sprintf("easytv-result-%d-", t.Id))
	if err != nil {
		return
	}
	o.Temp = filepath.Base(file.Name())
	defer func() {
		if err != nil {
			file.Close()
			o.release(t.Id)
			file = nil
		}
	}()
	hash := sha256.New()
	o.Size, err = io.Copy(io.MultiWriter(file, hash), &limitedCounter{r: body, limit: easyAPIDownloadLimit})
	if err != nil {
		return
	}
	o.Digest = fmt.Sprintf("%x", hash.Sum(nil))
	if err = file.Sync(); err != nil {
		return
	}
	o.Mime, o.Ext, err = validateResult(file, o.Size, t.Type)
	return
}

func validateResult(f *os.File, size int64, kind string) (string, string, error) {
	invalid := errors.New("生成结果不完整或格式错误")
	if size < 12 {
		return "", "", invalid
	}
	var buf [512]byte
	n, _ := f.ReadAt(buf[:], 0)
	mime := http.DetectContentType(buf[:n])
	if kind == model.TaskTypeImage {
		if mime == "image/webp" && int64(binary.LittleEndian.Uint32(buf[4:8]))+8 == size && n >= 30 && string(buf[12:15]) == "VP8" {
			return mime, ".webp", nil
		}
		ext := map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif"}[mime]
		cfg, _, err := image.DecodeConfig(io.NewSectionReader(f, 0, size))
		if ext == "" || err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > 80_000_000 {
			return "", "", invalid
		}
		if _, _, err := image.Decode(io.NewSectionReader(f, 0, size)); err != nil {
			return "", "", invalid
		}
		return mime, ext, nil
	}
	if kind != model.TaskTypeVideo || string(buf[4:8]) != "ftyp" || !completeMP4(f, size) {
		return "", "", invalid
	}
	if service.FFprobeAvailable() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		dur, w, h, _ := service.ProbeMediaInfo(ctx, f.Name())
		if dur <= 0 || w <= 0 || h <= 0 {
			return "", "", invalid
		}
	}
	return "video/mp4", ".mp4", nil
}

// 不能只认扩展名或 ftyp，截断的下载可能还保留着 MP4 文件头。
func completeMP4(f io.ReaderAt, size int64) bool {
	var movie, media bool
	for off := int64(0); off < size; {
		var h [16]byte
		if _, err := f.ReadAt(h[:8], off); err != nil {
			return false
		}
		n := int64(binary.BigEndian.Uint32(h[:4]))
		header := int64(8)
		if n == 1 {
			if _, err := f.ReadAt(h[8:], off+8); err != nil {
				return false
			}
			n = int64(binary.BigEndian.Uint64(h[8:]))
			header = 16
		} else if n == 0 {
			n = size - off
		}
		if n < header || n > size-off {
			return false
		}
		if n > header {
			switch string(h[4:8]) {
			case "moov":
				movie = true
			case "mdat":
				media = true
			}
		}
		off += n
	}
	return movie && media
}
