package controller

import (
	"easytv-api/common"
	"easytv-api/setting"
	"testing"
)

func TestBonusDefaultsAndExplicitZero(t *testing.T) {
	cfg := setting.GrowthConfig{BonusDefaultRechargeRate: .37, BonusDefaultCapPoints: 321, BonusDefaultValidDays: 8}
	for i, body := range []string{`{"kind":1}`, `{"kind":1,"first_recharge_rate":0,"first_recharge_cap_points":0,"reward_valid_days":0}`} {
		var batch struct {
			bonusCodePayload
			Count int
		}
		batch.bonusCodePayload = bonusDefaults(cfg)
		if err := common.UnmarshalJsonStr(body, &batch); err != nil {
			t.Fatal(err)
		}
		batch.useDefaultRate(cfg)
		want := bonusDefaults(cfg)
		want.FirstRechargeRate = &cfg.BonusDefaultRechargeRate
		if i == 1 {
			want = bonusCodePayload{}
		}
		if batch.rate() != want.rate() || batch.FirstRechargeCapPoints != want.FirstRechargeCapPoints || batch.RewardValidDays != want.RewardValidDays {
			t.Fatal(batch)
		}
	}
	for _, kind := range []int{2, 3} {
		p := bonusDefaults(cfg)
		p.Kind = kind
		p.useDefaultRate(cfg)
		if p.rate() != 0 {
			t.Fatal("unexpected automatic top-up reward")
		}
		rate := 0.15
		p.FirstRechargeRate = &rate
		p.useDefaultRate(cfg)
		if p.rate() != rate {
			t.Fatal("explicit reward ignored")
		}
	}
}
