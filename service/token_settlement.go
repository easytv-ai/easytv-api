package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"easytv-api/common"
	"easytv-api/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func tokenCarry(payer int) int64 {
	var c model.TokenCarry
	if model.DB.Where("payer=?", payer).Limit(1).Find(&c).Error != nil {
		return 0
	}
	return c.Micros
}

const tokenScale int64 = 1_000_000

var errTokenBill = errors.New("暂时无法核对模型账单")

type TokenProvider interface {
	WithTokenMeter(*TokenMeter) GenerationProvider
	TokenBill(context.Context, string, string) (model.TokenReceipt, error)
}

// TokenMeter 仅绑定本次操作的 provider 副本，绝不在共享 provider 中累计请求。
type TokenMeter struct {
	mu     sync.Mutex
	taskID int
	ids    []string
	rate   float64
	name   string
	source TokenProvider
}

func MeterTaskProvider(provider GenerationProvider, t *model.GenerationTask) GenerationProvider {
	if t.MeterRate <= 0 {
		return provider
	}
	return (&TokenMeter{taskID: t.Id}).bind(provider)
}
func (m *TokenMeter) bind(provider GenerationProvider) GenerationProvider {
	if m == nil {
		return provider
	}
	p, ok := provider.(TokenProvider)
	if !ok {
		return nil
	}
	m.source = p
	return p.WithTokenMeter(m)
}

func (m *TokenMeter) Record(id string) error {
	if m == nil {
		return nil
	}
	id = strings.TrimSpace(id)
	if id == "" || len(id) > 128 {
		return errTokenBill
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if slices.Contains(m.ids, id) {
		return nil
	}
	m.ids = append(m.ids, id)
	if m.taskID == 0 {
		return nil
	}
	data, _ := json.Marshal(m.ids)
	r := model.DB.Model(&model.GenerationTask{}).Where("id=? AND status IN ?", m.taskID, []string{model.TaskStatusPending, model.TaskStatusRunning}).UpdateColumn("meter_bills", string(data))
	if r.Error != nil {
		return r.Error
	}
	if r.RowsAffected != 1 {
		return model.ErrTaskStatus
	}
	return nil
}

// 查询在事务外进行。账单尚未入账时短暂重试，不能把 404 或不匹配的账单当作免费。
func fetchTokenBills(p TokenProvider, name string, ids []string) ([]model.TokenReceipt, error) {
	if p == nil || len(ids) == 0 {
		return nil, errTokenBill
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	bills := make([]model.TokenReceipt, 0, len(ids))
	for _, id := range ids {
		var bill model.TokenReceipt
		var err error
		for _, pause := range []time.Duration{0, 200 * time.Millisecond, 600 * time.Millisecond, 1500 * time.Millisecond} {
			if pause > 0 {
				select {
				case <-ctx.Done():
					return nil, errTokenBill
				case <-time.After(pause):
				}
			}
			bill, err = p.TokenBill(ctx, id, name)
			if err == nil {
				break
			}
		}
		if err != nil || bill.RequestID != id || bill.Model != name {
			return nil, errTokenBill
		}
		bills = append(bills, bill)
	}
	return bills, nil
}

func taskTokenBills(t *model.GenerationTask) ([]model.TokenReceipt, error) {
	var ids []string
	if json.Unmarshal([]byte(t.MeterBills), &ids) != nil {
		return nil, errTokenBill
	}
	// 下架模型仍需按原厂商核账，不依赖当前在售清单。
	var p TokenProvider
	providerMu.RLock()
	for _, provider := range providers {
		if provider.Name() == t.Provider {
			p, _ = provider.(TokenProvider)
			break
		}
	}
	providerMu.RUnlock()
	return fetchTokenBills(p, t.Model, ids)
}

func tokenAmount(bills []model.TokenReceipt, rate float64, limit int) (int64, error) {
	if len(bills) == 0 || limit <= 0 || limit > 1_000_000_000 || rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
		return 0, errTokenBill
	}
	var usd float64
	seen := map[string]bool{}
	for _, b := range bills {
		if b.RequestID == "" || seen[b.RequestID] || b.USD < 0 || math.IsNaN(b.USD) || math.IsInf(b.USD, 0) {
			return 0, errTokenBill
		}
		seen[b.RequestID] = true
		usd += b.USD
	}
	// total_cost 已含网关折扣、分组、工具及缓存费用。按整单换算一次。
	return int64(math.Round(math.Min(float64(limit), usd*rate/0.04) * float64(tokenScale))), nil
}

func settleTokenBills(tx *gorm.DB, bills []model.TokenReceipt, payer int, biz string, rate float64, limit int) (int, int64, error) {
	micros, err := tokenAmount(bills, rate, limit)
	if err != nil {
		return 0, 0, err
	}
	for i := range bills {
		bills[i].Payer = payer
		bills[i].BizNo = biz
	}
	if err = tx.Create(&bills).Error; err != nil {
		return 0, 0, err
	}
	carry := model.TokenCarry{Payer: payer}
	if err = tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&carry).Error; err != nil {
		return 0, 0, err
	}
	if err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&carry).Error; err != nil {
		return 0, 0, err
	}
	if carry.Micros < 0 || carry.Micros >= tokenScale {
		return 0, 0, errTokenBill
	}
	sum := micros + carry.Micros
	err = tx.Model(&carry).UpdateColumn("micros", sum%tokenScale).Error
	return int(sum / tokenScale), micros, err
}

