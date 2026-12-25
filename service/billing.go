package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/setting"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ===== 报价 / 下单（API.md 6.1 计价公式）=====

// QuoteRequest 报价与下单共用的商品参数。
type QuoteRequest struct {
	Kind     string `json:"kind"`      // membership / points
	PlanCode string `json:"plan_code"` // 会员单
	PackCode string `json:"pack_code"` // 积分包单
	Edition  string `json:"edition"`   // creator / team
	Cycle    string `json:"cycle"`     // month / quarter / year
	Seats    int    `json:"seats"`
	AddOn    bool   `json:"add_on"`
}

// Quote 报价结果。
type Quote struct {
	Kind        string  `json:"kind"`
	Title       string  `json:"title"`
	Origin      float64 `json:"origin"`
	Price       float64 `json:"price"`
	Points      int     `json:"points"`
	Months      int     `json:"months"`
	Seats       int     `json:"seats"`
	ValidDays   int     `json:"valid_days"`
	AddOnPoints int     `json:"add_on_points"`
	AddOnPrice  float64 `json:"add_on_price"`
	OffLabel    string  `json:"off_label"`
	IsMember    bool    `json:"is_member"`
	// MemberDay 会员日折扣说明；未命中会员日为空
	DiscountLabel string `json:"discount_label"`

	plan *model.MembershipPlan
	pack *model.PointPack
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

func offLabel(price, origin float64) string {
	if origin <= 0 || price >= origin {
		return ""
	}
	off := math.Round(price/origin*100) / 10
	if off == math.Trunc(off) {
		return fmt.Sprintf("限时 %d 折", int(off))
	}
	return fmt.Sprintf("限时 %.1f 折", off)
}

func editionLabel(edition string) string {
	if edition == model.EditionTeam {
		return "团队版会员"
	}
	return "创作会员"
}

func cycleLabel(cycle string) string {
	switch cycle {
	case model.CycleYear:
		return "按年购买"
	case model.CycleQuarter:
		return "按季购买"
	}
	return "按月购买"
}

func validityLabel(days int) string {
	switch {
	case days >= 730:
		return "有效期 2 年"
	case days >= 365:
		return "有效期 1 年"
	}
	return fmt.Sprintf("有效期 %d 天", days)
}

// BuildQuote 服务端计价；userId 用于积分包会员价（0 = 匿名）。
func BuildQuote(req QuoteRequest, userId int) (*Quote, error) {
	promo := model.GetBillingPromo()
	// 买会员 / 积分包都进个人钱包，会员价只看自己的会员（API.md 20）
	isMember := userId > 0 && IsMemberForPricing(userId, 0)
	switch req.Kind {
	case model.OrderKindMembership:
		plan, err := model.GetMembershipPlanByCode(strings.TrimSpace(req.PlanCode))
		if err != nil || plan.Status != model.BillingStatusOn {
			return nil, errors.New("会员计划不存在或已下架")
		}
		months := model.CycleMonths(req.Cycle)
		if months == 0 {
			return nil, errors.New("无效的购买周期")
		}
		edition := req.Edition
		if edition == "" {
			edition = model.EditionCreator
		}
		if edition != model.EditionCreator && edition != model.EditionTeam {
			return nil, errors.New("无效的版本")
		}
		seats := 1
		teamRate := 1.0
		if edition == model.EditionTeam {
			seats = req.Seats
			if seats < promo.TeamSeatMin || seats > promo.TeamSeatMax {
				return nil, fmt.Errorf("团队席位需在 %d 到 %d 之间", promo.TeamSeatMin, promo.TeamSeatMax)
			}
			teamRate = promo.TeamSeatRate
		}
		origin := plan.MonthlyOrigin * float64(months) * float64(seats)
		price := math.Round(plan.MonthlyPrice * float64(months) * promo.EffectiveCycleRate(req.Cycle) * float64(seats) * teamRate)
		addOnPoints := plan.AddOnPoints * seats
		addOnPrice := math.Round(plan.AddOnPrice * float64(seats) * teamRate)
		points := plan.MonthlyPoints * seats
		if req.AddOn {
			price += addOnPrice
			origin += addOnPrice
			points += addOnPoints
		}
		return &Quote{
			Kind:        req.Kind,
			Title:       fmt.Sprintf("%s · %s · %s", editionLabel(edition), plan.Name, cycleLabel(req.Cycle)),
			Origin:      round2(origin),
			Price:       round2(price),
			Points:      points,
			Months:      months,
			Seats:       seats,
			AddOnPoints: addOnPoints,
			AddOnPrice:  addOnPrice,
			OffLabel:    offLabel(price, origin),
			IsMember:    isMember,
			plan:        plan,
		}, nil
	case model.OrderKindPoints:
		pack, err := model.GetPointPackByCode(strings.TrimSpace(req.PackCode))
		if err != nil || pack.Status != model.BillingStatusOn {
			return nil, errors.New("积分包不存在或已下架")
		}
		price := pack.Origin
		if isMember && pack.MemberPrice > 0 {
			price = pack.MemberPrice
		}
		// 会员日：积分包按折扣再打一次，不与会员价叠加两次（取折后更低的那个）
		discountLabel := ""
		if md := MemberDayInfo(); md.Active {
			dayPrice := round2(price * md.PackDiscount)
			if dayPrice < price {
				price = dayPrice
				discountLabel = fmt.Sprintf("会员日 %s", discountText(md.PackDiscount))
			}
		}
		return &Quote{
			Kind:          req.Kind,
			Title:         fmt.Sprintf("%d 积分 · %s", pack.Points, validityLabel(pack.ValidDays)),
			Origin:        round2(pack.Origin),
			Price:         round2(price),
			Points:        pack.Points,
			Seats:         1,
			ValidDays:     pack.ValidDays,
			OffLabel:      offLabel(price, pack.Origin),
			IsMember:      isMember,
			DiscountLabel: discountLabel,
			pack:          pack,
		}, nil
	}
	return nil, errors.New("无效的商品类型")
}

// CreateOrder 按报价创建待支付订单。
func CreateOrder(userId int, req QuoteRequest) (*model.Order, *Quote, error) {
	q, err := BuildQuote(req, userId)
	if err != nil {
		return nil, nil, err
	}
	if q.Price < 0.01 {
		return nil, nil, errors.New("订单金额过低")
	}
	o := &model.Order{
		UserId:    userId,
		Kind:      q.Kind,
		Title:     q.Title,
		Origin:    q.Origin,
		Price:     q.Price,
		Points:    q.Points,
		Months:    q.Months,
		Seats:     q.Seats,
		AddOn:     req.AddOn && q.Kind == model.OrderKindMembership,
		ValidDays: q.ValidDays,
	}
	if q.plan != nil {
		o.PlanId = q.plan.Id
		o.Edition = req.Edition
		if o.Edition == "" {
			o.Edition = model.EditionCreator
		}
		o.Cycle = req.Cycle
	}
	if q.pack != nil {
		o.PackId = q.pack.Id
	}
	if err := o.Insert(); err != nil {
		return nil, nil, err
	}
	return o, q, nil
}

// ===== 履约 =====

// FulfillOrder 支付成功后履约（幂等：仅 pending 可履约）。
func FulfillOrder(orderId int, paymentMethod string) error {
	o := &model.Order{}
	err := model.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("id = ?", orderId).First(o).Error; err != nil {
			return err
		}
		if o.Status != model.OrderStatusPending {
			return model.ErrOrderStatus
		}
		if err := model.SetOrderPaid(tx, o.Id, paymentMethod); err != nil {
			return err
		}
		switch o.Kind {
		case model.OrderKindMembership:
			plan, err := model.GetMembershipPlanById(o.PlanId)
			if err != nil {
				return fmt.Errorf("会员计划不存在：%d", o.PlanId)
			}
			renewed, m, err := model.UpsertMembership(tx, o.UserId, plan, o.Edition, o.Seats, o.Months, o.Id)
			if err != nil {
				return err
			}
			if o.Edition == model.EditionTeam {
				if err := EnsureTeamOnFulfill(tx, o.UserId, o.Seats); err != nil {
					return err
				}
			}
			reason := fmt.Sprintf("开通%s到账", o.Title)
			if renewed {
				reason = fmt.Sprintf("续费%s", o.Title)
			} else {
				// 新开/换计划：立即发首月积分
				if _, err := model.GrantPoints(tx, o.UserId, model.LotSourceMembershipGrant, m.MonthlyPoints,
					common.GetTimestamp()+model.LotTTLMembershipGrant, o.Id, 0, model.PointLogGrant, model.PointsBizOrder, o.OrderNo, reason, 0); err != nil {
					return err
				}
			}
			if o.AddOn {
				addOn := plan.AddOnPoints * o.Seats
				if _, err := model.GrantPoints(tx, o.UserId, model.LotSourceAddOn, addOn, m.ExpiresAt, o.Id, 0,
					model.PointLogGrant, model.PointsBizOrder, o.OrderNo, fmt.Sprintf("加购 %d 积分", addOn), 0); err != nil {
					return err
				}
			}
		case model.OrderKindPoints:
			expires := common.GetTimestamp() + int64(o.ValidDays)*86400
			if _, err := model.GrantPoints(tx, o.UserId, model.LotSourcePack, o.Points, expires, o.Id, 0,
				model.PointLogGrant, model.PointsBizOrder, o.OrderNo, fmt.Sprintf("购买 %s", o.Title), 0); err != nil {
				return err
			}
		default:
			return errors.New("未知订单类型")
		}
		common.SysLog(fmt.Sprintf("order fulfilled: %s user=%d kind=%s price=%.2f", o.OrderNo, o.UserId, o.Kind, o.Price))
		return nil
	})
	if err == nil {
		// 事务提交后再写事件与奖励：邀请首充返利、口令首充加赠
		Track(o.UserId, model.TrackEventPaySuccess, map[string]any{
			"order_no": o.OrderNo, "amount": o.Price, "kind": o.Kind, "plan_id": o.PlanId, "payment_method": paymentMethod,
		})
		onInviteePaid(o)
		onBonusRecharge(o)
		onPartnerPaid(o)
	}
	return err
}

