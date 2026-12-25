package providers

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/service"
	"easytv-api/setting"
)

// ===== 从网关模型详情同步能力字段（API.md 28.3）=====
//
// 网关 /pricing/detail 提供的时长和分辨率覆盖已有配置，缺失的字段保持原样。

// 时长按 min~max 范围给出时最多同步多少档；更宽的连续范围在运行时解析。
const gatewaySyncMaxDurationTiers = 16

// GatewaySyncFields 从网关参数表翻译出的字段；nil / 空表示网关没给。
type GatewaySyncFields struct {
	TextInputs   []string
	TextDeclared bool
	AudioParams  []string
	SpeechOnly   bool
	Transcribe   bool
	Durations    []int
	Resolutions  []string
	// Abilities 能推断出的能力位：有 generate_audio → native_audio、能收参考视频 → video_reference
	Abilities []string
	// AspectRatios 目前 model_price 没有对应列，只在 changes 里回显给运营看
	AspectRatios []string
	// VideoReference 网关这条通道能不能收 reference_video，取自 input_references 的 role 枚举
	VideoReference bool
	// VideoReferenceKnown 网关给了输入素材表、能对参考视频下结论；false 时调用方回退到按名推断
	VideoReferenceKnown bool
}

type gatewayMediaRule = service.VideoMediaRule

type gatewayParamProperty struct {
	Description      string                          `json:"description"`
	Type             string                          `json:"type"`
	Enum             []json.RawMessage               `json:"enum"`
	Min              json.RawMessage                 `json:"min"`
	Max              json.RawMessage                 `json:"max"`
	Default          json.RawMessage                 `json:"default"`
	Items            *gatewayParamProperty           `json:"items"`
	Properties       map[string]gatewayParamProperty `json:"properties"`
	MediaConstraints map[string]gatewayMediaRule     `json:"media_constraints"`
}

type gatewayParamCategory struct {
	Output     []string                        `json:"output"`
	Input      []string                        `json:"input"`
	Properties map[string]gatewayParamProperty `json:"properties"`
}

func rawNumber(raw json.RawMessage) (float64, bool) {
	s := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if s == "" || s == "null" {
		return 0, false
	}
	n, err := strconv.ParseFloat(s, 64)
	return n, err == nil
}

func rawString(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	return strings.Trim(strings.TrimSpace(string(raw)), `"`)
}

// DeclaredParamKeys 网关参数表里声明的全部字段名（各分类合并，小写）。没有结构化参数时 known=false。
func DeclaredParamKeys(params json.RawMessage) (keys map[string]bool, known bool) {
	if len(params) == 0 || !json.Valid(params) {
		return nil, false
	}
	var cats map[string]gatewayParamCategory
	if json.Unmarshal(params, &cats) != nil {
		return nil, false
	}
	keys = map[string]bool{}
	for _, cat := range cats {
		for key := range cat.Properties {
			keys[strings.ToLower(strings.TrimSpace(key))] = true
		}
	}
	return keys, len(keys) > 0
}

