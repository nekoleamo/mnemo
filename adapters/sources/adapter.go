package sources

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/klauspost/compress/zstd"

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
	// BadFiles / BadPaths：单个文件读取失败（损坏/截断 zstd、解压超限、单行超限等）
	// 被跳过，不中断整源索引；游标不动，下一轮会重试。BadPaths 是 "路径: 原因" 摘要。
	BadFiles int
	BadPaths []string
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
		if d.IsDir() {
			if a.excluded(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, a.Spec.Suffix) {
			return nil
		}
		files = append(files, p)
		return nil
	})
	return files, err
}

// excluded 这个目录名是否在 source 的 exclude 名单里（整枝跳过）。
func (a Adapter) excluded(name string) bool {
	for _, e := range a.Spec.Exclude {
		if name == strings.TrimSpace(e) {
			return true
		}
	}
	return false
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
			// 单文件 stat 失败也只跳过它：一个坏文件不该挡住整源的增量索引。
			st.BadFiles++
			st.BadPaths = append(st.BadPaths, fmt.Sprintf("%s: %v", path, err))
			continue
		}
		prev, seen := cur.Files[path]
		if seen && !capture.Fresh(path, fs, prev) {
			st.Skipped++
			continue
		}
		fcs, fst, err := a.indexFile(path, sink, prev)
		if err != nil {
			// 单文件读失败（损坏/截断 zstd、解压超限、单行超限等）不再 return：
			// 跳过该文件（游标不动、下一轮重试），继续索引剩余文件，收尾由 BadPaths 汇总。
			st.BadFiles++
			st.BadPaths = append(st.BadPaths, fmt.Sprintf("%s: %v", path, err))
			continue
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

// streamFile 按源的压缩方式逐行读（无压缩走 capture.Stream 的字节偏移增量游标）。
//
// zstd 流不能按字节偏移续读：游标记成「Offset=Size=文件长度」，文件大小变了整份重读 ——
// 重复事件由 (session_id, hash) 唯一索引去重，所以重读是幂等的。
func (a Adapter) streamFile(path string, offset int64, fn capture.LineFunc) (FileCursor, int64, error) {
	if a.Spec.Compression == "" {
		return capture.Stream(path, offset, fn)
	}
	return streamZstd(path, fn)
}

// zstdMaxTotal 单份 zstd 解压后的总字节上限（防解压炸弹：压缩比可达上千倍，几 MB 的
// 畸形/被替换文件能膨胀到 GB 级）。512 MB 远大于正常会话（实测 dsh 单文件解压后 < 20 MB）。
const zstdMaxTotal = 512 << 20

// readLineBounded 从 rd 读一行（**含行尾**，去行尾由调用方 capture.TrimEOL 做）。
//
// 逐块累积、**每块**都查上限（口径同 capture.Stream）：ReadBytes 会先把整行读进内存再
// 比 MaxLine —— 一条 GB 级无换行的行先耗尽内存，守卫形同虚设（2026-12-31 审查，
// unbounded-line-buffer / readbytes-maxline-zstd）。返回 eof=true 表示这行之后已到流尾。
func readLineBounded(rd *bufio.Reader, max int) (line []byte, eof bool, err error) {
	for {
		chunk, rerr := rd.ReadSlice('\n')
		if len(line)+len(chunk) > max {
			return nil, false, fmt.Errorf("单行超过 %d 字节", max)
		}
		line = append(line, chunk...)
		if errors.Is(rerr, bufio.ErrBufferFull) {
			continue // 缓冲满了但行没完：已攒进 line，继续读本行剩余部分
		}
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return nil, false, rerr
		}
		return line, errors.Is(rerr, io.EOF), nil
	}
}

// streamZstd 整文件流式解压后逐行喂 fn（行尾换行/回车剥离口径与 capture.Stream 一致）。
func streamZstd(path string, fn capture.LineFunc) (FileCursor, int64, error) {
	return streamZstdLimit(path, fn, zstdMaxTotal)
}

// streamZstdLimit 同 streamZstd，但解压总字节上限可传（负例测试用；生产恒走 zstdMaxTotal）。
func streamZstdLimit(path string, fn capture.LineFunc, maxTotal int64) (FileCursor, int64, error) {
	// 游标尺寸**读之前**取（cursor-race，2026-12-31 审查）：读完之后再 stat 会把「读窗口内
	// 追加的字节」一起标成已验证，若文件此后不再变化，那些事件永远不会被索引。读前取尺寸
	// 后，追加会让磁盘 Size 超过落库游标 → 下次 capture.Fresh 判为要重读整份
	// （重复事件由 (session_id, hash) 唯一索引去重，整份重读幂等）。
	fs, err := os.Stat(path)
	if err != nil {
		return FileCursor{}, 0, err
	}
	f, err := os.Open(path)
	if err != nil {
		return FileCursor{}, 0, err
	}
	defer f.Close()
	zr, err := zstd.NewReader(f)
	if err != nil {
		return FileCursor{}, 0, err
	}
	defer zr.Close()
	rd := bufio.NewReaderSize(zr, 1<<20)
	var read int64
	for {
		line, eof, rerr := readLineBounded(rd, capture.MaxLine)
		if rerr != nil {
			return FileCursor{}, read, rerr
		}
		read += int64(len(line))
		if read > maxTotal {
			return FileCursor{}, read, fmt.Errorf("解压后超过 %d 字节", maxTotal)
		}
		if l := capture.TrimEOL(line); len(l) > 0 {
			if e := fn(l); e != nil {
				return FileCursor{}, read, e
			}
		}
		if eof {
			break
		}
	}
	return FileCursor{Offset: fs.Size(), Size: fs.Size()}, read, nil
}