// RefundOrder 管理端退款：标记 refunded，回收未消耗积分，会员来源于此单则失效。
func RefundOrder(orderId int, reason string, adminId int) (revoked int, err error) {
	o := &model.Order{}
	err = model.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("id = ?", orderId).First(o).Error; err != nil {
			return err
		}
		if err := model.SetOrderRefunded(tx, o.Id, reason); err != nil {
			return err
		}
		n, err := model.RevokeOrderLots(tx, o.UserId, o.Id, "订单退款回收积分："+reason, adminId)
		if err != nil {
			return err
		}
		revoked = n
		if o.Kind == model.OrderKindMembership {
			return model.TerminateMembershipByOrder(tx, o.Id)
		}
		return nil
	})
	if err == nil {
		Track(o.UserId, model.TrackEventRefund, map[string]any{"order_no": o.OrderNo, "amount": o.Price, "revoked": revoked})
		revokeInviteRebateOnRefund(o.OrderNo)
		revokePartnerRebate(o)
	}
	return revoked, err
}

// AdjustPoints 后台调整：正数入账新批次，负数按最早过期扣减。
func AdjustPoints(userId, delta int, reason string, validDays int, adminId int) error {
	if delta == 0 {
		return errors.New("调整数量不能为 0")
	}
	return model.DB.Transaction(func(tx *gorm.DB) error {
		bizNo := strconv.Itoa(adminId)
		if delta > 0 {
			ttl := int64(validDays) * 86400
			if ttl <= 0 {
				ttl = model.LotTTLAdmin
			}
			_, err := model.GrantPoints(tx, userId, model.LotSourceAdmin, delta, common.GetTimestamp()+ttl, 0, 0,
				model.PointLogAdjust, model.PointsBizAdmin, bizNo, reason, adminId)
			return err
		}
		return model.ConsumePoints(tx, userId, -delta, model.PointLogAdjust, model.PointsBizAdmin, bizNo, reason, adminId)
	})
}

// GiftPoints 系统赠送（seed / 新用户）。
func GiftPoints(userId, points, validDays int, reason string) error {
	return model.DB.Transaction(func(tx *gorm.DB) error {
		_, err := model.GrantPoints(tx, userId, model.LotSourceGift, points, common.GetTimestamp()+int64(validDays)*86400, 0, 0,
			model.PointLogGrant, model.PointsBizSystem, "gift", reason, 0)
		return err
	})
}

// ===== 任务计费 =====

// EstimateTaskPoints 按模型定价与参数估算积分；未定价返回 ErrNotFound。
// 分辨率、参考视频倍率见 EstimateTaskPointsWithInputs。这里不看素材。
func EstimateTaskPoints(taskType, modelName, paramsJSON string, isMember bool) (points int, price *model.ModelPrice, err error) {
	return EstimateTaskPointsWithInputs(taskType, modelName, paramsJSON, "", isMember)
}

// EstimateTaskPointsWithInputs 同 EstimateTaskPoints，并用 inputs 判断有没有参考视频。
// 基准单价 × 数量（按秒再 × 秒数）× 当前分辨率倍率 ×（有 reference_video 再乘一档）。
// 万相 3.0 不乘那一档：计费秒数改成输出秒数 + 参考视频秒数。
func EstimateTaskPointsWithInputs(taskType, modelName, paramsJSON, inputsJSON string, isMember bool) (points int, price *model.ModelPrice, err error) {
	price, err = model.GetModelPrice(modelName)
	if err != nil {
		return 0, nil, err
	}
	if price.Type != taskType {
		return 0, nil, fmt.Errorf("模型 %s 不是 %s 类型", modelName, taskType)
	}
	return estimateAtPrice(price, paramsJSON, inputsJSON, isMember)
}

