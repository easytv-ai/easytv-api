// asset-reconcile imports a reviewed OSS inventory and rebuilds legacy references.
// Never run application startup here. The target is explicit and dry-run is the default.
package main

import (
	"bufio"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"easytv-api/model"
	driver "github.com/go-sql-driver/mysql"
	"github.com/joho/godotenv"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

type evidence struct {
	URL      string
	Identity string
	State    string
	Checksum string
	Size     int64
}
type inventory struct {
	base, prefix, endpoint, bucket string
	proof                          map[string]evidence
}

func hash(s string) string {
	d := sha256.Sum256([]byte(s))
	return hex.EncodeToString(d[:])
}
func valid(h string) bool {
	_, e := hex.DecodeString(h)
	return len(h) == 64 && e == nil && h != strings.Repeat("0", 64)
}

var conflict = errors.New("inventory or ownership conflict")

func readProof(in io.Reader) (map[string]evidence, error) {
	proofs := map[string]evidence{}
	s := bufio.NewScanner(in)
	for s.Scan() {
		var e evidence
		if json.Unmarshal(s.Bytes(), &e) != nil || !valid(e.URL) || !valid(e.Checksum) || !valid(e.Identity) || e.Size <= 0 || e.State != "verified" {
			return nil, conflict
		}
		if old, ok := proofs[e.URL]; ok && e != old {
			return nil, conflict
		}
		proofs[e.URL] = e
	}
	if len(proofs) == 0 {
		return nil, conflict
	}
	return proofs, s.Err()
}

func (inv inventory) match(url, key string) (model.StorageFile, bool) {
	e, ok := inv.proof[hash(url)]
	rel, inside := strings.CutPrefix(url, inv.base)
	if !ok || !inside || rel == "" || strings.ContainsAny(rel, "?#%\\") || strings.Contains(rel, "..") || strings.HasPrefix(rel, "/") || (key != "" && key != rel) {
		return model.StorageFile{}, false
	}
	full := inv.prefix + rel
	if hash(strings.Join([]string{"oss", inv.endpoint, inv.bucket, full}, "\x00")) != e.Identity {
		return model.StorageFile{}, false
	}
	return model.StorageFile{ObjectIdentity: e.Identity, Provider: "oss", Instance: inv.endpoint, Bucket: inv.bucket, StorageKey: full, URLHash: e.URL, Checksum: e.Checksum, Size: e.Size, State: model.FileReady}, true
}

type totals struct{ Eligible, MissingOwner, Unverified, AlreadyBound, SizeFilled, Imports, Official int }

func main() {
	target := flag.String("env-file", "", "required target dotenv")
	proof := flag.String("inventory", "", "JSONL of verified objects")
	sha := flag.String("sha256", "", "reviewed inventory digest")
	refs := flag.Bool("references", false, "replay owner documents instead of importing files")
	start := flag.String("start-table", "", "first owner table when resuming references")
	firstID := flag.Int("first-id", 0, "first owner ID (inclusive) of the first table")
	apply := flag.Bool("apply", false, "write verified records")
	flag.Parse()
	if err := run(*target, *proof, *sha, *refs, *apply, *start, *firstID); err != nil {
		var cause *driver.MySQLError
		if errors.As(err, &cause) {
			fmt.Fprintln(os.Stderr, "MySQL error code:", cause.Number)
			if cause.Number == 1054 {
				fmt.Fprintln(os.Stderr, regexp.MustCompile("Unknown column '[a-zA-Z0-9_.]+'").FindString(cause.Message))
			}
		}
		fmt.Fprintf(os.Stderr, "Reconciliation stopped (%T); review the last completed batch. No destructive cleanup performed.\n", err)
		os.Exit(1)
	}
}
func run(target, path, checksum string, refs, apply bool, start string, firstID int) error {
	if !refs && (start != "" || firstID != 0) {
		return conflict
	}
	settings, err := godotenv.Read(target)
	if err != nil || settings["SQL_DSN"] == "" {
		return conflict
	}
	// Limit the lifetime of abandoned locks after a network disconnect. These
	// settings are per migration connection and do not change the API or server.
	cfg, err := driver.ParseDSN(settings["SQL_DSN"])
	if err != nil {
		return conflict
	}
	if cfg.Params == nil {
		cfg.Params = make(map[string]string)
	}
	cfg.Params["wait_timeout"] = "90"
	cfg.Params["innodb_lock_wait_timeout"] = "8"
	if err = os.Setenv("SQL_DSN", cfg.FormatDSN()); err != nil {
		return err
	}
	if err = model.InitWorkerDB(); err != nil {
		return err
	}
	db := model.DB.Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	pool, err := db.DB()
	if err != nil {
		return err
	}
	defer pool.Close()
	if refs {
		return model.ReconcileStorageReferences(db, apply, start, firstID, func(name string, n int) { fmt.Println("reviewed", name, n) })
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) > 32<<20 || hash(string(raw)) != checksum {
		return conflict
	}
	f, err := os.Stat(path)
	if err != nil || !f.Mode().IsRegular() || time.Since(f.ModTime()) > 24*time.Hour {
		return conflict
	}
	items, err := readProof(strings.NewReader(string(raw)))
	if err != nil {
		return err
	}
	inv := inventory{strings.TrimRight(settings["OSS_BASE_URL"], "/") + "/", strings.Trim(settings["OSS_PREFIX"], "/"), settings["OSS_ENDPOINT"], settings["OSS_BUCKET"], items}
	if inv.endpoint == "" || inv.bucket == "" || !strings.HasPrefix(inv.base, "https://") {
		return conflict
	}
	if _, ok := settings["OSS_PREFIX"]; !ok {
		inv.prefix = "easytv"
	}
	if inv.prefix != "" {
		inv.prefix += "/"
		inv.base += inv.prefix
	}
	var summary totals
	options := &sql.TxOptions{ReadOnly: !apply}
	var ids []int
	if err := db.Unscoped().Model(&model.Asset{}).Order("id").Pluck("id", &ids).Error; err != nil {
		return err
	}
	for i := 0; i < len(ids); i += 40 {
		err := db.Transaction(func(tx *gorm.DB) error {
			return inv.batch(tx, ids[i:min(i+40, len(ids))], apply, &summary)
		}, options)
		if err != nil {
			return err
		}
		if i%200 == 0 {
			fmt.Println("assets through", ids[min(i+40, len(ids))-1])
		}
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		var rows []model.Skill
		if err := locked(tx, apply).Select("id,cover_url").Where("user_id=0 AND status=1").Find(&rows).Error; err != nil {
			return err
		}
		var files []model.StorageFile
		for _, row := range rows {
			if obj, ok := inv.match(row.CoverUrl, ""); ok {
				files = append(files, obj)
				summary.Official++
			}
		}
		_, err := register(tx, files, apply)
		return err
	}, options)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(summary)
}
func locked(tx *gorm.DB, apply bool) *gorm.DB {
	if apply {
		return tx.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	return tx
}
func register(tx *gorm.DB, files []model.StorageFile, apply bool) (map[string]model.StorageFile, error) {
	out := map[string]model.StorageFile{}
	var ids, hashes []string
	for _, f := range files {
		if _, ok := out[f.ObjectIdentity]; !ok {
			out[f.ObjectIdentity] = f
			ids = append(ids, f.ObjectIdentity)
			hashes = append(hashes, f.URLHash)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	sort.Strings(ids)
	var existing []model.StorageFile
	if err := locked(tx, apply).Where("object_identity IN ? OR url_hash IN ?", ids, hashes).Order("id").Find(&existing).Error; err != nil {
		return nil, err
	}
	for _, old := range existing {
		next, ok := out[old.ObjectIdentity]
		if !ok || old.State != model.FileReady || old.Size != next.Size || old.Checksum != next.Checksum || old.URLHash != next.URLHash || old.Provider != next.Provider || old.StorageKey != next.StorageKey || old.Instance != next.Instance || old.Bucket != next.Bucket {
			return nil, conflict
		}
		out[old.ObjectIdentity] = old
	}
	if apply {
		var missing []model.StorageFile
		for _, id := range ids {
			if out[id].Id == 0 {
				missing = append(missing, out[id])
			}
		}
		if len(missing) > 0 {
			if err := tx.Create(&missing).Error; err != nil {
				return nil, err
			}
			for _, f := range missing {
				out[f.ObjectIdentity] = f
			}
		}
	}
	return out, nil
}
