// asset-backfill 独立、默认只读，不走应用初始化、建表或启动迁移。
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"easytv-api/model"

	driver "github.com/go-sql-driver/mysql"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type mapping struct {
	AssetID       int    `json:"asset_id"`
	UserID        int    `json:"user_id"`
	TeamID        int    `json:"team_id"`
	Revision      int64  `json:"change_id"`
	Fingerprint   string `json:"asset_sha256"`
	FileID        int    `json:"file_id"`
	Identity      string `json:"object_identity"`
	Checksum      string `json:"content_sha256"`
	Version       string `json:"version"`
	Authorization string `json:"authorization"`
}

type manifest struct {
	Schema  string    `json:"schema"`
	Target  string    `json:"target_sha256"`
	Expires int64     `json:"expires_at"`
	Through int       `json:"through_id"`
	Items   []mapping `json:"mappings"`
}

type options struct {
	path, checksum        string
	after, through, batch int
	apply                 bool
}

func hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func digestOK(s string) bool {
	if len(s) != 64 || strings.ToLower(s) != s || s == strings.Repeat("0", 64) {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

var invalid = errors.New("映射清单、校验摘要或范围无效")

func verified(in io.Reader, o options, now int64) (*manifest, error) {
	const maxBytes = 32 << 20
	raw, err := io.ReadAll(io.LimitReader(in, maxBytes+1))
	if err != nil || len(raw) > maxBytes || !digestOK(o.checksum) || hash(string(raw)) != o.checksum {
		return nil, invalid
	}
	var m manifest
	if json.Unmarshal(raw, &m) != nil || m.Schema != "asset-backfill/v1" || !digestOK(m.Target) || m.Expires <= now || m.Through != o.through || len(m.Items) == 0 {
		return nil, invalid
	}
	// 只接受规范编码，防止重复字段、未提供的 team_id 被零值代替和不明授权字段。
	canonical, err := json.Marshal(m)
	var compact bytes.Buffer
	if err != nil || json.Compact(&compact, raw) != nil || !bytes.Equal(compact.Bytes(), canonical) {
		return nil, invalid
	}
	last := 0
	seen := make(map[int]bool, len(m.Items))
	for _, v := range m.Items {
		if seen[v.FileID] || v.AssetID <= last || v.AssetID > m.Through || v.UserID <= 0 || v.TeamID < 0 || v.Revision < 0 || v.FileID <= 0 || v.Version != "unversioned" || v.Authorization != "verified_owner" || !digestOK(v.Fingerprint) || !digestOK(v.Identity) || !digestOK(v.Checksum) {
			return nil, invalid
		}
		seen[v.FileID] = true
		last = v.AssetID
	}
	return &m, nil
}

func parseOptions(args []string) (options, error) {
	var o options
	f := flag.NewFlagSet("asset-backfill", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.StringVar(&o.path, "manifest", "", "")
	f.StringVar(&o.checksum, "manifest-sha256", "", "")
	f.IntVar(&o.after, "after-id", 0, "")
	f.IntVar(&o.through, "through-id", 0, "")
	f.IntVar(&o.batch, "batch-size", 50, "")
	f.BoolVar(&o.apply, "apply", false, "")
	if f.Parse(args) != nil || f.NArg() != 0 || o.path == "" || strings.Contains(o.path, "://") || strings.HasPrefix(strings.ReplaceAll(o.path, "\\", "/"), "//") || !digestOK(o.checksum) || o.after < 0 || o.through <= 0 || o.after > o.through || o.batch < 1 || o.batch > 200 {
		return o, invalid
	}
	return o, nil
}

func main() {
	if err := execute(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func execute(args []string, out io.Writer) error {
	o, err := parseOptions(args)
	if err != nil {
		return err
	}
	info, err := os.Lstat(o.path)
	if err != nil || !info.Mode().IsRegular() {
		return invalid
	}
	f, err := os.Open(o.path)
	if err != nil {
		return invalid
	}
	m, err := verified(f, o, time.Now().Unix())
	f.Close()
	if err != nil {
		return err
	}
	// 独立连接只允许已核准目标，不读取服务默认配置或 dotenv。禁止驱动附加会话语句。
	dsn := os.Getenv("EASYTV_ASSET_BACKFILL_DSN")
	cfg, err := driver.ParseDSN(dsn)
	if err != nil || dsn == "" || cfg.DBName == "" || cfg.MultiStatements || cfg.AllowAllFiles || len(cfg.Params) != 0 || !cfg.ParseTime || hash(strings.Join([]string{cfg.Net, cfg.Addr, cfg.DBName}, "\x00")) != m.Target {
		return errors.New("缺少独立连接配置或目标与核准清单不匹配")
	}
	connector, err := driver.NewConnector(cfg)
	if err != nil {
		return errors.New("独立连接配置无效")
	}
	pool := sql.OpenDB(connector)
	defer pool.Close()
	pool.SetMaxOpenConns(1)
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: pool, SkipInitializeWithVersion: true}), &gorm.Config{DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil || model.RegisterStorageTracking(db) != nil {
		return errors.New("无法启用兼容跟踪")
	}
	return process(db, o, m, out)
}

type progress struct {
	DryRun  bool           `json:"dry_run"`
	Through int            `json:"through_id"`
	After   int            `json:"next_after_id"`
	Counts  map[string]int `json:"counts"`
}

func process(db *gorm.DB, o options, m *manifest, out io.Writer) error {
	if !model.StorageTrackingEnabled(db) || db.SkipDefaultTransaction || db.Statement.SkipHooks || db.DryRun {
		return errors.New("兼容跟踪未启用")
	}
	pos := sort.Search(len(m.Items), func(i int) bool { return m.Items[i].AssetID > o.after })
	enc := json.NewEncoder(out)
	for pos < len(m.Items) {
		end := min(pos+o.batch, len(m.Items))
		batch := m.Items[pos:end]
		next := progress{!o.apply, m.Through, batch[len(batch)-1].AssetID, map[string]int{}}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			for _, v := range batch {
				if m.Expires <= time.Now().Unix() {
					return invalid
				}
				status, err := bind(tx, v, o.apply)
				if err != nil {
					return err
				}
				next.Counts[status]++
			}
			if m.Expires <= time.Now().Unix() {
				return invalid
			}
			return nil
		}, &sql.TxOptions{ReadOnly: !o.apply, Isolation: sql.LevelRepeatableRead})
		cancel()
		if err != nil {
			return errors.New("当前批次未确认提交，停止并保留上一游标")
		}
		if enc.Encode(next) != nil {
			return errors.New("回执写入失败，请从最后已记录的游标复核")
		}
		pos = end
	}
	return nil
}