// 同一份策划案共用一次取到的模型定价，逐镜仍走任务的计费规则。
func estimateAtPrice(price *model.ModelPrice, paramsJSON, inputsJSON string, isMember bool) (int, *model.ModelPrice, error) {
	taskType, modelName := price.Type, price.Model
	// 会员价 → 促销价：有效期内取 min(标准价/会员价, 促销价)
	unitPrice := price.EffectiveUnitPoints(isMember, common.GetTimestamp())
	var params map[string]any
	_ = json.Unmarshal([]byte(paramsJSON), &params)
	count := paramInt(params, "count", 1)
	if count < 1 {
		count = 1
	}
	if price.Unit == model.PriceUnitMillionTokens {
		if (taskType != model.TaskTypeAudio && taskType != model.TaskTypeText) || price.TokenQuote() == nil || unitPrice <= 0 || unitPrice > 1000000 {
			return 0, nil, errTokenBill
		}
		if taskType == model.TaskTypeText {
			count = max(count, agentRoundsFromMap(params))
		}
		if count > 1000 {
			return 0, nil, errTokenBill
		}
		return unitPrice * count, price, nil
	}
	if price.Unit == model.PriceUnitMillionChars || price.Unit == model.PriceUnitMillionSeconds {
		if taskType != model.TaskTypeAudio {
			return 0, nil, errors.New("音频计价单位仅适用于音频模型")
		}
		usage := paramInt(params, "audio_characters", 0)
		if price.Unit == model.PriceUnitMillionSeconds {
			usage = paramInt(params, "duration", 0)
			if usage > maxBillSeconds {
				return 0, nil, errors.New("音频时长超出上限")
			}
		}
		if usage <= 0 || unitPrice < 0 || count > math.MaxInt/usage || unitPrice > (math.MaxInt-999999)/(usage*count) {
			return 0, nil, errors.New("音频计费参数无效")
		}
		return (usage*count*unitPrice + 999999) / 1000000, price, nil
	}
	// 分段配音（API.md 25.1）：按次计费的旧音频模型按段数放大；按秒计费时秒数已含分段，不再乘段数。
	if taskType == model.TaskTypeAudio && price.Unit != model.PriceUnitSecond {
		if segs, ok := params["segments"].([]any); ok && len(segs) > count {
			count = len(segs)
		}
	}
	// 对话式工作流生成（API.md 32）：一个任务跑多轮文本调用，按轮预扣。
	// StartTask 会把 count>1 归一为 1（task_start.go:40-42），所以轮数不能靠 count 表达，单独走 agent.max_rounds。
	if taskType == model.TaskTypeText {
		if n := agentRoundsFromMap(params); n > 1 {
			count = n
		}
	}
	// 图片高清：单价按产出像素计，产出 = 原图宽 × 高 × 倍数²。普通生图仍是单价 × 张数。
	if taskType == model.TaskTypeImage {
		inputImages := countInputImages(inputsJSON)
		// 高清按产出像素计费，原图宽高取素材库里记的，客户端申报的只在素材没记尺寸时用。
		// 没带原图就不是高清，按普通生图算，不能靠一个 edit 标记绕开尺寸档和输入图倍率。
		if edit, _ := params["edit"].(string); edit == "upscale" && inputImages > 0 {
			width, height := paramInt(params, "width", 0), paramInt(params, "height", 0)
			if w, h := firstInputImageSize(inputsJSON); w > 0 && h > 0 {
				width, height = w, h
			}
			if width > upscaleMaxSide || height > upscaleMaxSide {
				return 0, nil, errors.New("原图尺寸超出高清上限")
			}
			return upscaleBillPoints(unitPrice, width, height, paramInt(params, "scale", 2), count), price, nil
		}
		// 表达式分档：输出尺寸档 + 输入图片数量（风格库追加的参考图也算，和实际送出的张数一致）。
		if price.EffectiveImageInput() == model.ImageInputNone {
			// 纯文生图只使用主体和风格的描述，网关不接收它们的参考图。
			inputImages = 0
		} else if !inputsHaveRole(inputsJSON, "mask") {
			if extra := stylePresetRefCount(params); extra > 0 {
				inputImages += extra
				if inputImages > imageBillRefMax {
					inputImages = imageBillRefMax
				}
			}
		}
		// 没显式给 size 时，用和提交网关同一个函数算出实际尺寸（清晰度 2K 会发 2K 尺寸）
		size := paramString(params, "size")
		if size == "" && ImageSizeResolver != nil {
			size = ImageSizeResolver(modelName, paramString(params, "ratio"), paramString(params, "clarity"))
		}
		tier := model.NormalizePriceImageTier(size, paramInt(params, "width", 0), paramInt(params, "height", 0))
		quality := model.ImageQualityForTask(paramString(params, "quality"), paramString(params, "clarity"))
		factor := price.ImageChargeFactorForTask(tier, quality, inputImages)
		return model.ScalePoints(unitPrice, factor) * count, price, nil
	}
	seconds := 0
	units := count
	if price.Unit == model.PriceUnitSecond {
		seconds = paramInt(params, "duration", 0)
		// duration=-1 是「模型自己定时长」：实际可能出到最长一档，按最长的预扣
		if seconds == -1 && taskType == model.TaskTypeVideo {
			seconds = smartDurationSeconds(price)
		}
		if seconds < 1 {
			seconds = audioOrVideoSeconds(taskType, params)
		}
		if seconds > maxBillSeconds {
			return 0, nil, fmt.Errorf("时长超出上限（最多 %d 秒）", maxBillSeconds)
		}
		units = seconds * count
	}
	hasVideo := inputsHaveReferenceVideo(inputsJSON)
	images := countInputImages(inputsJSON)
	hasAudioOut := paramBool(params, "audio") || paramBool(params, "generate_audio")
	inputSeconds := 0
	if hasVideo && price.NeedsReferenceSeconds() {
		var known bool
		inputSeconds, known = referenceVideoSeconds(inputsJSON)
		if !known {
			return 0, nil, errors.New("读不到参考视频的时长，请重新上传或换一段视频")
		}
	}
	// 视频只给了 size（sora 系的写法）没给 resolution 时，按短边折成分辨率档，别让它落回基准价
	resolution := paramString(params, "resolution")
	if taskType == model.TaskTypeVideo {
		options := currentVideoOptions(price)
		var err error
		resolution, err = options.billResolution(modelName, resolution, paramString(params, "size"))
		if err != nil {
			return 0, nil, err
		}
		if n := paramInt(params, "duration", 0); n > 0 && len(options.Durations) != 0 && !slices.Contains(options.Durations, n) {
			return 0, nil, fmt.Errorf("模型 %s 不支持输出 %d 秒，请调整生成时长", modelName, n)
		}
	}
	factor := price.ChargeFactorForTask(resolution, seconds, hasVideo, inputSeconds, images, hasAudioOut)
	points := model.ScalePoints(unitPrice*units, factor)
	if unitPrice > 0 && points <= 0 {
		return 0, nil, errors.New("计费参数无效")
	}
	return points, price, nil
}

// ImageSizeResolver 图片任务没显式给 size 时实际会发给网关的尺寸。由 providers 包在 init 里注册，
// 让估价和提交用同一个函数（service 不能反过来引用 providers）。
var ImageSizeResolver func(modelName, ratio, clarity string) string

const (
	// imageBillRefMax 单次图片请求最多送的参考图张数（与 providers.imageRefMax 一致）。
	imageBillRefMax = 10
	// upscaleMaxSide 高清原图的边长上限，只用来挡乱填和溢出。
	upscaleMaxSide = 16384
	// smartDurationFallback 模型没声明时长档位时，智能时长按多少秒预扣。
	smartDurationFallback = 15
)

// smartDurationSeconds 智能时长的预扣秒数：模型声明的最长一档；没声明按 smartDurationFallback。
func smartDurationSeconds(price *model.ModelPrice) int {
	longest := 0
	for _, n := range price.AllowedDurations() {
		if n > longest {
			longest = n
		}
	}
	if longest <= 0 {
		return smartDurationFallback
	}
	return longest
}

// stylePresetRefCount params.style_preset 指向的风格带了几张参考图。读不到按 0。
func stylePresetRefCount(params map[string]any) int {
	id := paramInt(params, "style_preset", 0)
	if id <= 0 || model.DB == nil {
		return 0
	}
	s, err := model.GetStyleById(id)
	if err != nil || s == nil {
		return 0
	}
	return len(s.RefURLList())
}

// firstInputImageSize 第一张输入图在素材库里记的宽高；没有或没记返回 0。
func firstInputImageSize(inputsJSON string) (width, height int) {
	var inputs []struct {
		AssetId int    `json:"asset_id"`
		Role    string `json:"role"`
	}
	if json.Unmarshal([]byte(inputsJSON), &inputs) != nil || model.DB == nil {
		return 0, 0
	}
	for _, in := range inputs {
		role := strings.ToLower(strings.TrimSpace(in.Role))
		if in.AssetId <= 0 || role == "mask" || role == "reference_video" || role == "reference_audio" {
			continue
		}
		var a model.Asset
		if err := model.DB.Select("id, width, height").Where("id = ?", in.AssetId).First(&a).Error; err != nil {
			return 0, 0
		}
		return a.Width, a.Height
	}
	return 0, 0
}

// resolutionFromSize "1920x1080" → "1080P"；解析不了返回空串。
func resolutionFromSize(size string) string {
	parts := strings.FieldsFunc(strings.ToLower(strings.TrimSpace(size)), func(r rune) bool { return r == 'x' || r == '*' || r == '×' })
	if len(parts) != 2 {
		return ""
	}
	w, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil || w <= 0 || h <= 0 {
		return ""
	}
	if h < w {
		w = h
	}
	return strconv.Itoa(w) + "P"
}

// maxBillSeconds 按秒计费时单个任务的秒数上限。远高于任何模型的实际时长，只用来挡住溢出和乱填。
const maxBillSeconds = 3600

