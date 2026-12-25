package model

import (
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"easytv-api/common"

	"gorm.io/gorm"
)

// ===== 会员计划 / 积分包 / 模型定价 / 促销配置（API.md 6.1）=====

// MembershipPlan 会员计划（运营维护）。
type MembershipPlan struct {
	Id            int     `json:"id" gorm:"comment:计划ID"`
	Code          string  `json:"code" gorm:"type:varchar(20);uniqueIndex;comment:starter/creator/pro/flagship"`
	Name          string  `json:"name" gorm:"type:varchar(50);comment:名称"`
	Featured      bool    `json:"featured" gorm:"default:false;comment:推荐"`
	MonthlyOrigin float64 `json:"monthly_origin" gorm:"type:decimal(10,2);default:0;comment:月付原价"`
	MonthlyPrice  float64 `json:"monthly_price" gorm:"type:decimal(10,2);default:0;comment:月付现价"`
	MonthlyPoints int     `json:"monthly_points" gorm:"default:0;comment:每月积分（单席）"`
	AddOnPoints   int     `json:"add_on_points" gorm:"default:0;comment:加购积分（单席）"`
	AddOnPrice    float64 `json:"add_on_price" gorm:"type:decimal(10,2);default:0;comment:加购价格（单席）"`
	Concurrent    int     `json:"concurrent" gorm:"default:1;comment:并发路数"`
	StorageGb     int     `json:"storage_gb" gorm:"default:0;comment:云存储 GB"`
	SortOrder     int     `json:"sort_order" gorm:"default:0;index"`
	Status        int     `json:"status" gorm:"index;default:1;comment:1 上架 2 下架"`
	CreatedAt     int64   `json:"created_at" gorm:"bigint"`
	UpdatedAt     int64   `json:"updated_at" gorm:"bigint"`
}

func (MembershipPlan) TableName() string { return "membership_plan" }

// PointPack 积分包（运营维护）。
type PointPack struct {
	Id          int     `json:"id" gorm:"comment:积分包ID"`
	Code        string  `json:"code" gorm:"type:varchar(20);uniqueIndex;comment:p30/p90/p365/p730"`
	Points      int     `json:"points" gorm:"default:0"`
	ValidDays   int     `json:"valid_days" gorm:"default:30;comment:有效天数"`
	Origin      float64 `json:"origin" gorm:"type:decimal(10,2);default:0;comment:原价"`
	MemberPrice float64 `json:"member_price" gorm:"type:decimal(10,2);default:0;comment:会员价"`
	Featured    bool    `json:"featured" gorm:"default:false"`
	SortOrder   int     `json:"sort_order" gorm:"default:0;index"`
	Status      int     `json:"status" gorm:"index;default:1;comment:1 上架 2 下架"`
	CreatedAt   int64   `json:"created_at" gorm:"bigint"`
	UpdatedAt   int64   `json:"updated_at" gorm:"bigint"`
}

func (PointPack) TableName() string { return "point_pack" }