// firstLine 读文件第一行（无压缩走 capture.FirstLine；zstd 先解压再取一行）。
//
// 首行同样受 MaxLine 约束（逐块读、超限即断）：以前 ReadBytes 会把一整条无换行的
// 超长首行先吃进内存（2026-12-31 审查）。
func (a Adapter) firstLine(path string) ([]byte, error) {
	if a.Spec.Compression == "" {
		return capture.FirstLine(path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	zr, err := zstd.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	rd := bufio.NewReaderSize(zr, 256<<10)
	line, _, rerr := readLineBounded(rd, capture.MaxLine)
	if rerr != nil {
		return nil, rerr
	}
	return capture.TrimEOL(line), nil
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
	var title titlePicker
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

	fcs, read, err := a.streamFile(path, offset, func(line []byte) error {
		rows, ts, eligible, bad := a.Spec.decodeLineRule(line, sessionID, &turn)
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
		for _, ev := range rows {
			if ev.Role == "user" && ev.Kind == "turn" {
				title.Add(ev.Text)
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
	srow.Title = title.Title()
	if err := sink.UpsertSession(srow); err != nil {
		return cur, fst, err
	}
	return fcs, fst, nil
}

// HeaderStats 一次"重读头行"的结果。
type HeaderStats struct {
	Files      int
	WithParent int
}

// RefreshHeaders 重读已索引文件的第 0 行，把**后来才加上的派生列**补回去（目前是 parent_id）。
//
// 为什么必须是单独一步（2026-12-07 审查 high）：Index 只在 capture.Fresh（size/offset 变了）
// 时调 readHeader，而 schema v22 加 parent_id 不重置游标 —— 已入库的老文件 offset==size，
// 永远走不到 readHeader，于是"subagent 挂回父会话"在存量库上不成立（实测：pi 源 616 条会话
// 只有 5 条有 parent_id，磁盘上 26 个带 parentSession 头的文件里 21 条对不上）。
//
// 只读头行、不碰事件、不写游标（offset 保持不变）：跑多少遍都安全，几百个文件是毫秒级。
// 只回写"头里有父边"的文件：没父边的本来就不用改，而拿空头去 Upsert 会凭空造假会话。
func (a Adapter) RefreshHeaders(sink Sink) (HeaderStats, error) {
	files, err := a.ListFiles()
	if err != nil {
		return HeaderStats{}, err
	}
	var st HeaderStats
	st.Files = len(files)
	for _, path := range files {
		id, row := a.readHeader(path)
		if row.ParentID == "" {
			continue
		}
		row.ID = id
		row.SourceID = a.Spec.ID
		row.Harness = a.Spec.Harness
		if row.StartedAt == 0 {
			row.StartedAt = store.NowMS()
		}
		if err := sink.UpsertSession(row); err != nil {
			return st, err
		}
		st.WithParent++
	}
	return st, nil
}

// readHeader 从第 0 行取会话元信息（增量续读会错过它，所以每次只读一行）。
func (a Adapter) readHeader(path string) (string, store.SessionRow) {
	var row store.SessionRow
	line, err := a.firstLine(path)
	if err != nil {
		return filepath.Base(path), row
	}
	var root map[string]any
	_ = json.Unmarshal(line, &root)

	// require 不满足 = 这不是一份带会话头的文件（pi 的 session 行、codex 的 session_meta）。
	// 比较走 requireMatch：布尔字段归一化（JSON true ↔ "true"），只认字符串的 firstStr 比不中。
	hasHeader := requireMatch(root, a.Spec.Session.Require)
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
		row.ParentID = parentIDOf(root, a.Spec)
	}
	if row.Project == "" {
		row.Project = filepath.Dir(path)
	}
	return id, row
}

// parentIDOf 从会话头取父会话 id。
//
// 两种来源都要认（`session.parent: [parentSession]`）：
//   - 父会话**文件路径**（pi 的形状）：basename 里的 uuid 才是 id，用 filename_id 的正则抠；
//   - 直接写 id（别的 harness / 以后换形状）：没有路径分隔符就原样用。
//
// 抠不出来就当没有 —— 宁可 parent_id 为空（doctor 会报覆盖率），也不要写一个对不上的 id：
// 一个错的父边会把"沿链证据"接到别的主题上去，比没有边更糟。
func parentIDOf(root map[string]any, spec Spec) string {
	v := firstStr(root, spec.Session.Parent)
	if v == "" {
		return ""
	}
	if !strings.ContainsAny(v, "/\\") {
		return v
	}
	// 先去掉后缀再匹配：pi.yaml 的 filename_id 以 `$` 锚定，带 `.jsonl` 的 basename
	// 永远比不上，主匹配路径会静默失效、一律落到下面的 uuidAnywhere 启发式。
	base := strings.TrimSuffix(filepath.Base(v), spec.Suffix)
	if spec.Session.FilenameID != "" {
		if m := spec.filenameRe().FindStringSubmatch(base); m != nil {
			return m[1]
		}
	}
	// 路径里**没有** uuid 文件名的情况（wf 的子会话就是这样：日志在
	// `…/<父会话 uuid>/<runId>/run-0/session.jsonl`，uuid 是目录名不是文件名）。
	// 取路径里**第一个** uuid：pi 的目录顺序是「父会话 → runId → run-0」，
	// 第一个正好是父会话；取最后一个会拿到 runId，那是另一条边的名字。
	if m := uuidAnywhere.FindStringSubmatch(v); m != nil {
		return m[1]
	}
	return "" // 是路径但比不上任何 id 形状：不猜
}

// uuidAnywhere 路径里任意位置的 uuid（wf 子会话的父边靠它，见 parentIDOf）。
var uuidAnywhere = regexp.MustCompile(`([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})`)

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
