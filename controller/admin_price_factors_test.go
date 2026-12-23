package controller

import "testing"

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