// ModelPrice 模型积分定价。
type ModelPrice struct {
	TokenRates          map[string]any `json:"token_rates,omitempty" gorm:"-"`
	FreeEnabled         bool           `json:"free_enabled" gorm:"not null;default:false;comment:开启每日免费额度"`
	DailyFreeQuota      int            `json:"daily_free_quota" gorm:"not null;default:0;comment:每用户每日免费用量"`
	Id                  int            `json:"id" gorm:"comment:定价ID"`
	Model               string         `json:"model" gorm:"type:varchar(100);uniqueIndex;comment:模型标识"`
	Type                string         `json:"type" gorm:"type:varchar(20);index;comment:text/image/video/audio"`
	Label               string         `json:"label" gorm:"type:varchar(100);default:'';comment:展示名"`
	Unit                string         `json:"unit" gorm:"type:varchar(20);default:'call';comment:second/image/call"`
	PointsPerUnit       int            `json:"points_per_unit" gorm:"default:0;comment:标准价"`
	TokenPricing        string         `json:"token_pricing,omitempty" gorm:"type:text"`
	AutoPrice           *bool          `json:"auto_price" gorm:"comment:标准价跟随网关，NULL 表示旧价待比对"`
	AutoParams          bool           `json:"auto_params" gorm:"not null;default:false;comment:自动同步网关模型参数"`
	MemberPointsPerUnit int            `json:"member_points_per_unit" gorm:"default:0;comment:会员价，0 同标准价"`
	PromoPointsPerUnit  int            `json:"promo_points_per_unit" gorm:"default:0;comment:促销价（T18），0 无促销；有效期内取 min(标准价/会员价, 促销价)"`
	PromoLabel          string         `json:"promo_label" gorm:"type:varchar(20);default:'';comment:促销标签，如「首发 5 折」"`
	PromoStartsAt       int64          `json:"promo_starts_at" gorm:"bigint;default:0;comment:促销开始（Unix 秒），0 立即"`
	PromoEndsAt         int64          `json:"promo_ends_at" gorm:"bigint;default:0;comment:促销结束（Unix 秒），0 不限"`
	// Durations 该模型支持的时长（秒，逗号分隔，如 "4,8,12"）；空表示不限。
	// 各家模型允许的秒数不一样，网关只会在提交时回 400 unsupported duration，
	// 所以这里声明一次，前端限制选项、后端提交前拦下，避免白跑一趟。
	Durations string `json:"durations" gorm:"type:varchar(2400);default:'';comment:支持的时长秒数，逗号分隔，空=不限"`
	// Resolutions 该模型支持的分辨率（逗号分隔，如 "512P,768P,1080P"）；空表示不限。
	// 和 Durations 同一个问题：创作台给的 480P/720P/1080P 三档不是每个模型都收。
	Resolutions string `json:"resolutions" gorm:"type:varchar(120);default:'';comment:支持的分辨率，逗号分隔，空=不限"`
	// FrameMatch 图生视频时首帧图必须与输出尺寸完全一致（sora 系）。
	// 置 1 后服务端会在提交前把首帧裁成输出尺寸，否则网关回
	// 400「Inpaint image must match the requested width and height」。
	FrameMatch int `json:"frame_match" gorm:"default:0;comment:1=首帧需与输出同尺寸"`
	// ImageInput 图片模型怎么接收参考图 / 原图：none 不支持；edits 走 /v1/images/edits 表单上传（gpt-image 系）；
	// url 在 /v1/images/generations 里带 image 地址（seedream / qwen-image / gemini image 等）。空串按模型名推断，见 EffectiveImageInput。
	ImageInput string `json:"image_input" gorm:"type:varchar(10);default:'';comment:参考图输入方式 none/edits/url，空=按模型名推断"`
	// Abilities 模型能干的媒体后处理能力（API.md 23），逗号分隔，如 "upscale,remove_subtitle"。
	// 媒体工具条按能力挑模型：打了标签的模型对应按钮即从「暂未接入」变可用，不用发版。
	// 空串按模型名推断，见 EffectiveAbilities / InferAbilities。
	Abilities string `json:"abilities" gorm:"type:varchar(255);default:'';comment:媒体能力标签，逗号分隔，空=按模型名推断"`
	// PriceFactors 分辨率、参考视频相对基准档的倍率（JSON）。points_per_unit 是基准档单价
	// （导入时取 720P，没有 720P 则取最低档），别的档按这里的倍率乘。空串表示不区分。
	PriceFactors string `json:"-" gorm:"type:text;comment:分辨率与参考视频倍率，相对基准档"`
	Status       int    `json:"status" gorm:"index;default:1;comment:1 生效 2 停用"`
	CreatedAt    int64  `json:"created_at" gorm:"bigint"`
	UpdatedAt    int64  `json:"updated_at" gorm:"bigint"`

	// 以下为列表接口填充的展示字段（非表字段），见 FillEffective
	PromoActive                  bool              `json:"promo_active" gorm:"-"`
	EffectivePointsPerUnit       int               `json:"effective_points_per_unit" gorm:"-"`
	EffectiveMemberPointsPerUnit int               `json:"effective_member_points_per_unit" gorm:"-"`
	CampaignPromoLabel           string            `json:"campaign_promo_label,omitempty" gorm:"-"`
	Factors                      *PriceFactorTable `json:"price_factors,omitempty" gorm:"-"`
}

