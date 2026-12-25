package controller

import "testing"

func TestModelPriceAutoPricePayload(t *testing.T) {
	for _, tc := range []struct {
		payload modelPricePayload
		want    any
	}{
		{modelPricePayload{Label: new("Model")}, nil},
		{modelPricePayload{PointsPerUnit: new(10)}, false},
		{modelPricePayload{PointsPerUnit: new(10), AutoPrice: new(true)}, true},
		{modelPricePayload{AutoPrice: new(false)}, false},
	} {
		if f, msg := tc.payload.fields(); msg != "" || f["auto_price"] != tc.want {
			t.Errorf("unexpected price mode %v: %s", f, msg)
		}
	}
}

func TestModelPriceAutoParamsPayload(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		fields, msg := (&modelPricePayload{AutoParams: &enabled}).fields()
		if msg != "" || len(fields) != 1 || fields["auto_params"] != enabled {
			t.Fatal(fields, msg)
		}
	}
	if fields, _ := (&modelPricePayload{AutoPrice: new(true)}).fields(); fields["auto_params"] != nil {
		t.Fatal(fields)
	}
}

func TestPriceFactorPayload(t *testing.T) {
	if f, msg := (&modelPricePayload{}).fields(); msg != "" || f["price_factors"] != nil {
		t.Fatal("omitting factors should preserve pricing")
	}
	for _, raw := range []string{"", "{}", `{"manual":true,"image_quality":{"high":2},"image_input_ratio":0.1}`} {
		if f, msg := (&modelPricePayload{PriceFactors: &raw}).fields(); msg != "" || f["price_factors"] != raw {
			t.Errorf("rejected %s: %s", raw, msg)
		}
	}
	for _, raw := range []string{"null", "[]", "{", `{"bad":1}`, `{"image_quality":{"std":2}}`, `{"image_output_tier":{"2K":-1}}`, `{"resolution":{"720P":0}}`, `{"image_input_ratio":1e309}`} {
		if _, msg := (&modelPricePayload{PriceFactors: &raw}).fields(); msg == "" {
			t.Errorf("accepted %s", raw)
		}
	}
}