// WithAudioDuration 音频任务的计费秒数一律由服务端按「实际要合成的文本」估算后写回 params。
// 客户端传来的 duration 不采信：合成并不使用它，照单收就等于让调用方自己定价。
// 文本来源与网关执行一致：多段、或单段带音色时读 segments；否则读 task.Prompt。
func WithAudioDuration(paramsJSON, prompt string) string {
	var m map[string]any
	if json.Unmarshal([]byte(paramsJSON), &m) != nil || m == nil {
		m = map[string]any{}
	}
	// 与 runAudio 使用相同的分段条件。停顿只影响旧秒价，字符价只统计实际台词。
	chars := len([]rune(prompt))
	seconds := float64(len([]rune(strings.TrimSpace(prompt)))) / 4
	segs := voiceSegmentsForBilling(m)
	if len(segs) > 1 || (len(segs) == 1 && segs[0].voice != "") {
		chars, seconds = 0, 0
		for i, seg := range segs {
			chars += len([]rune(seg.text))
			if i < len(segs)-1 {
				seconds += seg.pause
			}
		}
		seconds += float64(chars) / 4
	}
	m["audio_characters"] = chars
	m["duration"] = max(1, int(math.Ceil(seconds)))
	b, _ := json.Marshal(m)
	return string(b)
}

type billSegment struct {
	text  string
	voice string
	pause float64
}

// voiceSegmentsForBilling 与 providers.parseVoiceSegments 同口径：空文本跳过，停顿只认 0~3 秒，缺省 0.35。
func voiceSegmentsForBilling(params map[string]any) []billSegment {
	raw, ok := params["segments"].([]any)
	if !ok {
		return nil
	}
	out := make([]billSegment, 0, len(raw))
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		text, _ := m["text"].(string)
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		voice, _ := m["voice"].(string)
		pause := 0.35
		if v, ok := m["pause"].(float64); ok && v > 0 && v <= 3 {
			pause = v
		}
		out = append(out, billSegment{text: text, voice: strings.TrimSpace(voice), pause: pause})
	}
	return out
}

// audioOrVideoSeconds 缺 duration 时的秒数兜底：音频按文本/分段估算，视频默认 5。
func audioOrVideoSeconds(taskType string, params map[string]any) int {
	if taskType != model.TaskTypeAudio {
		return 5
	}
	if segs, ok := params["segments"].([]any); ok && len(segs) > 0 {
		total := 0.0
		for i, s := range segs {
			m, _ := s.(map[string]any)
			text, _ := m["text"].(string)
			total += float64(len([]rune(strings.TrimSpace(text)))) / 4.0
			if i < len(segs)-1 {
				pause := 0.35
				if p, ok := m["pause"].(float64); ok && p > 0 {
					pause = p
				}
				total += pause
			}
		}
		if n := int(math.Ceil(total)); n >= 1 {
			return n
		}
		return 1
	}
	if text, _ := params["text"].(string); strings.TrimSpace(text) != "" {
		if n := int(math.Ceil(float64(len([]rune(strings.TrimSpace(text)))) / 4.0)); n >= 1 {
			return n
		}
		return 1
	}
	return 5
}

func paramBool(params map[string]any, key string) bool {
	switch v := params[key].(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(strings.TrimSpace(v), "true") || v == "1"
	case float64:
		return v != 0
	}
	return false
}

// countInputImages 统计输入素材里的图片张数（参考图/首帧/风格等角色都算输入图）。
func countInputImages(inputsJSON string) int {
	var inputs []struct {
		Role string `json:"role"`
	}
	if json.Unmarshal([]byte(inputsJSON), &inputs) != nil {
		return 0
	}
	n := 0
	for _, in := range inputs {
		role := strings.ToLower(strings.TrimSpace(in.Role))
		if role == "reference_video" || role == "reference_audio" {
			continue
		}
		if role != "" {
			n++
		}
	}
	return n
}

func inputsHaveRole(inputsJSON, role string) bool {
	var inputs []struct {
		Role string `json:"role"`
	}
	if json.Unmarshal([]byte(inputsJSON), &inputs) != nil {
		return false
	}
	for _, in := range inputs {
		if strings.EqualFold(strings.TrimSpace(in.Role), role) {
			return true
		}
	}
	return false
}

// referenceVideoSeconds 参考视频的秒数合计，四舍五入到整数秒。没有时长记 0，不拿一个假秒数去加价。
func referenceVideoSeconds(inputsJSON string) (seconds int, known bool) {
	ids := referenceVideoAssetIds(inputsJSON)
	if len(ids) == 0 {
		return 0, true
	}
	if model.DB == nil {
		return 0, false
	}
	var rows []*model.Asset
	if err := model.DB.Model(&model.Asset{}).Select("id, duration, url, storage_key").Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return 0, false
	}
	if len(rows) == 0 {
		return 0, false
	}
	sum := 0.0
	for _, row := range rows {
		d := row.Duration
		if d <= 0 {
			// 用户上传的视频入库时没量时长：这里补量一次并记下，量不到就算不出价
			if d = measuredMediaSeconds(row); d > 0 && row.Id > 0 {
				model.DB.Model(&model.Asset{}).Where("id = ? AND duration = 0", row.Id).Update("duration", d)
			}
		}
		if d <= 0 {
			return 0, false
		}
		sum += d
	}
	seconds = int(math.Round(sum))
	if seconds < 1 {
		seconds = 1
	}
	return seconds, true
}

func referenceVideoAssetIds(inputsJSON string) []int {
	var inputs []struct {
		AssetId int    `json:"asset_id"`
		Role    string `json:"role"`
	}
	if json.Unmarshal([]byte(inputsJSON), &inputs) != nil {
		return nil
	}
	ids := make([]int, 0, len(inputs))
	seen := map[int]bool{}
	for _, in := range inputs {
		if in.AssetId <= 0 || !strings.EqualFold(strings.TrimSpace(in.Role), "reference_video") || seen[in.AssetId] {
			continue
		}
		seen[in.AssetId] = true
		ids = append(ids, in.AssetId)
	}
	return ids
}

// inputsHaveReferenceVideo 素材里有没有参考视频。只有这个角色才乘参考视频倍率，首帧图不算。
func inputsHaveReferenceVideo(inputsJSON string) bool {
	if strings.TrimSpace(inputsJSON) == "" {
		return false
	}
	var inputs []struct {
		Role string `json:"role"`
	}
	if json.Unmarshal([]byte(inputsJSON), &inputs) != nil {
		return false
	}
	for _, in := range inputs {
		if strings.EqualFold(strings.TrimSpace(in.Role), "reference_video") {
			return true
		}
	}
	return false
}

// upscaleBillBaseline 约一张 2K（1024×1024 再放大 2 倍）。
// 一张这样的图按接近 1 倍单价计，更大的原图和更高的倍数按像素比例上浮。
// 与前端 model-price.ts estimateUpscalePoints 同一整数口径。
const upscaleBillBaseline int64 = 4_000_000

// upscaleBillPoints 图片高清积分。有原图尺寸时按 ceil(单价 × 宽 × 高 × 倍数² / baseline)；
// 再和倍数面积比（2→1、4→4、6→9 倍单价）取较高者。原图小于基准时不压到单价以下，
// 更大的原图和更高的倍数仍按像素上浮。尺寸缺失时只用面积比。
func upscaleBillPoints(unitPrice, width, height, scale, count int) int {
	if unitPrice <= 0 {
		return 0
	}
	if count < 1 {
		count = 1
	}
	s := scale
	if s != 4 && s != 6 {
		s = 2
	}
	floor := unitPrice * (s * s / 4)
	if width <= 0 || height <= 0 {
		return floor * count
	}
	pixels := int64(width) * int64(height) * int64(s) * int64(s)
	points := (int64(unitPrice)*pixels + upscaleBillBaseline - 1) / upscaleBillBaseline
	if points < int64(floor) {
		points = int64(floor)
	}
	return int(points) * count
}

// CheckModelDuration 提交前校验时长。各家模型允许的秒数不一样，
// 网关只会在提交时回 400 unsupported duration，用户白等一轮还得靠退款兜；
// model_price.durations 声明了就在这里先挡下来。
func CheckModelDuration(price *model.ModelPrice, paramsJSON string) error {
	if price == nil {
		return nil
	}
	allowed := price.AllowedDurations()
	if allowed == nil {
		return nil
	}
	var params map[string]any
	_ = json.Unmarshal([]byte(paramsJSON), &params)
	if _, ok := params["duration"]; !ok {
		return nil
	}
	seconds := paramInt(params, "duration", 0)
	if seconds <= 0 || price.DurationAllowed(seconds) {
		return nil
	}
	parts := make([]string, 0, len(allowed))
	for _, n := range allowed {
		parts = append(parts, strconv.Itoa(n))
	}
	return fmt.Errorf("%s 只支持 %s 秒，当前请求 %d 秒", price.Model, strings.Join(parts, " / "), seconds)
}

