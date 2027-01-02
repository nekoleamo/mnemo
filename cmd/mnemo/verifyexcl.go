package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 排除表的一键补：`bench verify` 报"真值不唯一/永久污染"时，人是知道该排哪个会话的
// （就是刚写文档、刚贴评测清单的那个），但此前得自己去库里去翻 id。
//
// 2026-12-01 本轮两次漏了污染会话（xling 3/39 真值不唯一、multi-pages 命中掉），
// 每次都是"发现数字不对 → 手查 → 加到排除表"的人工往返。现在 verify 直接把候选摆出来。

// excludeCandidates 一条脏查询里"真值之外"的会话（该加进排除表的那批）。
//
// 判据：真值是会话时，扣掉它自己（前缀匹配，排除表与 expect 都是半截 id 的写法）；
// 真值是笔记/页/文档或没有真值时，全部算候选（那类查询本来就不该出现在任何会话正文里）。
//
// truth（其它题的真值前缀）命中的候选一律不要 —— **这是今天的复发机制**：
// multi-pages 每题 5~8 条真值，A 题的脏候选完全可以是 B 题的真值，追加进去就是删真值
// （2026-12-10 实测：4 条真值被追进排除表，整套 R@8 上限锁在 0.955）。
// 第二个返回值是被拦的条数（给输出用，不能默默吞掉）。
func excludeCandidates(c VerifyCase, truth map[string]bool) ([]string, int) {
	var out []string
	blocked := 0
	expect := strings.ToLower(strings.TrimSpace(c.Expect))
	for _, sid := range c.Matched {
		s := strings.ToLower(sid)
		if expect != "" && !isPseudoSession(expect) && strings.HasPrefix(s, expect) {
			continue
		}
		if len(s) >= 8 && truth[s[:8]] {
			blocked++
			continue
		}
		out = append(out, sid)
	}
	return out, blocked
}

// sessionBriefLines 会话 id → 一行身份，按开始时间**新→旧**排列。
//
// 排序有讲究：最新那个通常是"刚刚在写文档/贴数字的会话"（本轮两次污染都是它），
// 排在最上面，人一眼就能确认要不要排掉。
func sessionBriefLines(db *store.DB, ids []string) []string {
	if db == nil || len(ids) == 0 {
		return nil
	}
	type row struct {
		id, project, title string
		at                 int64
	}
	byID := make(map[string]*row, len(ids))
	// 分批：SQLite 变量上限默认 999
	for i := 0; i < len(ids); i += 400 {
		j := i + 400
		if j > len(ids) {
			j = len(ids)
		}
		chunk := ids[i:j]
		ph := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for k := range chunk {
			ph[k] = "?" + strconv.Itoa(k+1)
			args[k] = chunk[k]
		}
		rows, err := db.R().Query(`SELECT id, COALESCE(project,''), COALESCE(title,''), started_at
			FROM sessions WHERE id IN (`+strings.Join(ph, ",")+`)`, args...)
		if err != nil {
			continue
		}
		for rows.Next() {
			r := &row{}
			if err := rows.Scan(&r.id, &r.project, &r.title, &r.at); err != nil {
				continue
			}
			byID[r.id] = r
		}
		rows.Close()
	}
	out := make([]struct {
		line string
		at   int64
	}, 0, len(ids))
	var rest []string // 库里查不到的 id（会话被删/soft delete）也要报，不能静默吞掉
	for _, id := range ids {
		r := byID[id]
		if r == nil {
			rest = append(rest, id)
			continue
		}
		line := shortID(r.id) + " · " + agoShort(r.at) + " · " + oneLine(r.project, 24)
		if t := oneLine(r.title, 40); t != "" {
			line += " · " + t
		}
		out = append(out, struct {
			line string
			at   int64
		}{line, r.at})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].at > out[j].at })
	lines := make([]string, 0, len(out)+len(rest))
	for _, o := range out {
		lines = append(lines, o.line)
	}
	return append(lines, rest...)
}

