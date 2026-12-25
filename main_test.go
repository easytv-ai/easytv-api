package main

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"easytv-api/model"
	"easytv-api/setting"
)

func TestGatewaySyncIntervals(t *testing.T) {
	const key = setting.KeyGatewaySyncIntervals
	before, _ := model.CachedSetting(key)
	defer model.SetSettingCache(key, before)
	model.SetSettingCache(key, "")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		prices, params := 0, 0
		go runGatewaySync(ctx, func() { prices++ }, func() { params++ })
		check := func(minutes, wantPrices, wantParams int) {
			t.Helper()
			time.Sleep(time.Duration(minutes) * time.Minute)
			synctest.Wait()
			if prices != wantPrices || params != wantParams {
				t.Fatalf("after +%dm got %d price and %d parameter calls, want %d and %d", minutes, prices, params, wantPrices, wantParams)
			}
		}
		check(0, 1, 1)
		check(5, 2, 1)
		check(55, 13, 2)
		model.SetSettingCache(key, `{"price_minutes":2,"params_minutes":3}`)
		check(1, 13, 2)
		check(1, 14, 2)
		check(1, 14, 3)
		model.SetSettingCache(key, `{"price_minutes":6,"params_minutes":1}`)
		check(4, 14, 7)
		check(1, 15, 8)
	})
}