// 与任务成功、分成和预扣退差共用事务。锁定任务后才可更新余额。
func settleTaskTokens(tx *gorm.DB, t *model.GenerationTask, bills []model.TokenReceipt) error {
	n, micros, err := settleTokenBills(tx, bills, t.PayerId, t.TaskNo, t.MeterRate, t.PointsFrozen)
	if err != nil {
		return err
	}
	refund := t.PointsFrozen - n
	if refund > 0 {
		reason := fmt.Sprintf("Token 用量 %.6f 积分，退还预扣差额", float64(micros)/float64(tokenScale))
		if err = model.ReturnTaskLots(tx, t, refund, reason); err != nil {
			return err
		}
	}
	t.PointsFrozen, t.MeterMicros, t.MeterNext = n, micros, 0
	return tx.Model(t).Updates(map[string]any{"points_frozen": n, "cost_points": n, "meter_micros": micros, "meter_next": 0}).Error
}

// 结果可以先交付。暂缺最终账单时保留原冻结，重启后仍可按请求号补查。
func ReconcileTokenBill(t *model.GenerationTask) error {
	now := common.GetTimestamp()
	r := model.DB.Model(&model.GenerationTask{}).Where("id=? AND status=? AND meter_next=? AND meter_next>0 AND meter_next<=?", t.Id, model.TaskStatusSucceeded, t.MeterNext, now).UpdateColumn("meter_next", now+90)
	if r.Error != nil || r.RowsAffected == 0 {
		return r.Error
	}
	bills, err := taskTokenBills(t)
	if err != nil && now-t.FinishedAt < 86400 {
		return err
	}
	var usage *model.TaskUsage
	err = model.DB.Transaction(func(tx *gorm.DB) error {
		var current model.GenerationTask
		if e := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=? AND status=? AND meter_next=?", t.Id, model.TaskStatusSucceeded, now+90).Take(&current).Error; e != nil {
			return e
		}
		*t = current
		if len(bills) > 0 {
			if e := settleTaskTokens(tx, t, bills); e != nil {
				return e
			}
		} else {
			// 不无限冻结。超时由平台承担，保留原始请求号供人工核对。
			if e := model.ReturnTaskLots(tx, t, t.PointsFrozen, "网关账单超时，解除预扣"); e != nil {
				return e
			}
			t.PointsFrozen, t.MeterNext = 0, 0
			if e := tx.Model(t).Updates(map[string]any{"points_frozen": 0, "cost_points": 0, "meter_next": 0}).Error; e != nil {
				return e
			}
		}
		var e error
		usage, e = settleTaskUsage(tx, t)
		return e
	})
	if err == nil {
		recordSettlement(t, usage)
	}
	return err
}

func (a *textAllowance) charge(user, payer int, points *int, biz, remark string) error {
	return a.chargeAndSave(user, payer, points, biz, remark, func(*gorm.DB) error { return nil })
}

func (a *textAllowance) chargeAndSave(user, payer int, points *int, biz, remark string, save func(*gorm.DB) error) error {
	if *points <= 0 {
		return model.DB.Transaction(save)
	}
	var bills []model.TokenReceipt
	if m := a.meter; m != nil {
		m.mu.Lock()
		ids := slices.Clone(m.ids)
		m.mu.Unlock()
		var err error
		bills, err = fetchTokenBills(m.source, m.name, ids)
		if err != nil {
			return err
		}
	}
	return model.DB.Transaction(func(tx *gorm.DB) error {
		if payer != user {
			quota, err := model.LockMemberQuota(tx, user)
			if err != nil {
				return err
			}
			if quota.Limit > 0 && quota.Used+model.SumMemberReservedPoints(tx, user)+*points > quota.Limit {
				return errors.New("本月团队额度不足")
			}
		}
		if a.meter != nil {
			n, amount, err := settleTokenBills(tx, bills, payer, biz, a.meter.rate, *points)
			if err != nil {
				return err
			}
			*points = n
			remark += fmt.Sprintf("（Token 用量 %.6f 积分）", float64(amount)/float64(tokenScale))
			if n == 0 {
				return save(tx)
			}
		}
		if err := model.ConsumePoints(tx, payer, *points, model.PointLogSettle, model.PointsBizTask, biz, remark, 0); err != nil {
			return err
		}
		if payer != user {
			if err := model.AddMemberPointsUsedTx(tx, user, *points); err != nil {
				return err
			}
		}
		return save(tx)
	})
}