// ParseGatewayParams 把网关 params 翻译成 model_price 字段。params 为空或没有结构化参数时返回 ok=false。
func ParseGatewayParams(params json.RawMessage) (fields GatewaySyncFields, ok bool) {
	if len(params) == 0 || !json.Valid(params) {
		return fields, false
	}
	var cats map[string]gatewayParamCategory
	if json.Unmarshal(params, &cats) != nil || len(cats) == 0 {
		// 其他分类的属性格式不兼容时，仍可独立读取对话输入声明。
		fields.TextInputs = textInputModalities(params)
		fields.TextDeclared = len(fields.TextInputs) > 0
		return fields, fields.TextDeclared
	}
	// 分类名固定顺序，保证同样的输入得到同样的输出
	names := make([]string, 0, len(cats))
	for name := range cats {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		cat := cats[name]
		if strings.EqualFold(name, "text") {
			// 文本模型常只声明输入和输出类型。沿用对话端点的输入覆盖规则。
			fields.TextInputs = textInputModalities(params)
			fields.TextDeclared = len(fields.TextInputs) > 0 || slices.Contains(cat.Output, "text") || len(cat.Properties) > 0
			ok = ok || fields.TextDeclared
			continue
		}
		if strings.EqualFold(name, "audio") {
			fields.SpeechOnly = slices.Contains(cat.Input, "text") && slices.Contains(cat.Output, "audio") && !slices.Contains(cat.Input, "audio")
			fields.Transcribe = slices.Contains(cat.Input, "audio") && slices.Contains(cat.Output, "text") && !slices.Contains(cat.Output, "audio")
			for k := range cat.Properties {
				fields.AudioParams = append(fields.AudioParams, k)
			}
			sort.Strings(fields.AudioParams)
			ok = ok || fields.SpeechOnly || fields.Transcribe || len(fields.AudioParams) > 0
			continue
		}
		// 输入素材表里的 role 枚举是网关这条通道的真实口径：列了 reference_video 才收参考视频。
		// 上游 input 里写 "video" 不算数——Kling 3.0 Omni 声明了 video 输入，但 role 只有
		// first_frame / last_frame / reference_image，带参考视频必败（Image format is invalid），见 API.md 28.3。
		if ref, known := videoReferenceSupport(cat); known {
			fields.VideoReference = ref
			fields.VideoReferenceKnown = true
			if ref {
				fields.Abilities = appendUnique(fields.Abilities, model.AbilityVideoReference)
				ok = true
			}
		}
		for key, prop := range cat.Properties {
			switch strings.ToLower(key) {
			case "duration":
				if d := durationsFromProperty(prop); len(d) > 0 {
					fields.Durations = d
					ok = true
				}
			case "resolution":
				if r := enumStrings(prop); len(r) > 0 {
					fields.Resolutions = r
					ok = true
				}
			case "aspect_ratio", "ratio":
				if r := enumStrings(prop); len(r) > 0 {
					fields.AspectRatios = r
					ok = true
				}
			case "generate_audio", "audio":
				fields.Abilities = appendUnique(fields.Abilities, model.AbilityNativeAudio)
				ok = true
			}
		}
	}
	return fields, ok
}

func appendUnique(list []string, v string) []string {
	for _, item := range list {
		if item == v {
			return list
		}
	}
	return append(list, v)
}

