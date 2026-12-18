package controller

import (
	"encoding/json"

	"easytv-api/model"
)

func readWorkProcess(w *model.Work) (*model.PublishedWorkProcess, error) {
	if w.SnapshotId == 0 {
		cv, err := w.LegacyPublicCanvas(false)
		if err != nil {
			return nil, err
		}
		return model.BuildWorkProcess(model.DB, w, cv)
	}
	v, err := model.WorkSnapshot(model.DB, w)
	if err != nil {
		return nil, err
	}
	var process model.PublishedWorkProcess
	if v.CanvasId != w.ProcessCanvasId() || json.Unmarshal([]byte(v.Graph), &process) != nil || process.Canvas == nil {
		return nil, model.ErrNotFound
	}
	return &process, nil
}