// CheckModelResolution 与 CheckModelDuration 同理：各模型收的分辨率不一样
// （hailuo-02 是 512P/768P/1080P，不收 720P），声明了就在提交前挡下来。
func CheckModelResolution(price *model.ModelPrice, paramsJSON string) error {
	if price == nil {
		return nil
	}
	var params map[string]any
	_ = json.Unmarshal([]byte(paramsJSON), &params)
	res, _ := params["resolution"].(string)
	if strings.TrimSpace(res) == "" {
		return nil
	}
	if price.Type == model.TaskTypeVideo {
		_, err := currentVideoOptions(price).billResolution(price.Model, res, "")
		return err
	}
	if price.ResolutionAllowed(res) {
		return nil
	}
	return fmt.Errorf("%s 只支持 %s，当前请求 %s", price.Model, strings.Join(price.AllowedResolutions(), " / "), res)
}

// CheckModelParams 提交前的参数能力校验（时长 + 分辨率）。
func CheckModelParams(price *model.ModelPrice, paramsJSON string) error {
	if err := CheckModelDuration(price, paramsJSON); err != nil {
		return err
	}
	return CheckModelResolution(price, paramsJSON)
}

// ImageInputModeOf 图片模型接收参考图的方式：有定价行按声明 / 推断，没有按模型名推断。
func ImageInputModeOf(modelName string) string {
	if price, err := model.GetModelPrice(modelName); err == nil {
		return price.EffectiveImageInput()
	}
	return model.InferImageInput(modelName)
}

// TaskResultCount 请求里的 count。网关调用固定 n=1、一次只落一个产物，count>1 会按多份扣分却只交付一份，
// 创建接口据此拒绝；批量由客户端拆成多条任务提交（画布就是这么做的）。
func TaskResultCount(paramsJSON string) int {
	var params map[string]any
	_ = json.Unmarshal([]byte(paramsJSON), &params)
	return paramInt(params, "count", 1)
}

// WithSingleCount 把参数里的 count 改成 1。
func WithSingleCount(paramsJSON string) string {
	m := map[string]any{}
	_ = json.Unmarshal([]byte(paramsJSON), &m)
	m["count"] = 1
	b, _ := json.Marshal(m)
	return string(b)
}

func paramString(params map[string]any, key string) string {
	v, _ := params[key].(string)
	return strings.TrimSpace(v)
}

func paramInt(params map[string]any, key string, def int) int {
	switch v := params[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case string:
		n, err := strconv.Atoi(strings.TrimRight(strings.TrimSpace(v), "sS"))
		if err == nil {
			return n
		}
	}
	return def
}

// FreezeTaskPoints 创建任务时预扣（直接从批次扣减，失败退回）。
// 买单账户按任务存下的 team_id 定（API.md 20）：个人空间扣自己，团队空间扣 owner 的积分池。
func FreezeTaskPoints(task *model.GenerationTask, points int) error {
	payer, err := PayerForTeam(task.UserId, task.TeamId)
	if err != nil {
		return err
	}
	if points <= 0 {
		return freezeTaskPointsTx(model.DB, task, payer, points)
	}
	return model.DB.Transaction(func(tx *gorm.DB) error {
		return freezeTaskPointsTx(tx, task, payer, points)
	})
}

// 主体的一组视图需要在同一个事务内创建和预扣，全部成功后再提交模型。
func freezeTaskPointsTx(tx *gorm.DB, task *model.GenerationTask, payer, points int) error {
	task.PayerId = payer
	if points <= 0 {
		return tx.Model(&model.GenerationTask{}).Where("id = ?", task.Id).Update("payer_id", payer).Error
	}
	var usage *model.TaskUsage
	if model.StorageTrackingEnabled(tx) {
		var err error
		rate := 0.0
		if task.SkillId > 0 {
			rate = setting.GetGrowthConfig().SkillAuthorShare
		}
		usage, err = model.FreezeUsage(tx, task, payer, points, rate)
		if err != nil {
			return err
		}
	}
	if payer != task.UserId {
		// 团队成员花团队积分池时校验月度上限（API.md 10.5）。锁住成员行串行化同一成员的预扣，
		// 已用 = 已结算 + 进行中任务的预扣，否则前一个任务没跑完时后一个也能通过。
		q, err := model.LockMemberQuota(tx, task.UserId)
		if err != nil {
			return err
		}
		if q.Limit > 0 {
			var reserved int
			if usage == nil {
				reserved = model.SumMemberReservedPoints(tx, task.UserId)
			} else {
				reserved, err = model.ReservedInPeriod(tx, usage)
				if err != nil {
					return err
				}
			}
			used := q.Used + reserved
			if used+points > q.Limit {
				return fmt.Errorf("本月团队额度不足（上限 %d 积分，已用及进行中 %d，本次需要 %d），请联系团队管理员", q.Limit, used, points)
			}
		}
	}
	reason := fmt.Sprintf("%s生成 %s", taskTypeLabel(task.Type), task.Model)
	if payer != task.UserId {
		reason += fmt.Sprintf("（团队成员 #%d）", task.UserId)
	}
	var chargeErr error
	if task.MeterRate > 0 {
		chargeErr = model.ReserveTaskLots(tx, task, points, reason)
	} else {
		chargeErr = model.ConsumePoints(tx, payer, points, model.PointLogFreeze, model.PointsBizTask, task.TaskNo, reason, 0)
	}
	if err := chargeErr; err != nil {
		var insufficient model.ErrInsufficientPoints
		if payer != task.UserId && errors.As(err, &insufficient) {
			return fmt.Errorf("团队积分不足，还需 %d 积分", insufficient.Need)
		}
		return err
	}
	return tx.Model(&model.GenerationTask{}).Where("id = ?", task.Id).Updates(map[string]any{"points_frozen": points, "payer_id": payer}).Error
}

// CompleteTask 任务成功：结算（预扣即结算）并写结果。文本任务与无资产产物用它；
// 有资产产物的走 CompleteTaskWithAsset，资产和任务状态一起提交。
func CompleteTask(taskId, assetId int, resultUrl, resultText string) error {
	return completeTask(taskId, func(tx *gorm.DB, t *model.GenerationTask) error {
		return model.SetTaskSucceededTx(tx, taskId, assetId, resultUrl, resultText, t.PointsFrozen)
	})
}

func logSettlement(tx *gorm.DB, t *model.GenerationTask) error {
	if t.PointsFrozen <= 0 && !(t.DeliveryState == model.DeliveryMatched && t.DeliveryPoints > 0) {
		return nil
	}
	payer := t.PayerId
	if payer == 0 {
		payer = t.UserId
	}

	return tx.Create(&model.PointLog{
		UserId:       payer,
		Type:         model.PointLogSettle,
		Amount:       0,
		BalanceAfter: model.GetPointsBalance(tx, payer),
		BizType:      model.PointsBizTask,
		BizNo:        t.TaskNo,
		Reason:       fmt.Sprintf("生成完成，结算 %d 积分", t.PointsFrozen),
		CreatedAt:    common.GetTimestamp(),
	}).Error
}

// CompleteTaskWithAsset 媒体任务成功：资产入库与任务置成功在同一事务里。
// 任务已经不在进行中（用户取消了 / 超时判失败，积分已退）时整体回滚并返回 model.ErrTaskStatus，
// 已上传的对象保留供对账，未成功提交的结果不进入资产库。
func CompleteTaskWithAsset(taskId int, asset *model.Asset) error {
	return completeTask(taskId, func(tx *gorm.DB, t *model.GenerationTask) error {
		if err := model.InsertGenerationAsset(tx, t, asset); err != nil {
			return err
		}
		return model.SetTaskSucceededTx(tx, taskId, asset.Id, asset.Url, "", t.PointsFrozen)
	})
}