func enumStrings(prop gatewayParamProperty) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, raw := range prop.Enum {
		v := rawString(raw)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

func init() {
	service.VideoRequestSpecOf = func(name string) *service.VideoRequestSpec {
		if model.DB == nil || !setting.IsGatewayEnabled() || strings.TrimSpace(name) == "" {
			return nil
		}
		detail, err := FetchGatewayModelDetail(name, "")
		if err != nil || detail == nil {
			return nil
		}
		return gatewayVideoSpec(name, detail.Params)
	}
	// 估价要知道没给 size 时实际发出的尺寸
	service.ImageSizeResolver = imageSizeFor
	// 多镜衔接要知道模型收不收首帧。写在这里是因为 service 不能 import providers。
	service.SetVideoRoleReader(func(modelName string) (firstFrame, referenceVideo, known bool) {
		modelName = strings.TrimSpace(modelName)
		if modelName == "" || model.DB == nil || !setting.IsGatewayEnabled() {
			return false, false, false
		}
		detail, err := FetchGatewayModelDetail(modelName, "")
		if err != nil || detail == nil {
			return false, false, false
		}
		return InputRolesFromParams(detail.Params)
	})
	// 万相这类模型首帧和参考视频互斥。衔接时只知道「收不收」不够，还得知道能不能一起交。
	service.SetFirstFrameExcludesReader(func(modelName string) ([]string, bool) {
		modelName = strings.TrimSpace(modelName)
		if modelName == "" || model.DB == nil || !setting.IsGatewayEnabled() {
			return nil, false
		}
		detail, err := FetchGatewayModelDetail(modelName, "")
		if err != nil || detail == nil {
			return nil, false
		}
		return FirstFrameExcludes(detail.Params)
	})
}

var combinedDurationLimit = regexp.MustCompile("(?i)(?:输入视频总时长加输出时长不得超过|total input video duration plus output duration must not exceed)\\s*([0-9]+)")
var describedDurationRange = regexp.MustCompile("(?i)(?:支持|取值|supports?|accepts?)\\s*([0-9]+)\\s*[-–~至]\\s*([0-9]+)")

// H3 Max 旧目录的时长范围与普通 H3 相同，分辨率修正后仍可能保留这个范围。渠道校验见
// EasyAPI relay/channel/task/qiniu.falLimitsForBasePath。新声明和普通 H3 不受影响。
func gatewayVideoSpec(name string, params json.RawMessage) *service.VideoRequestSpec {
	spec := videoRequestSpec(params)
	if spec != nil && strings.EqualFold(name, "minimax-h3-max") && spec.MinDuration == 4 && spec.MaxDuration == 15 {
		spec.MinDuration = 5
		spec.Durations = slices.DeleteFunc(spec.Durations, func(n int) bool { return n < 5 })
	}
	return spec
}

func videoRequestSpec(params json.RawMessage) *service.VideoRequestSpec {
	var cats map[string]gatewayParamCategory
	if json.Unmarshal(params, &cats) != nil {
		return nil
	}
	cat, ok := pickVideoParamCategory(cats)
	if !ok {
		return nil
	}
	props := cat.Properties
	refs := props["input_references"]
	spec := &service.VideoRequestSpec{
		Media:             refs.MediaConstraints,
		Durations:         durationsFromProperty(props["duration"]),
		Resolutions:       enumStrings(props["resolution"]),
		DefaultResolution: rawString(props["resolution"].Default),
		Ratios:            enumStrings(props["aspect_ratio"]),
	}
	if len(spec.Ratios) == 0 {
		spec.Ratios = enumStrings(props["ratio"])
	}
	if len(props["duration"].Enum) == 0 {
		spec.MinDuration, _ = rawNumber(props["duration"].Min)
		spec.MaxDuration, _ = rawNumber(props["duration"].Max)
		if bounds := describedDurationRange.FindStringSubmatch(props["duration"].Description); len(bounds) == 3 && spec.MinDuration == 0 && spec.MaxDuration == 0 {
			spec.MinDuration, _ = strconv.ParseFloat(bounds[1], 64)
			spec.MaxDuration, _ = strconv.ParseFloat(bounds[2], 64)
		}
	}
	if limit := combinedDurationLimit.FindStringSubmatch(props["duration"].Description); len(limit) == 2 {
		spec.CombinedLimit, _ = strconv.ParseFloat(limit[1], 64)
	}
	if refs.Items != nil {
		spec.Roles = enumStrings(refs.Items.Properties["role"])
	}
	if allowed, known := videoReferenceSupport(cat); known && !allowed {
		spec.NoVideo = true
	}
	if _, ok := spec.Media["first_frame"]; !ok && mixedFramesForbidden(refs) {
		if spec.Media == nil {
			spec.Media = map[string]service.VideoMediaRule{}
		}
		spec.Media["first_frame"] = service.VideoMediaRule{Excludes: []string{"reference_image", "reference_video", "reference_audio"}}
	}
	return spec
}

func mixedFramesForbidden(prop gatewayParamProperty) bool {
	return strings.Contains(prop.Description, "cannot be mixed with reference_") || strings.Contains(prop.Description, "不可与 reference_")
}

// FirstFrameExcludes 首帧不能同时提交的角色。known=false 表示参数表没写互斥，调用方不要删素材。
func FirstFrameExcludes(params json.RawMessage) (excludes []string, known bool) {
	if len(params) == 0 || !json.Valid(params) {
		return nil, false
	}
	var cats map[string]gatewayParamCategory
	if json.Unmarshal(params, &cats) != nil || len(cats) == 0 {
		return nil, false
	}
	chosen, ok := pickVideoParamCategory(cats)
	if !ok {
		return nil, false
	}
	prop, hasRefs := chosen.Properties["input_references"]
	if !hasRefs {
		return nil, false
	}
	rule, ok := prop.MediaConstraints["first_frame"]
	if !ok {
		// 部分参数表只在说明里明确禁止首帧和参考素材混用。
		if mixedFramesForbidden(prop) {
			return []string{"reference_image", "reference_video", "reference_audio"}, true
		}
		return nil, false
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(rule.Excludes))
	for _, role := range rule.Excludes {
		role = strings.ToLower(strings.TrimSpace(role))
		if role == "" || role == "first_frame" || seen[role] {
			continue
		}
		seen[role] = true
		out = append(out, role)
	}
	return out, true
}

// SupportsReferenceAudio 只在模型明确支持且不与现有素材冲突时自动带上主体音色。
func SupportsReferenceAudio(modelName string, roles []string) bool {
	if strings.TrimSpace(modelName) == "" || model.DB == nil || !setting.IsGatewayEnabled() {
		return false
	}
	detail, err := FetchGatewayModelDetail(modelName, "")
	return err == nil && detail != nil && acceptsReferenceAudio(detail.Params, roles)
}

func acceptsReferenceAudio(params json.RawMessage, roles []string) bool {
	var cats map[string]gatewayParamCategory
	if json.Unmarshal(params, &cats) != nil {
		return false
	}
	chosen, ok := pickVideoParamCategory(cats)
	if !ok {
		return false
	}
	prop := chosen.Properties["input_references"]
	if prop.Items == nil {
		return false
	}
	choices := enumStrings(prop.Items.Properties["role"])
	target := "reference_audio"
	if len(choices) == 0 {
		choices = enumStrings(prop.Items.Properties["type"])
		target = "audio"
	}
	contains := func(values []string, name string) bool {
		for _, value := range values {
			if strings.EqualFold(strings.TrimSpace(value), name) {
				return true
			}
		}
		return false
	}
	if !contains(choices, target) || len(roles) == 0 {
		return false
	}
	for _, raw := range roles {
		kind, role, ok := VideoRoleType(raw)
		if !ok || kind == "audio" || contains(prop.MediaConstraints[role].Excludes, "reference_audio") ||
			contains(prop.MediaConstraints["reference_audio"].Excludes, role) {
			return false
		}
	}
	return true
}

// InputRolesFromParams 从网关 params 读这个视频模型收不收首帧和参考视频。
// known=false 表示没有素材表，调用方不要猜。优先看 video / text_to_video / image_to_video。
func InputRolesFromParams(params json.RawMessage) (firstFrame, referenceVideo, known bool) {
	if len(params) == 0 || !json.Valid(params) {
		return false, false, false
	}
	var cats map[string]gatewayParamCategory
	if json.Unmarshal(params, &cats) != nil || len(cats) == 0 {
		return false, false, false
	}
	chosen, ok := pickVideoParamCategory(cats)
	if !ok {
		return false, false, false
	}
	prop, hasRefs := chosen.Properties["input_references"]
	if !hasRefs || prop.Items == nil {
		// 只给了时长这类参数、没有素材表：不能据此判断收不收首帧
		return false, false, false
	}
	roles := enumStrings(prop.Items.Properties["role"])
	types := enumStrings(prop.Items.Properties["type"])
	if len(roles) == 0 && len(types) == 0 {
		return false, false, false
	}
	firstFrame = allowsMedia(roles, "first_frame") && allowsMedia(types, "image")
	referenceVideo, _ = videoReferenceSupport(chosen)
	return firstFrame, referenceVideo, true
}

func allowsMedia(list []string, name string) bool {
	return len(list) == 0 || slices.ContainsFunc(list, func(v string) bool { return strings.EqualFold(v, name) })
}

func pickVideoParamCategory(cats map[string]gatewayParamCategory) (gatewayParamCategory, bool) {
	for _, name := range []string{"video", "videos", "video_generation", "text_to_video", "image_to_video"} {
		cat, ok := cats[name]
		if ok && len(cat.Properties) > 0 {
			return cat, true
		}
	}
	names := make([]string, 0, len(cats))
	for name := range cats {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		cat := cats[name]
		if _, ok := cat.Properties["input_references"]; ok {
			return cat, true
		}
	}
	return gatewayParamCategory{}, false
}

// videoReferenceSupport 从输入素材表判断这条通道能不能收参考视频。
// role 枚举（或 type 枚举）里出现 reference_video / video 才算；网关没给输入素材表时 known=false，
// 调用方回退到按模型名推断。
func videoReferenceSupport(cat gatewayParamCategory) (ref bool, known bool) {
	prop, ok := cat.Properties["input_references"]
	if !ok || prop.Items == nil {
		return false, false
	}
	roles := enumStrings(prop.Items.Properties["role"])
	types := enumStrings(prop.Items.Properties["type"])
	if len(roles) == 0 && len(types) == 0 {
		return false, false
	}
	// 通用素材枚举可能包含所有类型，仍要与该模型的输入模态取交集。
	rule := prop.MediaConstraints["reference_video"]
	return allowsMedia(cat.Input, "video") && allowsMedia(roles, "reference_video") && allowsMedia(types, "video") &&
		(rule.MaxCount == nil || *rule.MaxCount > 0), true
}

// durationsFromProperty enum 优先；否则 min~max 整数展开（最多 gatewaySyncMaxDurationTiers 档，再多不展开）。
func durationsFromProperty(prop gatewayParamProperty) []int {
	if len(prop.Enum) > 0 {
		out := []int{}
		seen := map[int]bool{}
		for _, raw := range prop.Enum {
			n, ok := rawNumber(raw)
			if !ok || n <= 0 || n != math.Trunc(n) || seen[int(n)] {
				continue
			}
			seen[int(n)] = true
			out = append(out, int(n))
		}
		sort.Ints(out)
		return out
	}
	lo, okLo := rawNumber(prop.Min)
	hi, okHi := rawNumber(prop.Max)
	if !okLo || !okHi || lo <= 0 || hi < lo {
		return nil
	}
	start, end := int(math.Ceil(lo)), int(math.Floor(hi))
	if end-start+1 > gatewaySyncMaxDurationTiers {
		return nil
	}
	out := make([]int, 0, end-start+1)
	for n := start; n <= end; n++ {
		out = append(out, n)
	}
	return out
}

// GatewaySyncResult 一个模型的同步结果。
type GatewaySyncResult struct {
	Id      int      `json:"id"`
	Model   string   `json:"model"`
	Changes []string `json:"changes"`
	// Notes 只回显、不落库的信息（比例枚举），不算改动
	Notes   []string `json:"notes,omitempty"`
	Skipped string   `json:"skipped,omitempty"`
	Error   string   `json:"error,omitempty"`
}

// 明确的合成或实时端点优先于历史人工标签。仅将能接收音频、输出文本的模型标为转写。
func audioSyncAbilities(p *model.ModelPrice, endpoints []string, fields GatewaySyncFields) (string, bool) {
	speech := fields.SpeechOnly || model.IsSpeechOnly(p.Model)
	asr := fields.Transcribe
	for _, ep := range endpoints {
		switch strings.ToLower(ep) {
		case "audio-speech", "realtime", "tts":
			speech = true
		case "audio-transcription", "audio-transcriptions", "transcription", "audio-asr", "/v1/audio/transcriptions":
			asr = true
		}
	}
	list := p.AllowedAbilities()
	if speech {
		list = slices.DeleteFunc(list, func(a string) bool { return a == model.AbilityTranscribe })
	} else if asr {
		list = appendUnique(list, model.AbilityTranscribe)
	}
	return model.NormalizeAbilities(strings.Join(list, ",")), speech || asr
}

// SyncModelPriceFromGateway 拉网关详情并写回 durations / resolutions / abilities。
func SyncModelPriceFromGateway(p *model.ModelPrice) GatewaySyncResult {
	res := GatewaySyncResult{Id: p.Id, Model: p.Model, Changes: []string{}}
	detail, err := refreshGatewayModelDetail(p.Model)
	if err != nil {
		// 当前目录和可用的公开补充目录都未返回详情时跳过。
		if errors.Is(err, errGatewayNotFound) {
			res.Skipped = "网关没有这个模型的详情"
			return res
		}
		res.Error = "网关详情拉取失败：" + err.Error()
		return res
	}
	if detail == nil {
		res.Error = "网关没有这个模型的详情"
		return res
	}
	fields, ok := ParseGatewayParams(detail.Params)
	if p.Type == model.TaskTypeText {
		// 输入能力来自刚刷新的详情缓存，不把同一模型的音视频参数写入文本定价。
		if !fields.TextDeclared {
			res.Skipped = "网关没有给出结构化参数"
			return res
		}
		res.Skipped = "文本参数已刷新"
		if len(fields.TextInputs) > 0 {
			labels := map[string]string{"text": "文本", "image": "图片", "video": "视频", "audio": "音频"}
			var inputs []string
			for _, kind := range fields.TextInputs {
				inputs = append(inputs, labels[kind])
			}
			res.Notes = append(res.Notes, "支持输入："+strings.Join(inputs, "、"))
		}
		return res
	}
	updates := map[string]any{}
	if p.Type == model.TaskTypeAudio {
		abilities, known := audioSyncAbilities(p, detail.SupportedEndpointTypes, fields)
		ok = ok || known
		if known && abilities != p.Abilities {
			updates["abilities"] = abilities
			res.Changes = append(res.Changes, "能力 "+orEmpty(p.Abilities)+" → "+orEmpty(abilities))
		}
		if len(fields.AudioParams) > 0 {
			res.Notes = append(res.Notes, "音频参数 "+strings.Join(fields.AudioParams, "、"))
		}
		fields.Abilities = nil
		fields.Durations = nil
		fields.Resolutions = nil
	}
	if p.Type == model.TaskTypeVideo {
		if spec := gatewayVideoSpec(p.Model, detail.Params); spec != nil {
			fields.Durations = spec.DurationOptions()
			fields.Resolutions = spec.Resolutions
			ok = ok || len(fields.Durations) > 0 || len(fields.Resolutions) > 0
		}
	}
	if !ok {
		if p.Type == model.TaskTypeImage && hasImageParams(detail.Params) {
			res.Skipped = "图片参数已可用，无需写回定价"
			return res
		}
		res.Skipped = "网关没有给出结构化参数"
		return res
	}
	if len(fields.Durations) > 0 {
		parts := make([]string, 0, len(fields.Durations))
		for _, n := range fields.Durations {
			parts = append(parts, strconv.Itoa(n))
		}
		next := model.NormalizeDurations(strings.Join(parts, ","))
		if next != "" && next != p.Durations {
			updates["durations"] = next
			res.Changes = append(res.Changes, fmt.Sprintf("时长 %s → %s", orEmpty(p.Durations), next))
		}
	}
	if len(fields.Resolutions) > 0 {
		next := model.NormalizeResolutions(strings.Join(fields.Resolutions, ","))
		if p.Type == model.TaskTypeVideo && next != "" {
			tiers := strings.Split(next, ",")
			service.SortVideoResolutions(tiers)
			next = strings.Join(tiers, ",")
		}
		if !ResolutionsPriced(p, next) {
			res.Notes = append(res.Notes, "网关分辨率与计费档冲突，已保留原分辨率")
			res.Skipped = "分辨率未同步"
		} else if next != "" && next != p.Resolutions {
			updates["resolutions"] = next
			res.Changes = append(res.Changes, fmt.Sprintf("分辨率 %s → %s", orEmpty(p.Resolutions), next))
		}
	}
	if len(fields.Abilities) > 0 {
		merged := p.AllowedAbilities()
		added := []string{}
		for _, a := range fields.Abilities {
			if !p.DeclaresAbility(a) {
				merged = append(merged, a)
				added = append(added, a)
			}
		}
		if len(added) > 0 {
			next := model.NormalizeAbilities(strings.Join(merged, ","))
			if next != p.Abilities {
				updates["abilities"] = next
				res.Changes = append(res.Changes, "能力 +"+strings.Join(added, ","))
			}
		}
	}
	if len(fields.AspectRatios) > 0 {
		res.Notes = append(res.Notes, "比例 "+strings.Join(fields.AspectRatios, ","))
	}
	if len(updates) == 0 {
		if res.Skipped == "" {
			res.Skipped = "已是最新"
		}
		return res
	}
	res.Skipped = ""
	if err := model.UpdateGatewayParams(p, updates); err != nil {
		res.Changes = nil
		if errors.Is(err, model.ErrNotFound) {
			res.Skipped = "配置已变更，跳过本次写入"
			return res
		}
		res.Error = "写回失败：" + err.Error()
		return res
	}
	common.SysLog(fmt.Sprintf("model_price %s synced from gateway: %v", p.Model, updates))
	return res
}

func orEmpty(s string) string {
	if strings.TrimSpace(s) == "" {
		return "（空）"
	}
	return s
}

var autoParamsMu sync.Mutex

// RefreshGatewayParams 与手动同步使用同一套解析与校验。慢轮次未结束时跳过下一轮。
func RefreshGatewayParams() {
	if !setting.IsGatewayEnabled() || !autoParamsMu.TryLock() {
		return
	}
	defer autoParamsMu.Unlock()
	list, err := model.AutoParamModels()
	if err != nil {
		common.SysError("读取自动同步参数的模型失败：" + err.Error())
		return
	}
	for _, p := range list {
		if !setting.IsGatewayEnabled() {
			return
		}
		result := SyncModelPriceFromGateway(p)
		if result.Error != "" {
			common.SysError(fmt.Sprintf("自动同步参数失败 %s：%s", p.Model, result.Error))
		}
	}
}

// 手动同步同时检查文本、音频单价。定时参数刷新仍与价格刷新相互独立。
func SyncModelAndQuote(p *model.ModelPrice) GatewaySyncResult {
	return syncModelAndQuote(p, sync.OnceValues(GatewayTokenQuotes))
}

func syncModelAndQuote(p *model.ModelPrice, load func() (map[string]GatewayModel, error)) GatewaySyncResult {
	res := SyncModelPriceFromGateway(p)
	if p.Type != model.TaskTypeText && p.Type != model.TaskTypeAudio {
		return res
	}
	if p.AutoPrice == nil || !*p.AutoPrice {
		res.Notes = append(res.Notes, "已保留手动定价")
		return res
	}
	quotes, err := load()
	q, ok := quotes[p.Model]
	if err != nil || !ok || q.Type != p.Type || q.SuggestPoints <= 0 || q.Warning != "" {
		note := q.Warning
		if note == "" {
			note = "缺少有效网关报价"
		}
		res.Notes = append(res.Notes, note+"，保留原价")
		return res
	}
	if res.Error != "" {
		res.Notes = append(res.Notes, res.Error)
		res.Error = ""
	}
	if res.Skipped != "" {
		res.Notes = append(res.Notes, res.Skipped)
		res.Skipped = ""
	}
	fields := gatewayPriceChanges(p, q)
	if len(fields) == 0 {
		if p.Unit != q.Unit {
			res.Notes = append(res.Notes, "计价单位变更需手动确认，保留原价")
		} else {
			res.Notes = append(res.Notes, "已核对报价")
		}
		return res
	}
	if err := model.UpdateGatewayPriceFields(p, fields); err != nil {
		res.Error = "报价写入失败：" + err.Error()
		return res
	}
	unit := map[string]string{model.PriceUnitMillionTokens: "每百万 Token", model.PriceUnitMillionChars: "每百万字符", model.PriceUnitMillionSeconds: "每百万秒", model.PriceUnitSecond: "每秒", model.PriceUnitCall: "每次"}
	res.Changes = append(res.Changes, "报价已更新（"+unit[q.Unit]+"）")
	return res
}

// SyncAllModelPricesFromGateway 对全部定价行逐个同步。
func SyncAllModelPricesFromGateway() ([]GatewaySyncResult, error) {
	list, err := model.GetModelPrices(false)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, errors.New("还没有任何定价")
	}
	load := sync.OnceValues(GatewayTokenQuotes)
	out := make([]GatewaySyncResult, 0, len(list))
	for _, p := range list {
		out = append(out, syncModelAndQuote(p, load))
	}
	return out, nil
}