// appendExcludeFile 把会话 id 追加进排除表：先备份、只追加新 id、带一行出处。
//
// 为什么先备份：golden 集与排除表是评测口径的唯一记录，写坏了没法复原（与 --mark 同一考虑）。
func appendExcludeFile(path string, ids []string) ([]string, error) {
	existing := evalExcludes(path)
	have := func(sid string) bool {
		s := strings.ToLower(sid)
		for _, e := range existing {
			if e != "" && strings.HasPrefix(s, e) {
				return true
			}
		}
		return false
	}
	old, _ := os.ReadFile(path)
	var buf strings.Builder
	var added []string
	for _, sid := range ids {
		if sid == "" || have(sid) {
			continue
		}
		buf.WriteString(shortID(sid) + "  # bench verify " + time.Now().Format("2006-01-02") + "\n")
		added = append(added, sid)
	}
	if len(added) == 0 {
		return nil, nil
	}
	// 备份只在**确实要写**时做（2026-12-12 审查）：以前它在去重之前，一条也不追加
	// 的调用也会落一份 .bak-时分，白占最多历史证据的命名空间。
	if len(old) > 0 {
		// 备份带时分：滚动覆写的单个 .bak 会在一天内补两次时把上一次的证据冲掉。
		if _, err := writeBackup(path, old); err != nil {
			return nil, err
		}
	}
	// 表是人工编辑的：末尾没换行时直接追加会粘到最后一行上，两条一起失效
	// （前缀匹配依旧"看着正常"）。先补换行再追加。
	sep := ""
	if len(old) > 0 && old[len(old)-1] != '\n' {
		sep = "\n"
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	if _, err := f.WriteString(sep + buf.String()); err != nil {
		f.Close()
		return nil, err
	}
	return added, f.Close()
}

// ---- 排除表归档（a7，2026-12-10）----

// 背景：排除表不入库（含真实会话 id），于是"当时排了哪些"只能靠文件本身追溯。
// 表越攒越长，里面必然有"库里的这个会话早就不在了"的僵尸条目（已 forget / 被洗历史）。
// 这里只搬**查无此会话**的那种；软删（deleted_at 非空）只报不搬 —— 行还在、源文件
// 可能被游标重写回，搬走就是给下一次召回埋雷。

// excludeArchivePath 现役表 → 归档表：x.txt → x.archive.txt。
func excludeArchivePath(path string) string {
	base := strings.TrimSuffix(path, ".txt")
	if base == path {
		return path + ".archive.txt"
	}
	return base + ".archive.txt"
}

// requireGitIgnored 归档文件的硬前置：必须已被 .gitignore 覆盖。
//
// 2026-12-10 实测：.gitignore 只写了精确名 `bench/golden/exclude-sessions.txt`，
// `git check-ignore bench/golden/exclude-sessions.archive.txt` 返回 1（未被忽略）——
// 归档文件一建就会被 git 跟踪，把真实会话 id 提交进公开仓（2026-11-28 清洗移出的正是它）。
func requireGitIgnored(path string) error {
	cmd := exec.Command("git", "check-ignore", "-q", "--", path)
	cmd.Dir = filepath.Dir(path)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git check-ignore 未命中 %s（%v）", filepath.Base(path), err)
	}
	return nil
}

// excludeEntry 排除表的一行：id + 可选注释（section 头与空行不算条目）。
type excludeEntry struct {
	ID, Note string
}

// readExcludeEntries 带注释读排除表（evalExcludes 只留 id，归档要连原注一起搬）。
func readExcludeEntries(path string) ([]excludeEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []excludeEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		e := excludeEntry{ID: line}
		if i := strings.IndexAny(line, " \t"); i > 0 {
			e.ID = line[:i]
			e.Note = strings.TrimSpace(line[i:])
			e.Note = strings.TrimSpace(strings.TrimPrefix(e.Note, "#"))
		}
		out = append(out, e)
	}
	return out, sc.Err()
}

// classifyExcludes 每条前缀 → 活/软删/查无此会话（只有第三种是归档候选）。
func classifyExcludes(db *store.DB, ids []string) (live, soft, missing []string) {
	for _, id := range ids {
		var nLive, nSoft int64
		err := db.R().QueryRow(`SELECT
			COALESCE(SUM(CASE WHEN deleted_at IS NULL THEN 1 ELSE 0 END),0),
			COALESCE(SUM(CASE WHEN deleted_at IS NOT NULL THEN 1 ELSE 0 END),0)
			FROM sessions WHERE id LIKE ?1 || '%'`, id).Scan(&nLive, &nSoft)
		switch {
		case err != nil:
			live = append(live, id) // 查不了库就别动它：宁可不动，不可乱搬
		case nLive > 0:
			live = append(live, id)
		case nSoft > 0:
			soft = append(soft, id)
		default:
			missing = append(missing, id)
		}
	}
	return live, soft, missing
}

