package model

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestCommentAuthorAvatars(t *testing.T) {
	db, mock := trackingDB(t)
	old := DB
	DB = db
	t.Cleanup(func() { DB = old })

	mock.ExpectQuery("SELECT .*setting.* FROM .user.").WillReturnRows(
		sqlmock.NewRows([]string{"id", "nickname", "username", "setting"}).
			AddRow(7, "甲", "", `{"avatar":" /upload/a.png "}`).
			AddRow(8, "", "乙", `{"avatar":"https://example.org/b.png"}`).
			AddRow(9, "丙", "", "invalid"))
	top := &WorkComment{UserId: 7}
	reply := &WorkComment{UserId: 8, ReplyToId: 7}
	other := &WorkComment{UserId: 9}
	attachCommentRefs([]*WorkComment{top, reply, other}, 8)
	if top.Author.Avatar != "/upload/a.png" || top.Mine || top.ReplyTo != nil {
		t.Fatalf("unexpected comment author: %+v", top.Author)
	}
	if !reply.Mine || reply.Author.Nickname != "乙" || reply.Author.Avatar != "https://example.org/b.png" || *reply.ReplyTo != *top.Author {
		t.Fatalf("unexpected reply: %+v -> %+v", reply.Author, reply.ReplyTo)
	}
	if other.Author.Avatar != "" || other.Author.Nickname != "丙" {
		t.Fatalf("invalid setting should keep nickname: %+v", other.Author)
	}
}

func TestProjectCommentAuthorAvatar(t *testing.T) {
	db, mock := trackingDB(t)
	old := DB
	DB = db
	t.Cleanup(func() { DB = old })

	mock.ExpectQuery("SELECT .*setting.* FROM .user.").WillReturnRows(
		sqlmock.NewRows([]string{"id", "nickname", "username", "setting"}).
			AddRow(7, "甲", "", `{"avatar":"/upload/a.png"}`).
			AddRow(8, "乙", "", `{"avatar":"/upload/b.png"}`))
	comment := &ProjectComment{UserId: 7, ResolvedBy: 8}
	AttachProjectCommentUsers([]*ProjectComment{comment})
	if comment.AuthorAvatar != "/upload/a.png" || comment.AuthorNickname != "甲" || comment.ResolvedNickname != "乙" {
		t.Fatalf("unexpected project comment: %+v", comment)
	}
}
