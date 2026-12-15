package controller

import (
	"encoding/json"
	"testing"

	"easytv-api/model"
)

func TestProcessMediaInfo(t *testing.T) {
	asset := &model.Asset{Id: 9, UserId: 2, Type: "video", Width: 1080, Height: 1920, Source: "generated", Duration: 6.3, StorageKey: "private"}
	got, _ := json.Marshal(processMediaInfo(asset, 9))
	if string(got) != `{"duration":6.3,"final":true,"generated":true,"height":1920,"width":1080}` {
		t.Fatalf("unexpected public media fields: %s", got)
	}
	if processMediaInfo(asset, 10)["final"] != nil {
		t.Fatal("a source clip is not the published video")
	}
}

func TestBuildWorkProcessGenerationSpec(t *testing.T) {
	var n processGraphNode
	if err := json.Unmarshal([]byte(`{"id":"v","data":{"kind":"video","videoMode":"reference","params":{"resolution":"480P","duration":"4","audio":false,"seed":0,"count":1,"private":"omit"}}}`), &n); err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(buildWorkProcessNodes([]processGraphNode{n})[0]["spec"])
	if string(got) != `{"audio":false,"count":1,"duration":4,"mode":"reference","resolution":"480P","seed":0}` {
		t.Fatalf("unexpected spec: %s", got)
	}
	img := processNode("i", "", "image", 0, 0, 0, 0)
	img.Data.Params.Clarity = "2K"
	img.Data.Params.Duration = "NaN"
	spec := processGenerationSpec(img)
	if len(spec) != 1 || spec["resolution"] != "2K" {
		t.Fatalf("unexpected image spec: %#v", spec)
	}
}

func processNode(id, parent, kind string, x, y, w, h float64) processGraphNode {
	n := processGraphNode{Id: id, ParentNode: parent}
	n.Position.X = x
	n.Position.Y = y
	n.Width = w
	n.Height = h
	n.Data.Kind = kind
	n.Data.Label = id
	return n
}

func TestAbsProcessPointAddsParentOrigin(t *testing.T) {
	outer := processNode("g1", "", "group", 400, 80, 500, 360)
	inner := processNode("g2", "g1", "group", 20, 30, 200, 160)
	child := processNode("img", "g2", "image", 12, 16, 0, 0)
	free := processNode("shot", "", "video", 1200, 90, 0, 0)
	byID := map[string]processGraphNode{
		outer.Id: outer,
		inner.Id: inner,
		child.Id: child,
		free.Id:  free,
	}
	x, y := absProcessPoint(child, byID)
	if x != 432 || y != 126 {
		t.Fatalf("child abs = %v,%v", x, y)
	}
	x, y = absProcessPoint(free, byID)
	if x != 1200 || y != 90 {
		t.Fatalf("free abs = %v,%v", x, y)
	}
}

func TestBuildWorkProcessNodesFlattensGroups(t *testing.T) {
	grouped := processNode("g", "", "group", 300, 100, 0, 0)
	grouped.Style.Width = "480px"
	grouped.Style.Height = "320px"
	nodes := buildWorkProcessNodes([]processGraphNode{
		processNode("a", "g", "image", 10, 20, 0, 0),
		grouped,
		processNode("b", "g", "image", 40, 50, 0, 0),
	})
	if len(nodes) != 3 {
		t.Fatalf("len = %d", len(nodes))
	}
	if nodes[0]["kind"] != "group" || nodes[0]["x"] != 300.0 || nodes[0]["w"] != 480.0 || nodes[0]["h"] != 320.0 {
		t.Fatalf("group = %#v", nodes[0])
	}
	if nodes[1]["id"] != "a" || nodes[1]["parent_id"] != "g" || nodes[1]["x"] != 310.0 || nodes[1]["y"] != 120.0 {
		t.Fatalf("a = %#v", nodes[1])
	}
	if nodes[2]["id"] != "b" || nodes[2]["x"] != 340.0 || nodes[2]["y"] != 150.0 {
		t.Fatalf("b = %#v", nodes[2])
	}
}

func TestProcessDirectoryKeepsNestedGroupsAndOmitsMissingParents(t *testing.T) {
	nodes := buildWorkProcessNodes([]processGraphNode{
		processNode("outer", "", "group", 100, 50, 800, 400),
		processNode("inner", "outer", "group", 10, 10, 300, 200),
		processNode("shot", "inner", "video", 20, 30, 100, 50),
		processNode("other", "missing", "text", 20, 30, 100, 50),
	})
	if nodes[1]["parent_id"] != "outer" || nodes[2]["parent_id"] != "inner" || nodes[2]["x"] != 130.0 || nodes[3]["parent_id"] != nil {
		t.Fatalf("unexpected directory: %#v", nodes)
	}
}

func TestBuildWorkProcessNodesKeepsPortraitCard(t *testing.T) {
	img := processNode("img", "", "image", 0, 0, 180, 320)
	img.Data.Params.Ratio = "9:16"
	nodes := buildWorkProcessNodes([]processGraphNode{img})
	if len(nodes) != 1 || nodes[0]["w"] != 180.0 || nodes[0]["h"] != 320.0 || nodes[0]["ratio"] != "9:16" {
		t.Fatalf("img = %#v", nodes)
	}
}