// archiveExcludes `bench verify --archive-excludes`：把僵尸条目搬进归档表。
//
// 默认 dry-run：只打印"将搬走 N 条 + id + 原注"，加 --apply 才写。
// 写前备份（带时分）；归档行自带上下文 —— 表不入库，git log 追不到历史口径，
// <id>  # 归档日期 · 原注=<原注> · 当期条目数=<N> 就是唯一线索。
func archiveExcludes(out io.Writer, db *store.DB, excludeFile string, apply, force bool) error {
	abs, err := filepath.Abs(excludeFile)
	if err != nil {
		return err
	}
	// 库路径必须打出来：用错 --db 时这张表**一条都匹配不到**，而下面的护栏与否决
	// 全靠人能一眼看到“刚才验的是哪个库”。
	fmt.Fprintf(out, "库：%s\n", db.Path())
	arch := excludeArchivePath(abs)
	if err := requireGitIgnored(arch); err != nil {
		return fmt.Errorf("拒绝归档：%s 未被 .gitignore 覆盖（%v）—— 先把规则扩成 `bench/golden/exclude-sessions*.txt*`，否则归档文件会被 git 跟踪、把真实会话 id 提交进公开仓", filepath.Base(arch), err)
	}
	entries, err := readExcludeEntries(abs)
	if err != nil {
		return fmt.Errorf("读排除表 %s: %w", excludeFile, err)
	}
	ids := make([]string, 0, len(entries))
	note := make(map[string]string, len(entries))
	for _, e := range entries {
		ids = append(ids, strings.ToLower(e.ID))
		note[strings.ToLower(e.ID)] = e.Note
	}
	live, soft, missing := classifyExcludes(db, ids)
	// 「表与本库无关」护栏：一条活/软删都匹配不到时，missing 全量是**指错库**的形状，
	// 不是真僵尸。以前无护栏，对着空库 --apply 会把整张现役表搬空（只剩分节头）。
	if len(ids) > 0 && len(live) == 0 && len(soft) == 0 && !force {
		return fmt.Errorf("拒绝归档：%d 条排除条目在库 %s 里一条都匹配不到 —— 多半是 --db 指错了库；确认这张表与本库无关，加 --force 再跑",
			len(ids), db.Path())
	}
	if len(soft) > 0 {
		fmt.Fprintf(out, "· 软删（行还在、源文件可能被游标重写回）%d 条：只报不搬\n", len(soft))
		for _, id := range soft {
			fmt.Fprintf(out, "    %s\n", shortSession(id))
		}
	}
	if len(missing) == 0 {
		fmt.Fprintf(out, "僵尸排除条目 0 条（%d 条现役全部能匹配到会话）\n", len(ids))
		return nil
	}
	fmt.Fprintf(out, "僵尸排除条目 %d 条（按前缀在当前库查无此会话）：\n", len(missing))
	for _, id := range missing {
		fmt.Fprintf(out, "    %s", shortSession(id))
		if n := note[id]; n != "" {
			fmt.Fprintf(out, "  # %s", n)
		}
		fmt.Fprintln(out)
	}
	if !apply {
		fmt.Fprintf(out, "\n（dry-run：没写任何文件。确认后加 --apply 搬到 %s）\n", filepath.Base(arch))
		return nil
	}
	// 从现役表里逐行删（保留分节头与其余注释原样，不重建文件）
	raw, err := os.ReadFile(abs)
	if err != nil {
		return err
	}
	bakName, err := writeBackup(abs, raw)
	if err != nil {
		return err
	}
	// 先写归档、再动现役表：反过来的话，归档写失败时那些条目在本表里已没了，
	// 只剩 .bak 能救（2026-12-12 审查）。
	//
	// 裁剪集合必须用 appendArchive **实际写入**的 id（2026-12-13 审查）：归档里已经有的
	// 条目这次不重写，但若照 missing 全量裁现役表，那些 id 就只剩归档里那一份；一旦
	// 去重判定误命中（例如分节里手写的说明行首 token 恰好是某 id 的前缀），条目就会
	// 两边都不在 —— 永久丢。
	written, err := appendArchive(arch, entries, missing, len(ids))
	if err != nil {
		return fmt.Errorf("写归档失败，现役表未改（数据原样）：%w", err)
	}
	move := make(map[string]bool, len(written))
	for _, id := range written {
		move[id] = true
	}
	// 从现役表里逐行删（保留分节头与其余注释原样，不重建文件）
	var kept []string
	for _, line := range strings.Split(string(raw), "\n") {
		t := strings.TrimSpace(line)
		low := strings.ToLower(t)
		if i := strings.IndexAny(low, " \t"); i > 0 {
			low = low[:i]
		}
		if t != "" && !strings.HasPrefix(t, "#") && move[low] {
			continue
		}
		kept = append(kept, line)
	}
	if err := os.WriteFile(abs, []byte(strings.TrimRight(strings.Join(kept, "\n"), "\n")+"\n"), 0o644); err != nil {
		return err
	}
	// 打印**实际写入的备份名**（writeBackup 重名时会加 -2/-3，重算时间字符串会指向
	// 一份别人刚才覆盖过的文件）。
	fmt.Fprintf(out, "已搬走 %d 条 → %s（现役 %d 条；现役表备份 %s）\n",
		len(written), filepath.Base(arch), len(ids)-len(written), filepath.Base(bakName))
	return nil
}