func (ModelPrice) TableName() string { return "model_price" }

// 图片模型接收参考图的方式（model_price.image_input）。
const (
	ImageInputNone  = "none"
	ImageInputEdits = "edits"
	ImageInputUrl   = "url"
)

// IsValidImageInput 管理端可写的值（空串表示按模型名推断）。
func IsValidImageInput(v string) bool {
	return v == "" || v == ImageInputNone || v == ImageInputEdits || v == ImageInputUrl
}

// EffectiveImageInput 声明了就用声明的，否则按模型名推断。
func (p *ModelPrice) EffectiveImageInput() string {
	if p.ImageInput != "" {
		return p.ImageInput
	}
	return InferImageInput(p.Model)
}

// InferImageInput 按网关 /pricing 的模型说明推断（2026-09-13）：OpenAI 图像模型走 edits 表单上传，
// 标明「生成与编辑」「参考图」的其他家模型在 generations 里带图片地址；dall-e-3 等纯文生图不支持。
func InferImageInput(modelName string) string {
	m := strings.ToLower(modelName)
	if i := strings.LastIndex(m, "/"); i >= 0 {
		m = m[i+1:]
	}
	switch {
	case strings.HasPrefix(m, "gpt-image"), strings.HasPrefix(m, "chatgpt-image"), m == "dall-e-2":
		return ImageInputEdits
	case strings.HasPrefix(m, "seedream"), strings.HasPrefix(m, "seededit"), strings.HasPrefix(m, "qwen-image"),
		strings.HasPrefix(m, "gemini") && strings.HasSuffix(m, "-image"), strings.HasPrefix(m, "nano-banana"),
		strings.Contains(m, "kontext"):
		return ImageInputUrl
	}
	return ImageInputNone
}

// EffectiveDurationList 兼容万相 3.0 在旧 varchar(60) 截断的时长串。
// 读报价和展示时只修复内存值，后台主动同步且网关确认完整档位时才写回。
func (p *ModelPrice) EffectiveDurationList() string {
	const truncated = "2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24"
	if p.Type == TaskTypeVideo && p.Model == "wan3.0-video" && p.Durations == truncated {
		return truncated + ",25,26,27,28,29,30"
	}
	return p.Durations
}

