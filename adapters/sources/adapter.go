package sources

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/nekoleamo/mnemo/internal/capture"
	"github.com/nekoleamo/mnemo/internal/store"
)

// batchSize 每批事件条数上限。
const batchSize = 500

// batchBytes 每批事件的文本字节上限：单条 tool 输出可达数 MB，
// 只按条数攒批会让内存峰值随最大输出线性膨胀（实测峰值 287MB → 加字节闸后降一个量级）。
const batchBytes = 2 << 20

// FileCursor / Cursor 复用 capture 的游标定义（各源同一套落库格式）。
type FileCursor = capture.FileCursor

// Cursor 整源游标。
type Cursor = capture.Cursor

// Sink 适配器的输出端（*store.DB 满足）。
type Sink interface {
	UpsertSession(store.SessionRow) error
	InsertEvents([]store.EventRow) (int, error)
	MaxTurnIdx(sessionID string) (int, error)
}

// Adapter 用一个 yaml 声明去扫会话根目录。
type Adapter struct {
	Spec Spec
	Root string // 空 = 用 Spec.RootDir()
}

// Stats 一次索引的统计（与 index/maintain 的口径一致）。
type Stats struct {
	Files     int
	Pruned    int // 游标里被清掉的"已不存在"的文件数
	Skipped   int
	Sessions  int
	Events    int
	BytesRead int64
	BadLines  int
}

func (a Adapter) root() string {
	if a.Root != "" {
		return a.Root
	}
	return a.Spec.RootDir()
}

// ListFiles 列出根目录下所有会话文件（含子目录）。
func (a Adapter) ListFiles() ([]string, error) {
	var files []string
	err := filepath.WalkDir(a.root(), func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(p, a.Spec.Suffix) {
			return nil
		}
		files = append(files, p)
		return nil
	})
	return files, err
}

// Index 增量索引全部文件。游标由调用方读出/写回（store 侧负责落库）。
func (a Adapter) Index(sink Sink, cur *Cursor) (Stats, error) {
	cur.Ensure()
	files, err := a.ListFiles()
	if err != nil {
		return Stats{}, err
	}
	var st Stats
	// 清掉游标里已不存在的文件：源的会话被归档/清过之后，游标会留一条永远好不了的
	// 记录，doctor 就会一直报"游标里有 N 个文件已不存在"（那是告警疲劳的起点）。
	// 只清游标，不动库里的事件 —— 文件没了不等于历史该忘（那是 forget 的事）。
	alive := make(map[string]struct{}, len(files))
	for _, path := range files {
		alive[path] = struct{}{}
	}
	for path := range cur.Files {
		if _, ok := alive[path]; !ok {
			delete(cur.Files, path)
			st.Pruned++
		}
	}
	for _, path := range files {
		st.Files++
		fs, err := os.Stat(path)
		if err != nil {
			return st, err
		}
		prev, seen := cur.Files[path]
		if seen && !capture.Fresh(path, fs, prev) {
			st.Skipped++
			continue
		}
		fcs, fst, err := a.indexFile(path, sink, prev)
		if err != nil {
			return st, fmt.Errorf("%s: %w", path, err)
		}
		cur.Files[path] = fcs
		st.Sessions++
		st.Events += fst.events
		st.BytesRead += fst.read
		st.BadLines += fst.bad
	}
	return st, nil
}

type fileStats struct {
	events int
	read   int64
	bad    int
}