func completeTask(taskId int, succeed func(tx *gorm.DB, t *model.GenerationTask) error) error {
	t, err := model.GetTaskById(taskId)
	if err != nil {
		return err
	}
	var usage *model.TaskUsage
	var bills []model.TokenReceipt
	if t.MeterRate > 0 {
		bills, _ = taskTokenBills(t)
	}
	err = model.DB.Transaction(func(tx *gorm.DB) error {
		if t.MeterRate > 0 || model.StorageTrackingEnabled(tx) {
			// A partial refund can change the final amount after the first read.
			var locked model.GenerationTask
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=?", taskId).Take(&locked).Error; err != nil {
				return err
			}
			if t.MeterRate > 0 && (locked.MeterBills != t.MeterBills || (locked.Status != model.TaskStatusRunning && locked.Status != model.TaskStatusPending)) {
				return model.ErrTaskStatus
			}
			*t = locked
		}
		if t.MeterRate > 0 {
			if len(bills) > 0 {
				if err := settleTaskTokens(tx, t, bills); err != nil {
					return err
				}
			} else {
				t.MeterNext = common.GetTimestamp() + 15
				if err := tx.Model(t).UpdateColumn("meter_next", t.MeterNext).Error; err != nil {
					return err
				}
			}
		}
		if err := succeed(tx, t); err != nil {
			return err
		}
		if t.MeterNext > 0 {
			return tx.Model(t).UpdateColumn("cost_points", 0).Error
		}
		if t.DeliveryState == model.DeliveryAccounting {
			return nil
		}
		var settleErr error
		usage, settleErr = settleTaskUsage(tx, t)
		return settleErr
	})
	if err != nil {
		return err
	}
	// 蒙版、临时片段这类加工文件：生成已经成功，没摆在画布上就清掉
	ReleaseTaskInputMedia(t.UserId, t.CanvasId, t.Inputs)
	if t.Type == model.TaskTypeVideo {
		// 首条视频：新手任务与邀请奖励的触发点（API.md 7.4）
		TrackOnce(t.UserId, model.TrackEventFirstVideo, map[string]any{"task_no": t.TaskNo, "model": t.Model})
	}
	if t.MeterNext == 0 && t.DeliveryState != model.DeliveryAccounting {
		recordSettlement(t, usage)
	}
	if _, ok := subjectNodePrefix(t.NodeId); ok {
		ContinueSubjectViews(t.Id)
	}
	return nil
}

func settleTaskUsage(tx *gorm.DB, t *model.GenerationTask) (*model.TaskUsage, error) {
	if err := logSettlement(tx, t); err != nil {
		return nil, err
	}
	if model.StorageTrackingEnabled(tx) {
		usage, err := model.SettleUsage(tx, t)
		if err == nil && usage == nil && t.SkillId > 0 && t.PointsFrozen > 0 {
			return model.SettleLegacySkill(tx, t, setting.GetGrowthConfig().SkillAuthorShare)
		}
		return usage, err
	}
	if t.PayerId > 0 && t.PayerId != t.UserId && t.PointsFrozen > 0 {
		return nil, model.AddMemberPointsUsedTx(tx, t.UserId, t.PointsFrozen)
	}
	return nil, nil
}

func recordSettlement(t *model.GenerationTask, usage *model.TaskUsage) {
	if usage != nil && usage.Share > 0 {
		Track(usage.AuthorId, "skill_revenue", map[string]any{"skill_id": usage.SkillId, "task_id": usage.TaskId, "points": usage.Share})
	} else if !model.StorageTrackingEnabled(model.DB) {
		RecordSkillRevenue(t)
	}
	recordTaskAudit(t, "model.api_call.complete", "生成任务完成", t.PointsFrozen, true)
}

// recordTaskAudit 记录任务相关的使用日志（service 层无 gin context）。
func recordTaskAudit(t *model.GenerationTask, action, content string, costPoints int, success bool) {
	status := 200
	if !success {
		status = 500
	}
	user, _ := model.GetUserById(t.UserId)
	username := ""
	role := common.RoleCommonUser
	if user != nil {
		username = user.Username
		role = user.Role
	}
	model.RecordAuditLog(nil, model.AuditLog{
		UserId: t.UserId, Username: username, ActorRole: role,
		CreatedAt: common.GetTimestamp(),
		Category:  model.AuditCategoryUsage, Action: action, Content: content,
		Status: status, Success: success,
		Other: model.AuditOther{
			Op: &model.AuditOperation{Action: action, Params: model.AuditFields{
				"task_id": t.Id, "model": t.Model, "type": t.Type, "provider": t.Provider,
				"task_no": t.TaskNo, "cost_points": costPoints,
			}},
		},
	})
}

// FailTask 任务失败：置失败、退回预扣积分、免积分对话任务再退一次每日次数，全部同一事务提交。
// 退次数的幂等闸门是任务行上的条件更新（refundChatQuotaTx，payer_id 0→user_id），
// 失败 / 取消 / 补偿扫描重复调用只退一次。
func FailTask(taskId int, msg string) error {
	return failTask(taskId, msg, "")
}

func failTask(taskId int, msg, interruptedRunner string) error {
	return failGuarded(taskId, func(tx *gorm.DB) error {
		if interruptedRunner != "" {
			tx = interruptedImages(tx, interruptedRunner)
		}
		return model.SetTaskFailedTx(tx, taskId, msg)
	})
}

// RejectSubmission 只处理尚未确认受理的明确拒绝，不能覆盖已经拿到任务号的请求。
func RejectSubmission(id int, requestID, msg string) error {
	next := int64(0)
	if requestID != "" {
		next = common.GetTimestamp() + 60
	}
	return failGuarded(id, func(tx *gorm.DB) error {
		res := tx.Model(&model.GenerationTask{}).Where("id = ? AND status = ? AND delivery_state = ?", id, model.TaskStatusRunning, model.DeliverySubmitting).
			Updates(map[string]any{"status": model.TaskStatusFailed, "error_msg": msg, "finished_at": common.GetTimestamp(), "delivery_state": model.DeliveryRejected, "delivery_next": next, "provider_request_id": requestID})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return model.ErrTaskStatus
		}
		return nil
	})
}

// 退款和任务终态在同一事务。过期的租约不能覆盖其他进程已提交的结果。
func FailDelivery(t *model.GenerationTask, state, msg string) error {
	if t.Status != model.TaskStatusRunning {
		return model.ErrTaskStatus
	}
	return failGuarded(t.Id, func(tx *gorm.DB) error {
		next := int64(0)
		if (state != model.DeliveryRejected && t.ProviderTaskId != "") || t.ProviderRequestId != "" {
			next = common.GetTimestamp() + 60
		}
		return model.UpdateDelivery(tx, t, map[string]any{"status": model.TaskStatusFailed, "error_msg": msg, "finished_at": common.GetTimestamp(), "delivery_state": state, "delivery_next": next, "delivery_object": ""})
	})
}

func failGuarded(taskId int, markFailed func(*gorm.DB) error) error {
	err := model.DB.Transaction(func(tx *gorm.DB) error {
		if err := markFailed(tx); err != nil {
			return err
		}
		t, err := refundTaskPointsTx(tx, taskId, "生成失败退回")
		if err != nil {
			return err
		}
		return refundChatQuotaTx(tx, t)
	})
	if err != nil {
		return err
	}
	// 记录模型调用失败审计
	if t, loadErr := model.GetTaskById(taskId); loadErr == nil {
		recordTaskAudit(t, "model.api_call.complete", "生成任务失败", 0, false)
		AbortWaitingSubjectViews(t)
	}
	return nil
}