// writeBackup 写带时分的备份（.bak-YYYYmmdd-HHMM）并返回实际文件名。
//
// 为什么不用 os.WriteFile 直接写：备份名只到分钟，同一分钟内连跑两次（补排除表 + 归档，
// 或连着两次 --apply）会静默覆掉上一份，而那已是唯一的历史证据（表不入库）。
// O_EXCL 先占名再写：重名就加 -2 / -3，绝不覆写。
func writeBackup(path string, data []byte) (string, error) {
	base := path + ".bak-" + time.Now().Format("20060102-1504")
	name := base
	for i := 2; i < 100; i++ {
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			if _, werr := f.Write(data); werr != nil {
				f.Close()
				return "", werr
			}
			return name, f.Close()
		}
		if !os.IsExist(err) {
			return "", err
		}
		name = base + "-" + strconv.Itoa(i)
	}
	return "", fmt.Errorf("备份名冲突太多（%s-*）：先清一下旧备份", base)
}

// appendArchive 往归档表里追条目：按归档年份分节，节头幂等。
//
// 重建成"前言 + 各年分节"的规范形态（而不是就地插行）：文件很短，宁可重写也不要
// 在插入点附近打洞 —— 那份逻辑写错一次就会把历史条目吞掉。
func appendArchive(arch string, entries []excludeEntry, missing []string, total int) ([]string, error) {
	note := make(map[string]string, len(entries))
	for _, e := range entries {
		note[strings.ToLower(e.ID)] = e.Note
	}
	year := fmt.Sprintf("# --- %d ---", time.Now().Year())
	old, err := os.ReadFile(arch)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	pre := []string{
		"# 排除表归档：只收「当前库查无此会话」的僵尸条目（软删不算）。",
		"# 一行一条，行尾自带归档上下文；分节按**归档年份**。此文件不入库。",
	}
	sections := map[string][]string{}
	var head []string // 首个分节头之前的手写行：重建时必须原样保留（审查 low）
	cur := ""
	for _, ln := range strings.Split(string(old), "\n") {
		t := strings.TrimSpace(ln)
		if strings.HasPrefix(t, "# --- ") {
			cur = t
			if _, ok := sections[cur]; !ok {
				sections[cur] = nil
			}
			continue
		}
		if cur == "" {
			if t != "" && t != pre[0] && t != pre[1] {
				head = append(head, ln)
			}
			continue
		}
		if t == "" {
			continue // 空行不搬
		}
		sections[cur] = append(sections[cur], ln)
	}
	day := time.Now().Format("2006-01-02")
	// 去重（2026-12-12 审查）：归档行首是 shortSession(id)。重跑/重试会把同一批 id
	// 再写一遍，历史表就开始长重复行。按前缀认（归档里存的就是短 id）。
	//
	// 只收 **id 形状** 的行首（2026-12-13 审查）：以前任何行首 token 都收，分节里夹一句
	// 手写说明（`01gone00 说明：…` 尚可，但 `01gone00xx`）就可能把同前缀的真条目误判成
	// 已归档，调用方旧代码又把它从现役表删掉 —— 两边都不在。
	archived := make(map[string]struct{}, len(sections))
	for _, ls := range sections {
		for _, ln := range ls {
			if f := strings.Fields(ln); len(f) > 0 && isShortSessionID(f[0]) {
				archived[strings.ToLower(f[0])] = struct{}{}
			}
		}
	}
	var written []string
	for _, id := range missing {
		short := shortSession(id)
		if short == "" {
			// 净化后为空（全是空白/控制符/分隔符）的 id 无法表达成归档行，跳过避免每轮重写空行。
			continue
		}
		// 归档行存的是 shortSession(id)（retrieve.ShortID 的唯一口径，可能非 hex），
		// 按同一口径算出的短 id 精确比对：手写说明 token（如 `2026-11`）不会误伤同前缀 id。
		if _, dup := archived[strings.ToLower(short)]; dup {
			continue
		}
		// 历史行是旧口径（先截 8 字节再剔控制符）产物：两种短 id 都认，避免旧行重复追加。
		if _, dup := archived[strings.ToLower(legacyShortSession(id))]; dup {
			continue
		}
		written = append(written, id)
	}
	remain := total - len(written)
	for _, id := range written {
		ctx := "归档 " + day + " · 当期条目数=" + strconv.Itoa(remain)
		if n := note[id]; n != "" {
			ctx = "归档 " + day + " · 原注=" + n + " · 当期条目数=" + strconv.Itoa(remain)
		}
		sections[year] = append(sections[year], shortSession(id)+"  # "+ctx)
	}
	years := make([]string, 0, len(sections))
	for y := range sections {
		years = append(years, y)
	}
	sort.Strings(years) // "# --- 2025 ---" < "# --- 2026 ---"：零填充年份的字典序即时间序
	var b strings.Builder
	b.WriteString(strings.Join(pre, "\n") + "\n")
	for _, ln := range head {
		b.WriteString(ln + "\n")
	}
	for _, y := range years {
		b.WriteString("\n" + y + "\n")
		for _, ln := range sections[y] {
			b.WriteString(ln + "\n")
		}
	}
	// 归档表是唯一的历史记录（不入库）：重写前先留备份，再 tmp+fsync+rename ——
	// 直接 os.WriteFile 中途被打断会留下半截表；只 rename 不 fsync 时掉电可能让
	// rename 先生效、内容还没落盘，历史条目就永久丢了（2026-12-13 审查）。
	if len(old) > 0 {
		if _, berr := writeBackup(arch, old); berr != nil {
			return nil, berr
		}
	}
	// tmp 名带 pid：两个进程同时归档时不互踩（重名会让一方把另一方的半成品 rename 走）。
	tmp := arch + ".tmp-" + strconv.Itoa(os.Getpid())
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, err
	}
	if _, err := f.WriteString(b.String()); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return nil, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return nil, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	if err := os.Rename(tmp, arch); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	return written, nil
}

// isShortSessionID 归档表行首 token 像不像 shortSession(id)（retrieve.ShortID 输出）：
// 任意非空白 token、字节长度 1~8（阈值 = ShortID 的字节上限；非 hex id、伪 id `note:` 都合法）。
// 去重时再按 shortSession(id) 精确比对，手写说明行（如 `2026-11`）不会挡住同前缀真条目。
func isShortSessionID(tok string) bool {
	return tok != "" && len(tok) <= 8
}

// legacyShortSession 旧版 shortSession 口径（先截前 8 字节再剔 ASCII 控制符），
// 只用于认历史归档行，避免旧口径写下的行在新口径下被当成「未归档」重复追加。
func legacyShortSession(id string) string {
	if len(id) > 8 {
		id = id[:8]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, id)
}
