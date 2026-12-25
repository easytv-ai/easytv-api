package model

import "encoding/json"

// TokenPricing 仅保存来源报价快照，用户端只公开折算后的费率和预扣上限。
type TokenPricing struct {
	USD            float64     `json:"usd_rate"`
	Group          float64     `json:"group_ratio"`
	Discount       float64     `json:"discount"`
	Expr           string      `json:"expression,omitempty"`
	Currency       string      `json:"currency"`
	Tiers          []TokenTier `json:"tiers"`
	Peak           float64     `json:"peak,omitempty"`
	Workday        bool        `json:"workday,omitempty"`
	PeakHours      string      `json:"peak_hours,omitempty"`
	AudioExclusive bool        `json:"audio_exclusive,omitempty"`
}
type TokenTier struct {
	When  string             `json:"when,omitempty"`
	Rates map[string]float64 `json:"rates"` // 每百万 Token 积分
}

func (p *ModelPrice) TokenQuote() *TokenPricing {
	if p.Unit != PriceUnitMillionTokens {
		return nil
	}
	var q TokenPricing
	if json.Unmarshal([]byte(p.TokenPricing), &q) != nil || q.USD <= 0 || len(q.Tiers) == 0 {
		return nil
	}
	return &q
}
func (q *TokenPricing) Public() map[string]any {
	return map[string]any{"tiers": q.Tiers, "peak": q.Peak, "peak_hours": q.PeakHours, "workday": q.Workday, "audio_exclusive": q.AudioExclusive}
}

// 每个实际付款账号累计不足 1 积分的用量。按请求号去重，整单结算一次。
type TokenCarry struct {
	Payer  int `gorm:"primaryKey;autoIncrement:false"`
	Micros int64
}
type TokenReceipt struct {
	RequestID  string `gorm:"primaryKey;size:128"`
	Payer      int
	Model      string `gorm:"size:100"`
	BizNo      string `gorm:"size:96;index"`
	USD        float64
	Input      int64
	Output     int64
	Cached     int64
	CacheWrite int64
	CreatedAt  int64
}
