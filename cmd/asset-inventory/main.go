// asset-inventory 只核对本地脱敏清单。不初始化应用、数据库或存储客户端。
package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"
)

type options struct {
	files    [3]string
	parts    int
	complete bool
}

const (
	assets = iota
	refs
	objects
)

var kinds = [...]string{"assets", "refs", "objects"}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("asset-inventory", flag.ContinueOnError)
	// 禁止 flag 和文件系统错误回显路径、输入或参数值。
	fs.SetOutput(io.Discard)
	var opts options
	for i, k := range kinds {
		fs.StringVar(&opts.files[i], k, "", "")
	}
	fs.IntVar(&opts.parts, "parts", 1, "")
	fs.BoolVar(&opts.complete, "complete", false, "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || opts.parts < 1 || opts.parts > 4096 {
		return errors.New("usage: asset-inventory -assets FILE -refs FILE -objects FILE [-parts 1..4096] [-complete]")
	}
	var infos [3]os.FileInfo
	for i, path := range opts.files {
		if path == "" || strings.Contains(path, "://") || strings.HasPrefix(strings.ReplaceAll(path, "\\", "/"), "//") {
			return fmt.Errorf("%s: expected local regular file", kinds[i])
		}
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("%s: expected local regular file", kinds[i])
		}
		for j := 0; j < i; j++ {
			if os.SameFile(info, infos[j]) {
				return errors.New("expected three distinct manifests")
			}
		}
		infos[i] = info
	}
	report, err := inventory(opts, func(path string) (io.ReadCloser, error) { return os.Open(path) })
	if err != nil {
		return err
	}
	if json.NewEncoder(out).Encode(report) != nil {
		return errors.New("cannot write report")
	}
	return nil
}

// 每次只保留一个分片。对原始字节复核，避免把不同导出批次合并为一个报告。
func inventory(opts options, openFile func(string) (io.ReadCloser, error)) (*report, error) {
	r := newReport(opts.complete)
	var sums [3]digest
	for part := 0; part < opts.parts; part++ {
		p := newPartition(part, opts.parts)
		for i, path := range opts.files {
			f, err := openFile(path)
			if err != nil {
				return nil, fmt.Errorf("%s: cannot read manifest", kinds[i])
			}
			sum, err := scan(f, i, p, r)
			f.Close()
			if err != nil {
				return nil, err
			}
			if part != 0 && sum != sums[i] {
				return nil, fmt.Errorf("%s: manifest changed during scan", kinds[i])
			}
			sums[i] = sum
		}
		p.finish(r)
	}
	r.ReviewEnabled = opts.complete && r.Unresolved == 0 && r.Rows["objects"] > 0
	if !r.ReviewEnabled {
		r.Review = counter{}
	}
	return r, nil
}

func scan(in io.Reader, kind int, p *partition, r *report) (digest, error) {
	h := sha256.New()
	scanner := bufio.NewScanner(io.TeeReader(in, h))
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	var line int
	for scanner.Scan() {
		line++
		raw := scanner.Bytes()
		if line == 1 {
			raw = bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf})
		}
		item, ok := decode(raw)
		if !ok || !validState(kind, item.State) {
			return digest{}, fmt.Errorf("%s line %d: invalid or unsupported record", kinds[kind], line)
		}
		if p.index == 0 {
			r.Rows[kinds[kind]]++
		}
		if !p.add(item, kind, line, r) {
			return digest{}, errors.New("partition too large: increase -parts or check key skew")
		}
	}
	if scanner.Err() != nil {
		return digest{}, fmt.Errorf("%s line %d: read failure or line too long", kinds[kind], line+1)
	}
	var sum digest
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

// 只接受指定的扁平字段，拒绝重复字段和大小写变体，避免后一个字段覆盖保护标记。
func decode(raw []byte) (row, bool) {
	var item row
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return item, false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	first, _ := d.Token()
	if first != json.Delim('{') {
		return item, false
	}
	seen := map[string]bool{}
	for d.More() {
		key, err := d.Token()
		k, ok := key.(string)
		if err != nil || !ok || seen[k] {
			return item, false
		}
		seen[k] = true
		var dst any
		switch k {
		case "instance":
			dst = &item.Instance
		case "bucket":
			dst = &item.Bucket
		case "key":
			dst = &item.Key
		case "version":
			dst = &item.Version
		case "authorization":
			dst = &item.Authorization
		case "state":
			dst = &item.State
		case "shared":
			dst = &item.Shared
		case "protected":
			dst = &item.Protected
		case "retention_elapsed":
			dst = &item.Expired
		case "size":
			dst = &item.Size
		case "checksum":
			dst = &item.Checksum
		default:
			return item, false
		}
		// null 不是显式的 false。
		var value json.RawMessage
		if d.Decode(&value) != nil || bytes.Equal(value, []byte("null")) || json.Unmarshal(value, dst) != nil {
			return item, false
		}
	}
	return item, item.Size == nil || *item.Size >= 0
}
