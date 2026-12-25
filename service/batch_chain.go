package service

import (
	"encoding/json"
	"fmt"
	"strings"

	"easytv-api/model"
)

// 多镜视频衔接：后一镜的首帧用前一镜的末帧。
// 抽帧发生在 worker 提交前，浏览器关掉也继续。抽到的图片 id 写回依赖，重跑不再抽。

// lastFrameExtractor 测试可替换。默认就是续写用的 ExtractLastFrame。
var lastFrameExtractor = ExtractLastFrame

// videoRoleReader 这个模型收不收首帧、收不收参考视频。known=false 表示读不到参数表，不要猜。
// 默认当未知；providers 启动时换成读网关参数表（service 不能反向 import providers）。
var videoRoleReader = func(string) (firstFrame, referenceVideo, known bool) {
	return false, false, false
}

// SetVideoRoleReader 由 providers 在 init 里接上网关参数表。
func SetVideoRoleReader(fn func(modelName string) (firstFrame, referenceVideo, known bool)) {
	if fn != nil {
		videoRoleReader = fn
	}
}

// firstFrameExcludesReader 这个模型的首帧不能和哪些角色一起交。known=false 表示没写互斥，不要删素材。
var firstFrameExcludesReader = func(string) (excludes []string, known bool) {
	return nil, false
}

// SetFirstFrameExcludesReader 由 providers 在 init 里接上网关 media_constraints。
func SetFirstFrameExcludesReader(fn func(modelName string) (excludes []string, known bool)) {
	if fn != nil {
		firstFrameExcludesReader = fn
	}
}

// batchOwnedAsset 读一条本空间的素材。测试可替换，避免抽帧单测去打数据库。
var batchOwnedAsset = ResolveOwnedAsset

// resolveLastFrameChain 把等待中条目的 last_frame 依赖抽成图片。抽帧失败或模型不收首帧则该条标失败。
func resolveLastFrameChain(b *model.GenerationBatch, items []*model.GenerationBatchItem, byNode map[string]*model.GenerationBatchItem, graphNodes *map[string]composeGraphNode) {
	for _, it := range items {
		if it.Status != model.BatchItemWaiting || !dependsOnLastFrame(it, b.RemakeStage != "") {
			continue
		}
		prevDepends, prevInputs, prevParams := it.Depends, it.Inputs, it.Params
		extract := lastFrameExtractor
		if b.RemakeStage != "" {
			extract = func(_ int, video *model.Asset) (*model.Asset, error) {
				return remakeFrame(b, it, video)
			}
		}
		fail, changed := settleLastFrameWith(b.UserId, it, extract, func(nodeId string) (*model.Asset, bool) {
			return upstreamVideo(b, nodeId, byNode, graphNodes)
		})
		if fail != "" {
			it.Depends, it.Inputs, it.Params = prevDepends, prevInputs, prevParams
			msg := truncate(fail, 500)
			if model.UpdateBatchItem(it.Id, []string{model.BatchItemWaiting}, map[string]any{"status": model.BatchItemFailed, "error": msg}) {
				it.Status, it.Error = model.BatchItemFailed, msg
			}
			continue
		}
		if !changed {
			continue
		}
		if !model.UpdateBatchItem(it.Id, []string{model.BatchItemWaiting}, map[string]any{
			"depends": it.Depends, "inputs": it.Inputs, "params": it.Params,
		}) {
			it.Depends, it.Inputs, it.Params = prevDepends, prevInputs, prevParams
		}
	}
}

func dependsOnLastFrame(it *model.GenerationBatchItem, remake bool) bool {
	for _, d := range it.ParseDepends() {
		if d.From == model.BatchDependFromLastFrame && (remake || !browserFrameDependency(it, d)) {
			return true
		}
	}
	return false
}