func (a Adapter) indexFile(path string, sink Sink, cur FileCursor) (FileCursor, fileStats, error) {
	var fst fileStats
	sessionID, srow := a.readHeader(path)
	srow.ID = sessionID
	srow.SourceID = a.Spec.ID
	srow.Harness = a.Spec.Harness
	if srow.StartedAt == 0 {
		srow.StartedAt = store.NowMS()
	}
	if err := sink.UpsertSession(srow); err != nil {
		return cur, fst, err
	}
	startTurn, err := sink.MaxTurnIdx(sessionID)
	if err != nil {
		return cur, fst, err
	}

	offset := cur.Offset
	if offset < 0 {
		offset = 0
	}
	turn := startTurn
	ring := newTailRing(8) // tail8：用最后几条消息的 ts 当 ended_at
	var lastTS int64
	var title string
	var events []store.EventRow
	var batchLen int

	flush := func() error {
		if len(events) == 0 {
			return nil
		}
		n, err := sink.InsertEvents(events)
		if err != nil {
			return err
		}
		fst.events += n
		events = events[:0]
		batchLen = 0
		return nil
	}

	fcs, read, err := capture.Stream(path, offset, func(line []byte) error {
		rows, ts, eligible, bad := a.Spec.decodeLine(line, sessionID, &turn)
		if bad {
			fst.bad++
		}
		if eligible {
			if a.Spec.EndedAt == "tail8" {
				ring.push(ts)
			} else if ts > lastTS {
				lastTS = ts
			}
		}
		if title == "" {
			for _, ev := range rows {
				if ev.Role == "user" && ev.Kind == "turn" {
					title = titleOf(ev.Text)
					break
				}
			}
		}
		for _, ev := range rows {
			batchLen += len(ev.Text)
		}
		events = append(events, rows...)
		if len(events) >= batchSize || batchLen >= batchBytes {
			return flush()
		}
		return nil
	})
	fst.read += read
	if err != nil {
		return cur, fst, err
	}
	if err := flush(); err != nil {
		return cur, fst, err
	}

	if a.Spec.EndedAt == "tail8" {
		srow.EndedAt = ring.max()
	} else {
		srow.EndedAt = lastTS
	}
	srow.Turns = turn
	srow.Title = title
	if err := sink.UpsertSession(srow); err != nil {
		return cur, fst, err
	}
	return fcs, fst, nil
}

// readHeader 从第 0 行取会话元信息（增量续读会错过它，所以每次只读一行）。
func (a Adapter) readHeader(path string) (string, store.SessionRow) {
	var row store.SessionRow
	line, err := capture.FirstLine(path)
	if err != nil {
		return filepath.Base(path), row
	}
	var root map[string]any
	_ = json.Unmarshal(line, &root)

	// require 不满足 = 这不是一份带会话头的文件（pi 的 session 行、codex 的 session_meta）
	hasHeader := true
	for k, want := range a.Spec.Session.Require {
		if firstStr(root, []string{k}) != want {
			hasHeader = false
			break
		}
	}
	id := firstStr(root, a.Spec.Session.ID)
	if id == "" && a.Spec.Session.FilenameID != "" {
		if m := a.Spec.filenameRe().FindStringSubmatch(filepath.Base(path)); m != nil {
			id = m[1]
		}
	}
	if id == "" {
		id = strings.TrimSuffix(filepath.Base(path), a.Spec.Suffix)
	}
	if hasHeader {
		row.StartedAt = firstTS(root, a.Spec.Session.StartedAt)
		row.Cwd = firstStr(root, a.Spec.Session.Cwd)
		row.Project = row.Cwd
	}
	if row.Project == "" {
		row.Project = filepath.Dir(path)
	}
	return id, row
}

// tailRing 只记最近若干条消息的 timestamp，用于估算 ended_at（pi 的口径）。
type tailRing struct {
	buf []int64
	i   int
}

func newTailRing(n int) *tailRing { return &tailRing{buf: make([]int64, 0, n)} }

func (t *tailRing) push(ts int64) {
	if ts <= 0 {
		return
	}
	if len(t.buf) < cap(t.buf) {
		t.buf = append(t.buf, ts)
		return
	}
	t.buf[t.i] = ts
	t.i = (t.i + 1) % cap(t.buf)
}

func (t *tailRing) max() int64 {
	var m int64
	for _, v := range t.buf {
		if v > m {
			m = v
		}
	}
	return m
}