// CancelTask 用户取消：置取消、退回预扣积分、免积分对话任务再退一次每日次数，全部同一事务提交。
func CancelTask(userId, taskId int) error {
	// 退分会把 points_frozen 清零，先记下金额，审计里才看得到退了多少。
	// 已经交给模型的图片 / 视频 / 音频在这里直接拒绝，避免进事务后再退分。
	frozen := 0
	if t, err := model.GetTaskById(taskId); err == nil {
		if t.UserId != userId {
			return model.ErrTaskStatus
		}
		if model.MediaCancelBlocked(t) {
			return model.ErrGenerationCommitted
		}
		frozen = t.PointsFrozen
	}
	err := model.DB.Transaction(func(tx *gorm.DB) error {
		if err := model.CancelUserTaskTx(tx, userId, taskId); err != nil {
			return err
		}
		t, err := refundTaskPointsTx(tx, taskId, "取消任务退回")
		if err != nil {
			return err
		}
		return refundChatQuotaTx(tx, t)
	})
	if err != nil {
		return err
	}
	// 取消也要留痕：任务中心里「这条是谁取消的、退了多少分」得查得到
	if t, loadErr := model.GetTaskById(taskId); loadErr == nil {
		recordTaskAudit(t, "model.api_call.cancel", "用户取消生成任务", frozen, true)
		AbortWaitingSubjectViews(t)
	}
	return nil
}

// refundTaskPointsTx 退回任务预扣积分。幂等：先把 points_frozen 清零，只有本次清零成功才退。
// 返回任务当前行（读不到返回 nil, err），调用方据此判断是不是免积分对话任务、要不要退次数。
func refundTaskPointsTx(tx *gorm.DB, taskId int, reason string) (*model.GenerationTask, error) {
	t := &model.GenerationTask{}
	if err := tx.Where("id = ?", taskId).First(t).Error; err != nil {
		return nil, err
	}
	if t.FreeUsageId > 0 && t.FreeUnits > 0 {
		// 与终态变更同一事务，按预占记录退回原日、原模型，不再读取当前开关。
		r := tx.Model(&model.GenerationTask{}).Where("id = ? AND free_units > 0", t.Id).UpdateColumn("free_units", 0)
		if r.Error != nil || r.RowsAffected == 0 {
			return t, r.Error
		}
		return t, model.ReturnModelFree(tx, t.FreeUsageId, t.FreeUnits)
	}
	if t.PointsFrozen <= 0 {
		return t, nil
	}
	payer := t.PayerId
	if payer == 0 {
		payer = t.UserId
	}
	result := tx.Model(&model.GenerationTask{}).Where("id = ? AND points_frozen > 0", taskId).Update("points_frozen", 0)
	if result.Error != nil || result.RowsAffected == 0 {
		return t, result.Error
	}
	if t.MeterLots != "" {
		return t, model.ReturnTaskLots(tx, t, t.PointsFrozen, reason)
	}
	_, err := model.GrantPoints(tx, payer, model.LotSourceRefund, t.PointsFrozen, common.GetTimestamp()+model.LotTTLRefund, 0, t.Id,
		model.PointLogUnfreeze, model.PointsBizTask, t.TaskNo, reason, 0)
	return t, err
}

// refundChatQuotaTx 免积分对话任务的退次数：把任务行的 payer_id 从 0 置成 user_id，
// 只有本次条件更新成功（RowsAffected=1）才在同一事务里扣减 ai_chat_usage 的消费日次数。
//
// 与 refundTaskPointsTx 同一幂等思路（先读、再条件更新、赢家才退），幂等性挂在列上而不是 params 文本上：
// 免积分任务创建时跳过预扣、不设买单账户，payer_id 恒为 0（付费任务这里因 IsFreeChatTask 直接返回，
// 永不执行本更新）；params 里的 free 由 JSON 解析判定，客户端可以带空格（{"free": true}）或在
// question 里写字面量，用 LIKE/REPLACE 做闸门会既漏退又可能误判。
//
// 扣减留在本事务里：次数计数在 ai_chat_usage 表、没有事务版接口（model.DecrChatUsage 走全局 DB），
// 这里用同一事务的 tx.Exec 执行与它逐字一致的语句。提交成功 = 状态 / 标记 / 次数一起生效，
// 提交失败 = 三者一起回滚、任务仍可被超时扫描重试，不存在「标记已落库、次数却没退」又无人补偿的中间态。
//
// 退的是消费日而不是退款日（与 RefundChatQuotaOn 同一口径）：任务一创建就消费，CreatedAt 即消费日；
// 拿不到创建时间就整段跳过、连标记都不落，宁可少退一次也不许把别的日子减错。
func refundChatQuotaTx(tx *gorm.DB, t *model.GenerationTask) error {
	if t == nil || !IsFreeChatTask(t) {
		return nil
	}
	// 消费日优先读创建时落的标记（params.agent.quota_day）：标记为空 = 创建时是会员 / 不限次、没消费过，不退；
	// 老任务没有标记才按创建时间算消费日。
	day, tagged := ChatQuotaDayOf(t)
	if tagged && day == "" {
		return nil
	}
	if !tagged {
		if t.CreatedAt <= 0 {
			common.SysError(fmt.Sprintf("task: chat quota refund skipped %s: created_at unknown", t.TaskNo))
			return nil
		}
		day = model.ChatUsageDay(time.Unix(t.CreatedAt, 0))
	}
	res := tx.Model(&model.GenerationTask{}).
		Where("id = ? AND payer_id = 0", t.Id).
		Update("payer_id", t.UserId)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return nil
	}
	// 与 model.DecrChatUsage 逐字一致的条件扣减：count > 0 保证计数不为负，没有记录时 0 行也不报错
	return tx.Exec(
		"UPDATE ai_chat_usage SET count = count - 1, updated_at = ? WHERE user_id = ? AND day = ? AND count > 0",
		common.GetTimestamp(), t.UserId, day,
	).Error
}

// agentRoundsFromMap 读 params.agent.max_rounds，夹到 [0, AgentMaxRoundsHardLimit]；缺失或非法返回 0。
func agentRoundsFromMap(params map[string]any) int {
	agent, _ := params["agent"].(map[string]any)
	if agent == nil {
		return 0
	}
	n := paramInt(agent, "max_rounds", 0)
	if n < 0 {
		n = 0
	}
	if n > AgentMaxRoundsHardLimit {
		n = AgentMaxRoundsHardLimit
	}
	return n
}

// AgentRoundsInParams 读 params.agent.max_rounds，夹到 [0, AgentMaxRoundsHardLimit]；缺失或非法返回 0。
func AgentRoundsInParams(paramsJSON string) int {
	var params map[string]any
	if json.Unmarshal([]byte(paramsJSON), &params) != nil {
		return 0
	}
	return agentRoundsFromMap(params)
}

// AgentSettlePoints 按实际轮数算这次 agent 任务的结算积分：
// 用 {"agent":{"max_rounds":rounds}} 重新调 EstimateTaskPoints（不另写计价公式）。
func AgentSettlePoints(taskType, modelName string, rounds int, isMember bool) (int, error) {
	if rounds < 1 {
		rounds = 1
	}
	if rounds > AgentMaxRoundsHardLimit {
		rounds = AgentMaxRoundsHardLimit
	}
	points, _, err := EstimateTaskPoints(taskType, modelName, fmt.Sprintf(`{"agent":{"max_rounds":%d}}`, rounds), isMember)
	return points, err
}

// RefundTaskPointsPartial 按实际用量退回部分预扣积分：points_frozen 减 refund（不小于 0），
// 差额入退款批次并写 unfreeze 流水。幂等：refund<=0 或剩余预扣不足时不动账。返回实际退回的积分。
// reason 例：「按实际 3 轮结算，退回 3 积分」。
func RefundTaskPointsPartial(taskId, refund int, reason string) (int, error) {
	if refund <= 0 {
		return 0, nil
	}
	refunded := 0
	err := model.DB.Transaction(func(tx *gorm.DB) error {
		t := &model.GenerationTask{}
		if err := tx.Where("id = ?", taskId).First(t).Error; err != nil {
			return err
		}
		if t.PointsFrozen <= 0 {
			return nil
		}
		n := refund
		if n > t.PointsFrozen {
			// 剩余预扣不足：最多退到 0，不让 points_frozen 变负
			n = t.PointsFrozen
		}
		if n <= 0 {
			return nil
		}
		// 条件更新保证幂等：同一笔只退一次
		result := tx.Model(&model.GenerationTask{}).Where("id = ? AND points_frozen >= ?", taskId, n).
			Update("points_frozen", gorm.Expr("points_frozen - ?", n))
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return nil
		}
		payer := t.PayerId
		if payer == 0 {
			payer = t.UserId
		}
		if _, err := model.GrantPoints(tx, payer, model.LotSourceRefund, n, common.GetTimestamp()+model.LotTTLRefund, 0, t.Id,
			model.PointLogUnfreeze, model.PointsBizTask, t.TaskNo, reason, 0); err != nil {
			return err
		}
		refunded = n
		return nil
	})
	if err != nil {
		return 0, err
	}
	return refunded, nil
}