// upstreamVideo 上游视频。ready=false 表示还在等；ready=true 且 asset=nil 表示等完了但没有成片。
func upstreamVideo(b *model.GenerationBatch, nodeId string, byNode map[string]*model.GenerationBatchItem, graphNodes *map[string]composeGraphNode) (*model.Asset, bool) {
	assetId := 0
	if dep := byNode[nodeId]; dep != nil {
		if dep.Status != model.BatchItemSucceeded {
			return nil, false
		}
		assetId = dep.AssetId
	} else {
		assetId = canvasNodeAsset(b, nodeId, graphNodes)
	}
	if assetId <= 0 {
		return nil, true
	}
	asset, err := batchOwnedAsset(b.UserId, b.TeamId, assetId)
	if err != nil {
		return nil, true
	}
	return asset, true
}

// settleLastFrameItem 补上已经就绪的末帧依赖。changed 表示 Depends / Inputs / Params 要落库。
// 上游还没好时原样返回，调用方下轮再来。
func settleLastFrameItem(userId int, it *model.GenerationBatchItem, upstream func(nodeId string) (*model.Asset, bool)) (fail string, changed bool) {
	return settleLastFrameWith(userId, it, lastFrameExtractor, upstream)
}

func settleLastFrameWith(userId int, it *model.GenerationBatchItem, extract func(int, *model.Asset) (*model.Asset, error), upstream func(nodeId string) (*model.Asset, bool)) (fail string, changed bool) {
	inputs, deps, sourceErr := batchSources(it)
	if sourceErr != nil {
		return sourceErr.Error(), false
	}
	if inputs == nil {
		inputs = []BatchInput{}
	}
	params := it.Params
	inputsChanged := false
	for i := range deps {
		d := &deps[i]
		if d.From != model.BatchDependFromLastFrame {
			continue
		}
		// 已经记下的 id 必须是图片。视频或类型写错的素材留在这里，下一轮会跳过抽帧，提交时仍报「需要 image」。
		if d.AssetId > 0 {
			asset, err := batchOwnedAsset(userId, 0, d.AssetId)
			if err != nil || AssetFrameKind(asset) == model.AssetTypeImage {
				continue
			}
		}
		video, ready := upstream(d.NodeId)
		if !ready {
			continue
		}
		if video == nil {
			return "上一段还没有成片，接不上画面", changed
		}
		if AssetFrameKind(video) != model.AssetTypeVideo {
			return "上一段不是视频，接不上画面", changed
		}
		firstFrame, referenceVideo, known := videoRoleReader(it.Model)
		if known && !firstFrame {
			return fmt.Sprintf("模型 %s 不收首帧，接不上一段的画面", it.Model), changed
		}
		frame, err := extract(userId, video)
		if err == errFramePending {
			continue
		}
		if err != nil {
			return err.Error(), changed
		}
		if frame == nil || frame.Id <= 0 {
			return "取末帧失败", changed
		}
		d.AssetId = frame.Id
		if strings.TrimSpace(d.Role) == "" {
			d.Role = "first_frame"
		}
		changed = true
		// 只收首帧、不收参考视频，或首帧和参考素材互斥：参考素材留着必被网关拒。
		droppedVideo := false
		if known && !referenceVideo {
			next, dropped := withoutReferenceVideo(inputs)
			if dropped {
				inputs = next
				droppedVideo = true
				inputsChanged = true
			}
		}
		if excludes, exKnown := firstFrameExcludesReader(it.Model); exKnown && len(excludes) > 0 {
			next, dropped := withoutGatewayRoles(inputs, excludes)
			if dropped {
				inputs = next
				inputsChanged = true
				if !inputsHaveGatewayRole(inputs, "reference_video") {
					droppedVideo = true
				}
			}
		}
		if droppedVideo {
			params = withFl2vMode(params)
			inputsChanged = true
		}
	}
	if !changed {
		return "", false
	}
	raw, err := json.Marshal(deps)
	if err != nil {
		return "保存末帧依赖失败", false
	}
	it.Depends = string(raw)
	if inputsChanged {
		inRaw, err := json.Marshal(inputs)
		if err != nil {
			return "保存末帧依赖失败", false
		}
		it.Inputs = string(inRaw)
		it.Params = params
	}
	return "", true
}

