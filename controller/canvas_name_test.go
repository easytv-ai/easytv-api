package controller

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"easytv-api/model"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
)

func saveCanvasNameResponse(actor int, body string) string {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("id", actor)
	c.Params = gin.Params{{Key: "id", Value: "22"}}
	c.Request = httptest.NewRequest(http.MethodPut, "/user/canvas/22", strings.NewReader(body))
	SaveCanvas(c)
	return w.Body.String()
}

func expectCanvasNameAccess(m sqlmock.Sqlmock, actor int) {
	cv := sqlmock.NewRows([]string{"id", "user_id", "project_id", "name", "version"}).
		AddRow(22, 2, 9, "验证画布", 4)
	own := m.ExpectQuery("SELECT .* FROM .canvas. WHERE .*id = .*user_id = ").WithArgs(22, actor)
	if actor == 2 {
		own.WillReturnRows(cv)
		return
	}
	own.WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectQuery("SELECT .* FROM .canvas. WHERE ").WithArgs(22).WillReturnRows(cv)
	m.ExpectQuery("SELECT .* FROM .project. WHERE ").WithArgs(9).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id", "name"}).AddRow(9, 2, 7, "独立项目名"))
	m.ExpectQuery("SELECT .* FROM .team_member. WHERE user_id = ").WithArgs(actor).
		WillReturnRows(sqlmock.NewRows([]string{"team_id", "user_id", "permission"}).AddRow(7, actor, "editor"))
}

func expectCanvasNamePublicationCheck(m sqlmock.Sqlmock) {
	// 队友保存也必须按画布作者和实际版本检查旧作品，且发生在写入画布前。
	m.ExpectQuery("SELECT id,user_id,version,name,graph FROM .canvas. WHERE .*id=.*user_id=.*FOR UPDATE").WithArgs(22, 2).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "version", "name", "graph"}).AddRow(22, 2, 4, "验证画布", ""))
	m.ExpectQuery("SELECT .* FROM .work. WHERE .*user_id=.*status=.*snapshot_id.*show_process.*open_source.*source_canvas_id.*ORDER BY id FOR UPDATE").
		WithArgs(2, model.WorkStatusPublished, 22, 22, 22).WillReturnRows(sqlmock.NewRows([]string{"id"}))
}

func TestCanvasSaveLeavesProjectNameAlone(t *testing.T) {
	for _, tc := range []struct {
		title string
		actor int
		name  string
	}{
		{"author-autosave", 2, "验证画布"},
		{"editor-autosave", 8, "验证画布"},
		{"editor-renames-canvas-only", 8, "队友改画布名"},
	} {
		t.Run(tc.title, func(t *testing.T) {
			m := publicationMock(t)
			expectCanvasNameAccess(m, tc.actor)
			if tc.actor != 2 {
				m.ExpectQuery("SELECT .* FROM .user. WHERE id IN ").WithArgs(tc.actor).
					WillReturnRows(sqlmock.NewRows([]string{"id", "nickname"}).AddRow(tc.actor, "编辑者"))
			}
			m.ExpectBegin()
			expectCanvasNamePublicationCheck(m)
			m.ExpectExec("UPDATE .canvas. SET .graph.=.*,.name.=.*,.updated_at.=.*,.version.=version . 1 WHERE ").
				WithArgs(model.EmptyCanvasGraph, tc.name, sqlmock.AnyArg(), 22, 2, 4).
				WillReturnResult(sqlmock.NewResult(0, 1))
			m.ExpectQuery("SELECT .* FROM .canvas_version. WHERE ").WithArgs(22, "auto").
				WillReturnRows(sqlmock.NewRows([]string{"id"}))
			m.ExpectExec("INSERT INTO .canvas_version.").WillReturnResult(sqlmock.NewResult(1, 1))
			m.ExpectQuery("SELECT .* FROM .canvas_version. WHERE ").WillReturnRows(sqlmock.NewRows([]string{"id"}))
			m.ExpectCommit()
			m.ExpectBegin()
			m.ExpectExec("UPDATE .project. SET .updated_at.=. WHERE id = ").
				WithArgs(sqlmock.AnyArg(), 9).WillReturnResult(sqlmock.NewResult(0, 1))
			m.ExpectCommit()
			body := `{"version":4,"name":"` + tc.name + `","graph":` + model.EmptyCanvasGraph + `}`
			if got := saveCanvasNameResponse(tc.actor, body); !strings.Contains(got, `"success":true`) {
				t.Fatal(got)
			}
		})
	}
}

func TestCanvasSaveRollbackOnMissingHistory(t *testing.T) {
	m := publicationMock(t)
	expectCanvasNameAccess(m, 2)
	m.ExpectBegin()
	expectCanvasNamePublicationCheck(m)
	m.ExpectExec("UPDATE .canvas. SET .*").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectExec("INSERT INTO .canvas_version.").WillReturnError(errors.New("version insert unavailable"))
	m.ExpectRollback()
	if got := saveCanvasNameResponse(2, `{"version":4,"snapshot":true,"graph":`+model.EmptyCanvasGraph+`}`); !strings.Contains(got, `"success":false`) {
		t.Fatal(got)
	}
}

func TestCanvasAuthorRenameGuardsProjectName(t *testing.T) {
	for _, tc := range []struct {
		title                   string
		projectRows, canvasRows int64
	}{
		{"single-same-name", 1, 1},
		{"other-active-canvas-or-independent-name", 0, 1},
		{"version-conflict", 1, 0},
	} {
		t.Run(tc.title, func(t *testing.T) {
			m := publicationMock(t)
			expectCanvasNameAccess(m, 2)
			m.ExpectBegin()
			// 旧名称、同项目下的其它活动画布、项目所有权在同一次更新里校验。
			m.ExpectExec("UPDATE .project. SET .name.=CASE WHEN CAST.name AS BINARY. = .* AND NOT EXISTS .SELECT 1 FROM canvas WHERE project_id = . AND id <> . AND deleted_at IS NULL. THEN . ELSE name END,.*WHERE .*id = .*user_id = ").
				WithArgs("验证画布", 9, 22, "作者改名", sqlmock.AnyArg(), 9, 2).
				WillReturnResult(sqlmock.NewResult(0, tc.projectRows))
			expectCanvasNamePublicationCheck(m)
			m.ExpectExec("UPDATE .canvas. SET .name.=.*,.updated_at.=.*,.version.=version . 1 WHERE ").
				WithArgs("作者改名", sqlmock.AnyArg(), 22, 2, 4).
				WillReturnResult(sqlmock.NewResult(0, tc.canvasRows))
			want := `"success":true`
			if tc.canvasRows == 0 {
				m.ExpectQuery("SELECT count.* FROM .canvas. WHERE ").WithArgs(22, 2).
					WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
				m.ExpectRollback()
				want = model.ErrCanvasVersionConflict.Error()
			} else {
				m.ExpectCommit()
			}
			if got := saveCanvasNameResponse(2, `{"version":4,"name":"作者改名"}`); !strings.Contains(got, want) {
				t.Fatal(got)
			}
		})
	}
}