// RefundUnrefundedTasks 补偿：已失败 / 已取消但积分还冻着的任务补退。返回补退条数。
func RefundUnrefundedTasks() int {
	list, err := model.GetUnrefundedTasks(200)
	if err != nil {
		common.SysError("task: query unrefunded tasks failed: " + err.Error())
		return 0
	}
	n := 0
	for _, t := range list {
		reason := "生成失败退回"
		if t.Status == model.TaskStatusCancelled {
			reason = "取消任务退回"
		}
		err := model.DB.Transaction(func(tx *gorm.DB) error {
			_, err := refundTaskPointsTx(tx, t.Id, reason)
			return err
		})
		if err != nil {
			common.SysError(fmt.Sprintf("task: refund %s failed: %v", t.TaskNo, err))
			continue
		}
		n++
		common.SysLog(fmt.Sprintf("task: %s refunded %d points by compensation", t.TaskNo, t.PointsFrozen))
	}
	return n
}

func taskTypeLabel(t string) string {
	switch t {
	case model.TaskTypeText:
		return "文本"
	case model.TaskTypeImage:
		return "图片"
	case model.TaskTypeVideo:
		return "视频"
	case model.TaskTypeAudio:
		return "语音"
	}
	return t
}

// ===== 后台任务 =====

// RunBillingJobs 关单 / 会员月发 / 会员过期 / 批次过期，由 main.go 定时调用。
func RunBillingJobs() {
	if n := model.ExpirePendingOrders(); n > 0 {
		common.SysLog(fmt.Sprintf("billing: closed %d expired orders", n))
	}
	if n := model.ExpireMemberships(); n > 0 {
		common.SysLog(fmt.Sprintf("billing: expired %d memberships", n))
	}
	GrantMonthlyPoints()
	ExpireBonusRewards()
	if n, err := model.ExpireLots(500); err != nil {
		common.SysError("billing: expire lots failed: " + err.Error())
	} else if n > 0 {
		common.SysLog(fmt.Sprintf("billing: expired %d point lots", n))
	}
}

// ExpireStaleTasks 超时兜底：长期停留在 pending / running 的任务标失败并退回预扣积分。
// 阈值：TASK_PENDING_TIMEOUT_MINUTES（默认 15）、TASK_RUNNING_TIMEOUT_MINUTES（默认 30）。
func ExpireStaleTasks() {
	if err := model.ExpireAIOperations(); err != nil {
		common.SysError("expire AI operations: " + err.Error())
	}
	ResumeSubjectViews()
	now := common.GetTimestamp()
	pendingMin := common.GetEnvOrDefault("TASK_PENDING_TIMEOUT_MINUTES", 15)
	runningMin := common.GetEnvOrDefault("TASK_RUNNING_TIMEOUT_MINUTES", 30)
	RefundUnrefundedTasks()
	list, err := model.GetStaleTasks(now-int64(pendingMin*60), now-int64(runningMin*60), 200)
	if err != nil {
		common.SysError("task: query stale tasks failed: " + err.Error())
		return
	}
	for _, t := range list {
		if err := failGuarded(t.Id, func(tx *gorm.DB) error {
			return model.SetTaskFailedTx(tx.Where("delivery_state = '' AND status = ?", t.Status), t.Id, "生成超时，已自动终止并退回积分")
		}); err != nil {
			common.SysError(fmt.Sprintf("task: expire %s failed: %v", t.TaskNo, err))
			continue
		}
		common.SysLog(fmt.Sprintf("task: %s expired (status=%s, frozen=%d)", t.TaskNo, t.Status, t.PointsFrozen))
		link := "/canvas"
		if t.CanvasId > 0 {
			link = fmt.Sprintf("/canvas?id=%d", t.CanvasId)
		}
		model.PushNotification(t.UserId, model.NotificationTypeTask, "生成任务超时",
			fmt.Sprintf("%s 任务（%s）长时间未完成，已自动终止并退回 %d 积分。", t.Type, t.Model, t.PointsFrozen), link)
	}
}

// GrantMonthlyPoints 到期的会员月发积分。
func GrantMonthlyPoints() {
	list, err := model.GetMembershipsDueForGrant(200)
	if err != nil {
		common.SysError("billing: query due memberships failed: " + err.Error())
		return
	}
	for _, m := range list {
		err := model.DB.Transaction(func(tx *gorm.DB) error {
			ok, err := model.AdvanceMembershipGrant(tx, m.Id, m.NextGrantAt)
			if err != nil || !ok {
				return err
			}
			_, err = model.GrantPoints(tx, m.UserId, model.LotSourceMembershipGrant, m.MonthlyPoints,
				common.GetTimestamp()+model.LotTTLMembershipGrant, m.SourceOrderId, 0,
				model.PointLogGrant, model.PointsBizSystem, fmt.Sprintf("membership:%d", m.Id),
				fmt.Sprintf("%s会员每月积分到账", m.PlanName), 0)
			return err
		})
		if err != nil {
			common.SysError(fmt.Sprintf("billing: monthly grant failed for membership %d: %v", m.Id, err))
		}
	}
}

// WalletView 钱包总览。个人空间只展示自己的钱包（不附团队积分池）；
// 团队空间展示团队积分池（owner 的余额）与 owner 的团队版会员，并附 team 块（API.md 20）。
func WalletView(userId, teamId int) map[string]any {
	view := map[string]any{
		"balance":            model.GetPointsBalance(nil, userId),
		"frozen":             model.GetFrozenPoints(userId),
		"token_carry_micros": tokenCarry(userId),
		"expiring_in_7d":     model.GetExpiringPoints(userId, 7),
		"membership":         nil,
		"server_time":        time.Now().Unix(),
		"promo_enabled":      model.GetBillingPromo().Enabled,
		"is_member":          false,
		"membership_days":    0,
		"team":               nil,
	}
	if teamId > 0 {
		if team, err := model.GetTeamById(teamId); err == nil {
			return teamWalletView(view, userId, team)
		}
	}
	if m := model.GetActiveMembership(userId); m != nil {
		view["membership"] = m
		view["is_member"] = true
		view["membership_days"] = int((m.ExpiresAt - common.GetTimestamp()) / 86400)
	}
	return view
}

// teamWalletView 团队空间的钱包：余额 / 预扣 / 7 天内过期都按 owner 的积分池。
func teamWalletView(view map[string]any, userId int, team *model.Team) map[string]any {
	view["balance"] = model.GetPointsBalance(nil, team.OwnerId)
	view["frozen"] = model.GetFrozenPoints(team.OwnerId)
	view["token_carry_micros"] = tokenCarry(team.OwnerId)
	view["expiring_in_7d"] = model.GetExpiringPoints(team.OwnerId, 7)
	if m := model.GetActiveMembership(team.OwnerId); m != nil && m.Edition == model.EditionTeam {
		view["membership"] = m
		view["is_member"] = true
		view["membership_days"] = int((m.ExpiresAt - common.GetTimestamp()) / 86400)
	}
	q := model.GetMemberQuota(userId)
	var left any
	if q.Limit > 0 {
		left = q.Left
	}
	permission := ""
	if m := membershipOf(userId); m != nil && m.TeamId == team.Id {
		permission = m.EffectivePermission()
	}
	view["team"] = map[string]any{
		"id":           team.Id,
		"name":         team.Name,
		"permission":   permission,
		"member_limit": q.Limit,
		"member_used":  q.Used,
		"member_left":  left,
	}
	return view
}
