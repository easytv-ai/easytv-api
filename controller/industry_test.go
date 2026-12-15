package controller

import (
	"easytv-api/model"
	"testing"
)

func TestValidateIndustry(t *testing.T) {
	row := model.Industry{Name: "MV", InputKind: "audio", Icon: "music", Status: 1, Ratio: "16:9", Tools: []string{"canvas", "edit"}, SkillIDs: []int{1, 3}, Background: "/images/home/panorama.webp"}
	if msg := validateIndustry(&row); msg != "" {
		t.Fatal(msg)
	}
	for _, change := range []func(*model.Industry){
		func(r *model.Industry) { r.Tools = []string{"edit", "edit"} },
		func(r *model.Industry) { r.SkillIDs = []int{3, 3} },
		func(r *model.Industry) { r.InputKind = "unknown" },
		func(r *model.Industry) { r.Background = "javascript:alert(1)" },
		func(r *model.Industry) { r.Ratio = "0:0" },
	} {
		copy := row
		change(&copy)
		if validateIndustry(&copy) == "" {
			t.Fatal(copy)
		}
	}
}