// coerceVideoFrameInputs 提交前把首帧 / 尾帧里的视频换成末帧图。
// 批次编排和直接创建任务都走这里，避免网关收到视频后报「需要 image 素材」。
func coerceVideoFrameInputs(userId, teamId int, inputsJSON string) (string, error) {
	if inputsJSON == "" || inputsJSON == "[]" || inputsJSON == "null" {
		return inputsJSON, nil
	}
	var inputs []BatchInput
	if err := json.Unmarshal([]byte(inputsJSON), &inputs); err != nil || len(inputs) == 0 {
		return inputsJSON, nil
	}
	fixed, err := imageRolesUseFrames(userId, teamId, inputs)
	if err != nil {
		return "", err
	}
	changed := len(fixed) != len(inputs)
	if !changed {
		for i := range fixed {
			if fixed[i].AssetId != inputs[i].AssetId || fixed[i].Role != inputs[i].Role {
				changed = true
				break
			}
		}
	}
	if !changed {
		return inputsJSON, nil
	}
	raw, err := json.Marshal(fixed)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// imageRolesUseFrames 首帧 / 尾帧必须是图片。上游视频被当成首帧时，先抽末帧再提交。
func imageRolesUseFrames(userId, teamId int, inputs []BatchInput) ([]BatchInput, error) {
	if len(inputs) == 0 {
		return inputs, nil
	}
	out := append([]BatchInput(nil), inputs...)
	for i := range out {
		role := out[i].Role
		if role != "first_frame" && role != "last_frame" {
			continue
		}
		asset, err := batchOwnedAsset(userId, teamId, out[i].AssetId)
		if err != nil {
			return nil, fmt.Errorf("首帧素材 %d 不存在", out[i].AssetId)
		}
		kind := AssetFrameKind(asset)
		if kind == model.AssetTypeImage {
			continue
		}
		if kind != model.AssetTypeVideo {
			return nil, fmt.Errorf("素材 %d 类型不符：角色 %s 需要 image 素材", asset.Id, role)
		}
		frame, err := lastFrameExtractor(userId, asset)
		if err != nil {
			return nil, err
		}
		if frame == nil || frame.Id <= 0 {
			return nil, fmt.Errorf("取末帧失败")
		}
		out[i].AssetId = frame.Id
	}
	return out, nil
}

// AssetFrameKind 首帧 / 尾帧眼里这份素材算图片还是视频。
// 类型字段不准时再看 MIME 和地址：末帧图有时没写成 image，视频有时写成 other，只认 type 会把已经抽好的图拒掉。
func AssetFrameKind(asset *model.Asset) string {
	if asset == nil {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(asset.Type)) {
	case model.AssetTypeImage:
		return model.AssetTypeImage
	case model.AssetTypeVideo:
		return model.AssetTypeVideo
	case model.AssetTypeAudio:
		return model.AssetTypeAudio
	}
	mime := strings.ToLower(strings.TrimSpace(asset.Mime))
	switch {
	case strings.HasPrefix(mime, "image/"):
		return model.AssetTypeImage
	case strings.HasPrefix(mime, "video/"):
		return model.AssetTypeVideo
	case strings.HasPrefix(mime, "audio/"):
		return model.AssetTypeAudio
	}
	return frameKindFromURL(asset.Url)
}

func frameKindFromURL(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if strings.Contains(raw, "x-oss-process=video/snapshot") || strings.Contains(raw, "vframe/jpg") {
		return model.AssetTypeImage
	}
	path := raw
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	switch {
	case hasFrameExt(path, ".jpg", ".jpeg", ".png", ".webp", ".gif", ".bmp"):
		return model.AssetTypeImage
	case hasFrameExt(path, ".mp4", ".mov", ".webm", ".m4v", ".mkv"):
		return model.AssetTypeVideo
	case hasFrameExt(path, ".mp3", ".wav", ".m4a", ".aac", ".ogg", ".flac"):
		return model.AssetTypeAudio
	default:
		return ""
	}
}

func hasFrameExt(path string, exts ...string) bool {
	for _, ext := range exts {
		if strings.HasSuffix(path, ext) {
			return true
		}
	}
	return false
}

// stickSettledFrame 抽帧把首帧从视频 id 换成图片 id 之后，写回依赖。
// 不写的话接口仍报旧的视频 id，画布首帧槽也填不上这张图。
func stickSettledFrame(it *model.GenerationBatchItem, inputs []BatchInput) {
	if it == nil {
		return
	}
	deps := it.ParseDepends()
	changed := false
	for i := range deps {
		d := &deps[i]
		if d.From != model.BatchDependFromLastFrame || d.AssetId <= 0 {
			continue
		}
		role := d.Role
		if role == "" {
			role = "first_frame"
		}
		if inputsHaveAsset(inputs, d.AssetId, role) {
			continue
		}
		next := firstInputAsset(inputs, role)
		if next <= 0 || next == d.AssetId {
			continue
		}
		d.AssetId = next
		if strings.TrimSpace(d.Role) == "" {
			d.Role = "first_frame"
		}
		changed = true
	}
	if !changed {
		return
	}
	raw, err := json.Marshal(deps)
	if err != nil {
		return
	}
	prev := it.Depends
	it.Depends = string(raw)
	if !model.UpdateBatchItem(it.Id, []string{model.BatchItemWaiting}, map[string]any{"depends": it.Depends}) {
		it.Depends = prev
	}
}

func inputsHaveAsset(inputs []BatchInput, assetId int, role string) bool {
	for _, in := range inputs {
		if in.AssetId == assetId && in.Role == role {
			return true
		}
	}
	return false
}

func firstInputAsset(inputs []BatchInput, role string) int {
	for _, in := range inputs {
		if in.Role == role && in.AssetId > 0 {
			return in.AssetId
		}
	}
	return 0
}

func withoutReferenceVideo(inputs []BatchInput) ([]BatchInput, bool) {
	return withoutGatewayRoles(inputs, []string{"reference_video"})
}

// gatewayMediaRole 画布上的素材角色换成网关 role。和 providers.VideoRoleType 同一口径。
func gatewayMediaRole(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "image", "first_frame":
		return "first_frame"
	case "last_frame":
		return "last_frame"
	case "reference", "reference_image", "character", "scene", "style", "subject":
		return "reference_image"
	case "reference_video":
		return "reference_video"
	case "reference_audio", "voice":
		return "reference_audio"
	case "reference_file", "file":
		return "reference_file"
	case "reference_link", "link":
		return "reference_link"
	default:
		return strings.ToLower(strings.TrimSpace(role))
	}
}

func withoutGatewayRoles(inputs []BatchInput, roles []string) ([]BatchInput, bool) {
	ban := map[string]bool{}
	for _, role := range roles {
		role = strings.ToLower(strings.TrimSpace(role))
		if role != "" {
			ban[role] = true
		}
	}
	out := make([]BatchInput, 0, len(inputs))
	dropped := false
	for _, in := range inputs {
		if ban[gatewayMediaRole(in.Role)] {
			dropped = true
			continue
		}
		out = append(out, in)
	}
	return out, dropped
}

func inputsHaveGatewayRole(inputs []BatchInput, role string) bool {
	role = strings.ToLower(strings.TrimSpace(role))
	for _, in := range inputs {
		if gatewayMediaRole(in.Role) == role {
			return true
		}
	}
	return false
}

func withFl2vMode(params string) string {
	m := map[string]any{}
	if params != "" && params != "null" {
		if json.Unmarshal([]byte(params), &m) != nil {
			return params
		}
	}
	if m["mode"] == "fl2v" {
		return params
	}
	m["mode"] = "fl2v"
	raw, err := json.Marshal(m)
	if err != nil {
		return params
	}
	return string(raw)
}
