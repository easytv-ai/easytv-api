package service

import (
	"easytv-api/model"
	"testing"
)

func TestPreviewModelsUsesPrivateHints(t *testing.T) {
	cv := &model.Canvas{Graph: `{"nodes":[{"id":"a","data":{"kind":"video"}}]}`, CloneHints: `{"a":{"type":"video","model":"example","params":"{\"duration\":8}","has_subjects":true}}`}
	pricing, hints := previewModels(cv, parseTemplateNodes(cv.Graph))
	if pricing["a"].Model != "example" || pricing["a"].Params != `{"duration":8}` || !hints["a"].HasSubjects {
		t.Fatalf("lost frozen preview %v %v", pricing, hints)
	}
	cv.CloneHints = ""
	pricing, hints = previewModels(cv, parseTemplateNodes(cv.Graph))
	if len(pricing) != 0 || len(hints) != 0 {
		t.Fatal("missing historical preview must not look up private content")
	}
}
