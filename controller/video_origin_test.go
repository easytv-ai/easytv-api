package controller

import (
	"easytv-api/model"
	"testing"
)

func TestVideoOriginFollowsUserAction(t *testing.T) {
	for _, tt := range []struct {
		target          *model.Canvas
		node            string
		project, canvas int
		want            string
	}{
		{nil, "", 10, 1, "original"},
		{&model.Canvas{Id: 1, ProjectId: 10}, "", 10, 1, "original"},
		{&model.Canvas{Id: 2, ProjectId: 20}, "", 20, 2, ""},
		{&model.Canvas{Id: 3, ProjectId: 30}, " new ", 30, 3, "new"},
	} {
		task := &model.GenerationTask{CanvasId: 1, ProjectId: 10, NodeId: "original", RetakeOf: 5}
		applyVideoTarget(task, tt.target, tt.node)
		if task.CanvasId != tt.canvas || task.ProjectId != tt.project || task.NodeId != tt.want || task.RetakeOf != 5 {
			t.Fatalf("wrong destination %+v", task)
		}
	}
}
