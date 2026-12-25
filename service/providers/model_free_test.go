package providers

import (
	"easytv-api/model"
	"testing"
)

func TestGatewayPreservesFreeQuota(t *testing.T) {
	auto := true
	for _, kind := range []string{"text", "audio"} {
		p := &model.ModelPrice{Type: kind, Unit: "call", PointsPerUnit: 2, AutoPrice: &auto, FreeEnabled: true, DailyFreeQuota: 30}
		q := GatewayModel{Type: kind, Unit: "call", SuggestPoints: 5}
		if kind == "audio" {
			p.Unit = "second"
			q.Unit = model.PriceUnitMillionChars
		}
		fields := gatewayPriceChanges(p, q)
		if fields["points_per_unit"] != 5 || !p.FreeEnabled || p.DailyFreeQuota != 30 {
			t.Fatal(fields, p)
		}
		for key := range fields {
			if key != "points_per_unit" && key != "unit" {
				t.Fatal(key)
			}
		}
	}
}
