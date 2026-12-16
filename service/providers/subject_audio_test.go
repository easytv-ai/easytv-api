package providers

import (
	"encoding/json"
	"testing"
)

func TestSubjectReferenceAudio(t *testing.T) {
	params := json.RawMessage(`{"video":{"properties":{"input_references":{"items":{"properties":{"role":{"enum":["reference_image","reference_audio","first_frame"]}}},"media_constraints":{"first_frame":{"excludes":["reference_audio"]}}}}}}`)
	if !acceptsReferenceAudio(params, []string{"character"}) {
		t.Fatal("compatible model should accept subject audio")
	}
	for _, roles := range [][]string{nil, {"first_frame"}, {"image"}, {"character", "voice"}, {"scene", "reference_audio"}} {
		if acceptsReferenceAudio(params, roles) {
			t.Fatalf("unexpected audio for roles %v", roles)
		}
	}
	for _, other := range []string{`{}`, `{"video":{"properties":{"input_references":{"items":{"properties":{"role":{"enum":["reference_video"]},"type":{"enum":["audio"]}}}}}}}`} {
		if acceptsReferenceAudio(json.RawMessage(other), []string{"character"}) {
			t.Fatal("unconfirmed audio support")
		}
	}
}