// AllowedDurations 解析 Durations；空或全非法返回 nil（表示不限）。
func (p *ModelPrice) AllowedDurations() []int {
	durations := p.EffectiveDurationList()
	if strings.TrimSpace(durations) == "" {
		return nil
	}
	out := []int{}
	for _, part := range strings.Split(durations, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err == nil && n > 0 {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// DurationAllowed 时长是否被该模型接受；未声明时一律放过。
func (p *ModelPrice) DurationAllowed(seconds int) bool {
	allowed := p.AllowedDurations()
	if allowed == nil || seconds <= 0 {
		return true
	}
	for _, n := range allowed {
		if n == seconds {
			return true
		}
	}
	return false
}

// NormalizeDurations 清洗管理端传来的时长串：去空白、去非法、去重、升序。
func NormalizeDurations(raw string) string {
	seen := map[int]bool{}
	nums := []int{}
	for _, part := range strings.Split(raw, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || n <= 0 || n > 600 || seen[n] {
			continue
		}
		seen[n] = true
		nums = append(nums, n)
	}
	sort.Ints(nums)
	parts := make([]string, 0, len(nums))
	for _, n := range nums {
		parts = append(parts, strconv.Itoa(n))
	}
	return strings.Join(parts, ",")
}

// AllowedResolutions 解析 Resolutions（统一成大写去空白）；空返回 nil（不限）。
func (p *ModelPrice) AllowedResolutions() []string {
	if strings.TrimSpace(p.Resolutions) == "" {
		return nil
	}
	out := []string{}
	for _, part := range strings.Split(p.Resolutions, ",") {
		v := strings.ToUpper(strings.TrimSpace(part))
		if v != "" {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ResolutionAllowed 分辨率是否被该模型接受；未声明或空值一律放过（大小写不敏感）。
func (p *ModelPrice) ResolutionAllowed(res string) bool {
	allowed := p.AllowedResolutions()
	res = strings.ToUpper(strings.TrimSpace(res))
	if allowed == nil || res == "" {
		return true
	}
	for _, v := range allowed {
		if v == res {
			return true
		}
	}
	return false
}

// NormalizeResolutions 清洗管理端输入：去空白、大写、去重、保序。
func NormalizeResolutions(raw string) string {
	seen := map[string]bool{}
	out := []string{}
	for _, part := range strings.Split(raw, ",") {
		v := strings.ToUpper(strings.TrimSpace(part))
		if v == "" || len(v) > 12 || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return strings.Join(out, ",")
}

// IsPromoActive 促销价是否在有效期内（促销价必须大于 0）。
func (p *ModelPrice) IsPromoActive(now int64) bool {
	if p.PromoPointsPerUnit <= 0 {
		return false
	}
	if p.PromoStartsAt > 0 && now < p.PromoStartsAt {
		return false
	}
	if p.PromoEndsAt > 0 && now >= p.PromoEndsAt {
		return false
	}
	return true
}

// EffectiveUnitPoints 实际结算单价：会员取会员价（0 同标准价）；促销有效期内再取 min(该价, 促销价)；
// 进行中的活动价（campaign.model_promo）再取更低的那档。
func (p *ModelPrice) EffectiveUnitPoints(isMember bool, now int64) int {
	unit := p.PointsPerUnit
	if isMember && p.MemberPointsPerUnit > 0 {
		unit = p.MemberPointsPerUnit
	}
	if p.IsPromoActive(now) && p.PromoPointsPerUnit < unit {
		unit = p.PromoPointsPerUnit
	}
	if _, pts, ok := CampaignPromoFor(p.Model, p.PointsPerUnit, now); ok && pts > 0 && pts < unit {
		unit = pts
	}
	return unit
}

// FillEffective 填充 promo_active / effective_* 展示字段。不改表上的促销四字段，避免管理端把活动价写回模型定价。
func (p *ModelPrice) FillEffective(now int64) {
	p.Durations = p.EffectiveDurationList()
	p.EffectivePointsPerUnit = p.EffectiveUnitPoints(false, now)
	p.EffectiveMemberPointsPerUnit = p.EffectiveUnitPoints(true, now)
	listed := p.PointsPerUnit
	p.PromoActive = listed > 0 && p.EffectivePointsPerUnit > 0 && p.EffectivePointsPerUnit < listed
	p.CampaignPromoLabel = ""
	if offer, pts, ok := CampaignPromoFor(p.Model, listed, now); ok && pts > 0 && pts == p.EffectivePointsPerUnit {
		p.CampaignPromoLabel = offer.Label
	}
	p.Factors = p.ParsePriceFactors()
}

// FillModelPricesEffective 批量填充展示字段。
func FillModelPricesEffective(list []*ModelPrice) {
	now := common.GetTimestamp()
	for _, p := range list {
		p.FillEffective(now)
	}
}

const (
	// Token 单价分项保存。字符和秒以百万单位存整数报价，整单向上取整。
	PriceUnitMillionTokens  = "million_tokens"
	PriceUnitMillionChars   = "million_chars"
	PriceUnitMillionSeconds = "million_seconds"
	PriceUnitSecond         = "second"
	PriceUnitImage          = "image"
	PriceUnitCall           = "call"

	BillingStatusOn  = 1
	BillingStatusOff = 2

	SettingKeyBillingPromo = "BillingPromo"

	// 顶部倒计时促销条：与 setting.GrowthPromoBanner* 同键，BillingPromo 视图里以 banner_* 读写
	SettingKeyPromoBannerEnabled = "GrowthPromoBannerEnabled"
	SettingKeyPromoBannerLink    = "GrowthPromoBannerLink"
	DefaultPromoBannerLink       = "/pricing"
)

// BillingPromo 促销与团队配置（setting 表 BillingPromo，JSON）。
type BillingPromo struct {
	Enabled       bool               `json:"enabled"`
	Title         string             `json:"title"`
	Subtitle      string             `json:"subtitle"`
	EndsAt        int64              `json:"ends_at"`
	CycleRate     map[string]float64 `json:"cycle_rate"`
	CycleOffLabel map[string]string  `json:"cycle_off_label"`
	TeamSeatMin   int                `json:"team_seat_min"`
	TeamSeatMax   int                `json:"team_seat_max"`
	TeamSeatRate  float64            `json:"team_seat_rate"`

	// 顶部倒计时条：不存进 BillingPromo JSON，读写 GrowthPromoBanner* 两个 setting 键
	BannerEnabled bool   `json:"banner_enabled"`
	BannerLink    string `json:"banner_link"`
}

// DefaultBillingPromo 与 easytv-web pricing-plans.ts 一致的默认值。
func DefaultBillingPromo() BillingPromo {
	return BillingPromo{
		Enabled:       true,
		Title:         "年会员最低 6.2 折",
		Subtitle:      "创作会员限时优惠，视频模型会员价结算",
		EndsAt:        0,
		CycleRate:     map[string]float64{"month": 1, "quarter": 0.85, "year": 0.62},
		CycleOffLabel: map[string]string{"quarter": "8.5 折", "year": "6.2 折"},
		TeamSeatMin:   2,
		TeamSeatMax:   10,
		TeamSeatRate:  0.9,
	}
}

// GetBillingPromo 读取促销配置；未配置或解析失败用默认值。
func GetBillingPromo() BillingPromo {
	raw := GetSetting(SettingKeyBillingPromo)
	promo := DefaultBillingPromo()
	if raw == "" {
		return promo
	}
	var parsed BillingPromo
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return promo
	}
	if parsed.CycleRate == nil {
		parsed.CycleRate = promo.CycleRate
	}
	if parsed.CycleOffLabel == nil {
		parsed.CycleOffLabel = promo.CycleOffLabel
	}
	if parsed.TeamSeatMin <= 0 {
		parsed.TeamSeatMin = promo.TeamSeatMin
	}
	if parsed.TeamSeatMax <= 0 {
		parsed.TeamSeatMax = promo.TeamSeatMax
	}
	if parsed.TeamSeatRate <= 0 {
		parsed.TeamSeatRate = promo.TeamSeatRate
	}
	parsed.BannerEnabled, parsed.BannerLink = promoBannerSettings()
	return parsed
}

// promoBannerSettings 顶部促销条开关与链接（与 setting.GetGrowthConfig 同源）。
func promoBannerSettings() (bool, string) {
	enabled := GetSetting(SettingKeyPromoBannerEnabled)
	link := GetSetting(SettingKeyPromoBannerLink)
	if link == "" {
		link = DefaultPromoBannerLink
	}
	return enabled == "true" || enabled == "1", link
}

// SaveBillingPromo 写入促销配置；banner_* 写到 GrowthPromoBanner* 键，不进 JSON。
func SaveBillingPromo(promo BillingPromo) error {
	bannerEnabled, bannerLink := promo.BannerEnabled, promo.BannerLink
	promo.BannerEnabled, promo.BannerLink = false, ""
	raw, err := json.Marshal(promo)
	if err != nil {
		return err
	}
	if err := UpdateSetting(SettingKeyBillingPromo, string(raw)); err != nil {
		return err
	}
	val := "false"
	if bannerEnabled {
		val = "true"
	}
	if err := UpdateSetting(SettingKeyPromoBannerEnabled, val); err != nil {
		return err
	}
	if bannerLink == "" {
		bannerLink = DefaultPromoBannerLink
	}
	return UpdateSetting(SettingKeyPromoBannerLink, bannerLink)
}

// EffectiveCycleRate 促销过期后周期系数按 1 计。
func (p BillingPromo) EffectiveCycleRate(cycle string) float64 {
	if !p.Enabled || (p.EndsAt > 0 && p.EndsAt <= common.GetTimestamp()) {
		return 1
	}
	if r, ok := p.CycleRate[cycle]; ok && r > 0 {
		return r
	}
	return 1
}

// ----- 会员计划 -----

func (p *MembershipPlan) Insert() error {
	now := common.GetTimestamp()
	p.CreatedAt, p.UpdatedAt = now, now
	if p.Status == 0 {
		p.Status = BillingStatusOn
	}
	return DB.Create(p).Error
}

func GetMembershipPlanById(id int) (*MembershipPlan, error) {
	p := &MembershipPlan{}
	if err := DB.Where("id = ?", id).First(p).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return p, nil
}

func GetMembershipPlanByCode(code string) (*MembershipPlan, error) {
	p := &MembershipPlan{}
	if err := DB.Where("code = ?", code).First(p).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return p, nil
}

// GetMembershipPlans onlyOn=true 仅上架。
func GetMembershipPlans(onlyOn bool) (list []*MembershipPlan, err error) {
	query := DB.Model(&MembershipPlan{})
	if onlyOn {
		query = query.Where("status = ?", BillingStatusOn)
	}
	err = query.Order("sort_order asc, id asc").Find(&list).Error
	return list, err
}

func UpdateMembershipPlanFields(id int, fields map[string]any) error {
	fields["updated_at"] = common.GetTimestamp()
	return updateOne(DB.Model(&MembershipPlan{}).Where("id = ?", id), fields)
}

func DeleteMembershipPlan(id int) error {
	return deleteOne(DB.Where("id = ?", id), &MembershipPlan{})
}

// ----- 积分包 -----

func (p *PointPack) Insert() error {
	now := common.GetTimestamp()
	p.CreatedAt, p.UpdatedAt = now, now
	if p.Status == 0 {
		p.Status = BillingStatusOn
	}
	return DB.Create(p).Error
}

func GetPointPackById(id int) (*PointPack, error) {
	p := &PointPack{}
	if err := DB.Where("id = ?", id).First(p).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return p, nil
}

func GetPointPackByCode(code string) (*PointPack, error) {
	p := &PointPack{}
	if err := DB.Where("code = ?", code).First(p).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return p, nil
}

func GetPointPacks(onlyOn bool) (list []*PointPack, err error) {
	query := DB.Model(&PointPack{})
	if onlyOn {
		query = query.Where("status = ?", BillingStatusOn)
	}
	err = query.Order("sort_order asc, id asc").Find(&list).Error
	return list, err
}

func UpdatePointPackFields(id int, fields map[string]any) error {
	fields["updated_at"] = common.GetTimestamp()
	return updateOne(DB.Model(&PointPack{}).Where("id = ?", id), fields)
}

func DeletePointPack(id int) error {
	return deleteOne(DB.Where("id = ?", id), &PointPack{})
}

// ----- 模型定价 -----

func (p *ModelPrice) Insert() error {
	now := common.GetTimestamp()
	p.CreatedAt, p.UpdatedAt = now, now
	if p.Status == 0 {
		p.Status = BillingStatusOn
	}
	if p.Unit == "" {
		p.Unit = PriceUnitCall
	}
	return DB.Create(p).Error
}

// GetModelPrice 生效中的定价；未定价返回 ErrNotFound。
func GetModelPrice(modelName string) (*ModelPrice, error) {
	p := &ModelPrice{}
	if err := DB.Where("model = ? AND status = ?", modelName, BillingStatusOn).First(p).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return p, nil
}

func GetModelPrices(onlyOn bool) (list []*ModelPrice, err error) {
	query := DB.Model(&ModelPrice{})
	if onlyOn {
		query = query.Where("status = ?", BillingStatusOn)
	}
	err = query.Order("type asc, id asc").Find(&list).Error
	return list, err
}

// modelPriceSortFields 管理端可分页排序字段白名单（防注入）。
var modelPriceSortFields = map[string]string{
	"model":                 "model",
	"type":                  "type",
	"unit":                  "unit",
	"points_per_unit":       "points_per_unit",       // 标准价
	"promo_points_per_unit": "promo_points_per_unit", // 促销价
	"promo_ends_at":         "promo_ends_at",         // 促销结束
}

// GetModelPricesPage 管理端分页查询模型定价。
// sortBy/sortOrder 命中白名单时按该列排序（id 兜底保证分页稳定），否则默认 type asc, id asc。
func GetModelPricesPage(pageInfo *common.PageInfo, sortBy, sortOrder string) (list []*ModelPrice, total int64, err error) {
	query := DB.Model(&ModelPrice{})
	if err = query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	order, ok := modelPriceSortFields[sortBy]
	if !ok {
		order = "type"
		sortOrder = "asc"
	}
	if sortOrder != "asc" && sortOrder != "desc" {
		sortOrder = "asc"
	}
	err = query.Order(order + " " + sortOrder + ", id asc").
		Limit(pageInfo.GetPageSize()).
		Offset(pageInfo.GetStartIdx()).
		Find(&list).Error
	return list, total, err
}

// GetModelPriceById 管理端单条（任意状态）。
func GetModelPriceById(id int) (*ModelPrice, error) {
	p := &ModelPrice{}
	if err := DB.Where("id = ?", id).First(p).Error; err != nil {
		return nil, wrapNotFound(err)
	}
	return p, nil
}

func UpdateModelPriceFields(id int, fields map[string]any) error {
	fields["updated_at"] = common.GetTimestamp()
	return updateOne(DB.Model(&ModelPrice{}).Where("id = ?", id), fields)
}

// UpdateGatewayPriceFields 拉取期间运营或其他实例可能改过定价，写回时核对原值。
func UpdateGatewayPriceFields(previous *ModelPrice, fields map[string]any) error {
	fields["updated_at"] = common.GetTimestamp()
	query := DB.Model(&ModelPrice{}).Where(map[string]any{
		"id": previous.Id, "model": previous.Model, "type": previous.Type, "unit": previous.Unit,
		"points_per_unit": previous.PointsPerUnit, "auto_price": previous.AutoPrice,
	}).Where("COALESCE(price_factors, '') = ?", previous.PriceFactors)
	if _, metered := fields["token_pricing"]; metered {
		query = query.Where("COALESCE(token_pricing, '') = ? AND member_points_per_unit = ? AND promo_points_per_unit = ?", previous.TokenPricing, previous.MemberPointsPerUnit, previous.PromoPointsPerUnit)
	} else if previous.Type == TaskTypeAudio {
		query = query.Where("member_points_per_unit = ? AND promo_points_per_unit = ?", previous.MemberPointsPerUnit, previous.PromoPointsPerUnit)
	}
	if previous.Type == TaskTypeVideo {
		query = query.Where("COALESCE(resolutions, '') = ?", previous.Resolutions)
	}
	// 免费开关和每日额度只允许管理端直接修改。
	return updateOne(query.Omit("FreeEnabled", "DailyFreeQuota"), fields)
}

// UpdateGatewayParams 只写回发起查询时看到的那一版参数，避免旧响应覆盖手改、关停或新倍率。
func UpdateGatewayParams(p *ModelPrice, fields map[string]any) error {
	query := DB.Model(&ModelPrice{}).
		Where("id = ? AND model = ? AND type = ? AND auto_params = ?", p.Id, p.Model, p.Type, p.AutoParams).
		Where("COALESCE(durations, '') = ? AND COALESCE(resolutions, '') = ?", p.Durations, p.Resolutions).
		Where("COALESCE(abilities, '') = ? AND COALESCE(price_factors, '') = ?", p.Abilities, p.PriceFactors)
	fields["updated_at"] = common.GetTimestamp()
	// 免费开关和每日额度只允许管理端直接修改。
	return updateOne(query.Omit("FreeEnabled", "DailyFreeQuota"), fields)
}

func DeleteModelPrice(id int) error {
	return deleteOne(DB.Where("id = ?", id), &ModelPrice{})
}

// PrettyModelName 把模型标识转成可读展示名：qwen-image-2.0-pro → Qwen Image 2.0 Pro。
// 与 Web 端 prettyModelSlug 同口径：取最后一个 / 或 : 后的段，-/_ 变空格，每个词首字母大写。
func PrettyModelName(modelName string) string {
	name := strings.Trim(strings.TrimSpace(modelName), "/:")
	if name == "" {
		return ""
	}
	if i := strings.LastIndexAny(name, "/:"); i >= 0 {
		name = name[i+1:]
	}
	if name == "" {
		return ""
	}
	name = strings.NewReplacer("-", " ", "_", " ").Replace(name)
	parts := strings.Fields(name)
	for i, part := range parts {
		runes := []rune(part)
		if len(runes) > 0 {
			runes[0] = unicode.ToUpper(runes[0])
			parts[i] = string(runes)
		}
	}
	return strings.Join(parts, " ")
}

// AutoFillModelPriceLabels 只给还没配展示名的模型补上由模型标识生成的可读名称，
// 已有展示名（运营手填或上次自动生成）一律不动。返回补全条数。
func AutoFillModelPriceLabels() (int64, error) {
	var list []*ModelPrice
	if err := DB.Where("TRIM(label) = ? OR label IS NULL", "").Find(&list).Error; err != nil {
		return 0, err
	}
	var filled int64
	for _, p := range list {
		name := PrettyModelName(p.Model)
		if name == "" {
			continue
		}
		if err := UpdateModelPriceFields(p.Id, map[string]any{"label": name}); err != nil {
			return filled, err
		}
		filled++
	}
	return filled, nil
}

// AutoPriceSummary 统计尚未开启跟随的所有定价行，包括停用模型。零积分可能与手动价重叠。
type AutoPriceSummary struct {
	Total  int64 `json:"total"`
	Manual int64 `json:"manual"`
	Free   int64 `json:"free"`
}

func modelsWithoutAutoPrice() *gorm.DB {
	return DB.Model(&ModelPrice{}).Where("auto_price IS NULL OR auto_price = ?", false)
}

func GetAutoPriceSummary() (AutoPriceSummary, error) {
	var summary AutoPriceSummary
	err := modelsWithoutAutoPrice().
		Select("COUNT(*) AS total, COUNT(auto_price) AS manual, COUNT(CASE WHEN points_per_unit = 0 THEN 1 END) AS free").
		Scan(&summary).Error
	return summary, err
}

// EnableAllAutoPrices 只开启跟随，下一轮定时同步统一校验报价并更新标准价。
func EnableAllAutoPrices() (int64, error) {
	res := modelsWithoutAutoPrice().Updates(map[string]any{
		"auto_price": true,
		"updated_at": common.GetTimestamp(),
	})
	return res.RowsAffected, res.Error
}

func AutoParamModels() (list []*ModelPrice, err error) {
	err = DB.Where("auto_params = ?", true).Order("id").Find(&list).Error
	return list, err
}

func CountModelsWithoutAutoParams() (int64, error) {
	var count int64
	err := DB.Model(&ModelPrice{}).Where("auto_params = ?", false).Count(&count).Error
	return count, err
}

func EnableAllAutoParams() (int64, error) {
	res := DB.Model(&ModelPrice{}).Where("auto_params = ?", false).Updates(map[string]any{
		"auto_params": true,
		"updated_at":  common.GetTimestamp(),
	})
	return res.RowsAffected, res.Error
}

// ClearModelPriceLabels 清空全部展示名（model_price.label）。
// 早期从网关导入时把 description 写进了展示名，Web 端会把长英文介绍当成模型名；
// 运营确认后一次性清空，再按自定义短名重新填写。不动价格、状态与能力配置。
func ClearModelPriceLabels() (int64, error) {
	res := DB.Model(&ModelPrice{}).Where("label <> ''").Updates(map[string]any{
		"label":      "",
		"updated_at": common.GetTimestamp(),
	})
	return res.RowsAffected, res.Error
}

// ----- 通用小工具 -----

func updateOne(query *gorm.DB, fields map[string]any) error {
	result := query.Updates(fields)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func deleteOne(query *gorm.DB, target any) error {
	result := query.Delete(target)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}
