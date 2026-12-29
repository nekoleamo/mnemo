package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// MNEMO_ARCHIVE_DAYS / KEEP 的默认值：只归档很久以前的失效结论，最近的留着人工复查。
// 非法值不再静默改写成默认值：解析失败或越界返回错误（status 的 int 包装只把
// 越界值交给 store.ArchiveCandidates 报错，不在这里回落）。
func envIntChecked(key string, def int) (int, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s 不是合法整数：%q", key, v)
	}
	return n, nil
}

func archiveDaysChecked() (int, error) {
	n, err := envIntChecked("MNEMO_ARCHIVE_DAYS", 180)
	if err != nil {
		return 0, err
	}
	if n < 1 {
		return 0, fmt.Errorf("MNEMO_ARCHIVE_DAYS 必须 >= 1，拿到 %d", n)
	}
	return n, nil
}

func archiveKeepChecked() (int, error) {
	n, err := envIntChecked("MNEMO_ARCHIVE_KEEP", 50)
	if err != nil {
		return 0, err
	}
	if n < 0 {
		return 0, fmt.Errorf("MNEMO_ARCHIVE_KEEP 必须 >= 0，拿到 %d", n)
	}
	return n, nil
}

// archiveParams 归档参数（MNEMO_ARCHIVE_DAYS / MNEMO_ARCHIVE_KEEP）：非法值原样报错，
// 不再回越界哨兵让调用方把非法值静默当成「没有候选」。
func archiveParams() (days, keep int, err error) {
	if days, err = archiveDaysChecked(); err != nil {
		return 0, 0, err
	}
	if keep, err = archiveKeepChecked(); err != nil {
		return 0, 0, err
	}
	return days, keep, nil
}

// archiveRels 归档文件里跟在笔记行后面的「声明边」行（判别键 rels_of）。
//
// 为什么边要进归档文件：--apply 走 DeleteNote 会把这批笔记的 declared 边全标 stale=1
// （连 StaleNoteRels 明确保留的 supersedes 溯源边也标），归档文件只存 Note 的话
// --restore 之后边还是 stale=1、`note rels` 永久显示 ×（2026-12-27 审查）。
// 笔记正文那行仍是 store.Note（旧归档文件照样能 --restore），边单独一行、只在该笔记
// 有 declared 边时写。
type archiveRels struct {
	NoteID int64           `json:"rels_of"`
	Rels   []store.NoteRel `json:"rels"`
}

// archiveSuperseded 归档时临时解除的引用：主表里保留下来的笔记 NoteID 的
// superseded_by 指向了被归档的笔记 SupersededBy。notes.superseded_by 有外键
// REFERENCES notes(id)，不先解除 DeleteNote 会报 FOREIGN KEY constraint failed；
// 解除前记进归档文件，--restore 时按 idMap 映射后接回去。
type archiveSuperseded struct {
	NoteID       int64 `json:"superseded_ref_of"`
	SupersededBy int64 `json:"superseded_by"`
}

// archiveRefIdent 引用目标身份表：旧 id → 该行正文 sha256。
// 归档时记下恢复阶段要按旧 id 引用的行（保留笔记、被归档笔记的 superseded_by 外部目标、
// 声明边里不在本批的端点），--restore 写库前先比对：行已不是归档时那条（被删后 id
// 被新笔记占用）就跳过并计数，不把引用静默指到无关笔记上。
//
// 旧归档文件没有这一行：无法验证身份，恢复时跳过并计数（宁缺勿错）。
type archiveRefIdent struct {
	Refs map[int64]string `json:"ref_text_sha256"`
}

// archiveChecksum 归档文件末尾的校验行：sha256 覆盖它之前的所有内容行（不含本行）。
// 用途是发现意外损坏/截断/局部改动（不一致、或校验行不在末尾都直接拒绝恢复）；
// 无密钥且校验行与被校验内容同文件，挡不住能改写整个文件并重算校验的主动伪造——
// 信任边界与数据库文件同级。没有本行的旧归档文件默认拒绝，需 --allow-legacy 显式放行。
type archiveChecksum struct {
	SHA256 string `json:"sha256_of_previous"`
}

// sha256Hex 正文指纹：只用于身份比对（归档/恢复同口径，都是原始 Text）。
func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// archiveRelKey 声明边去重键：两端都在同一批归档里时 NoteRels 会各回一份。
type archiveRelKey struct {
	SRC, DST int64
	Kind     string
}

// archiveCmd 体积归档（P7）：把过期的失效结论（rejected/superseded）搬出主表，
// 原始 events / sessions / facts 一律不动；默认 dry-run，可恢复到原表。
func archiveCmd() *cobra.Command {
	var dbPath, restore string
	var apply, jsonOut, allowLegacy bool
	var days, keep int
	c := &cobra.Command{
		Use:   "archive",
		Short: "体积归档：把过期失效结论搬出主表（默认 dry-run；可 --restore 恢复）",
		Long: `体积归档（P7）：

  候选 = state 为 rejected / superseded、updated_at 早于 MNEMO_ARCHIVE_DAYS（默认 180）
         的笔记，保留最近 MNEMO_ARCHIVE_KEEP（默认 50）条不动。
  默认 dry-run：只报告库体积、候选条数与预计回收字节，不写库。
  --apply      把候选写成 <库目录>/archive/notes-<时间>.jsonl 并从主表删除（可恢复）。
  --restore f  把归档文件里的笔记写回（尽量保留原 id；声明边按归档时的原值一并还原）。
               归档文件末尾带 sha256 校验行，--restore 先整文件校验再写库（防损坏/局部改动，
               不防能同时改写文件的主动伪造）；无校验行的旧归档文件默认拒绝，
               确认来源可信后加 --allow-legacy 显式放行。

**原始 events / sessions / facts 不动** —— 归档只针对结论层里已失效的笔记。`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()

			if restore != "" {
				textOut := out
				if jsonOut {
					textOut = io.Discard // JSON 模式只出结构化结果，人读文案不接在 JSON 前面
				}
				res, err := restoreArchive(db, textOut, restore, allowLegacy)
				if err != nil {
					return err
				}
				if jsonOut {
					enc := json.NewEncoder(out)
					enc.SetIndent("", "  ")
					return enc.Encode(res)
				}
				return nil
			}

			if !cmd.Flags().Changed("days") {
				d, err := archiveDaysChecked()
				if err != nil {
					return err
				}
				days = d
			} else if days < 1 {
				return fmt.Errorf("--days 必须 >= 1，拿到 %d", days)
			}
			if !cmd.Flags().Changed("keep") {
				k, err := archiveKeepChecked()
				if err != nil {
					return err
				}
				keep = k
			} else if keep < 0 {
				return fmt.Errorf("--keep 必须 >= 0，拿到 %d", keep)
			}
			cands, err := db.ArchiveCandidates(days, keep)
			if err != nil {
				return err
			}
			size, _, _ := db.Stat()
			var reclaim int
			for _, n := range cands {
				reclaim += len(n.Text) + 256
			}

			// --apply 的落盘+删除必须在输出之前（2026-12-27 审查：以前 --json 分支提前 return，
			// `archive --apply --json` 静默不归档却报 applied=true）。
			var archivePath string
			var removed int
			if apply && len(cands) > 0 {
				path, n, err := applyArchive(db, dbPath, cands)
				if err != nil {
					return err
				}
				archivePath, removed = path, n
			}
			if jsonOut {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(map[string]any{
					"db_bytes": size, "days": days, "keep": keep,
					"candidates": len(cands), "reclaim_bytes": reclaim,
					"applied": removed > 0, "archived": removed, "archive_path": archivePath,
				})
			}
			fmt.Fprintf(out, "库 %s（%.1f MB）· 归档候选 %d 条（天数 %d · 保留最近 %d 条）· 预计回收 %d B\n",
				dbPath, float64(size)/(1<<20), len(cands), days, keep, reclaim)
			if len(cands) == 0 {
				fmt.Fprintln(out, "没有可归档的候选（原始 events/sessions/facts 不动）")
				return nil
			}
			if !apply {
				fmt.Fprintln(out, "（dry-run，未写库；确认后加 --apply 归档；`mnemo archive --restore <归档文件>` 可恢复）")
				return nil
			}
			fmt.Fprintf(out, "已归档 %d 条 → %s（恢复：mnemo archive --restore %s）\n", removed, archivePath, archivePath)
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().BoolVar(&apply, "apply", false, "真的归档（默认只 dry-run）")
	c.Flags().StringVar(&restore, "restore", "", "把归档文件里的笔记恢复回主表")
	c.Flags().BoolVar(&allowLegacy, "allow-legacy", false, "允许恢复无 sha256 校验行的旧归档文件（显式确认来源可信）")
	c.Flags().IntVar(&days, "days", 0, "只归档 updated_at 早于多少天的失效结论（默认 MNEMO_ARCHIVE_DAYS=180）")
	c.Flags().IntVar(&keep, "keep", 0, "最近多少条失效结论留在主表（默认 MNEMO_ARCHIVE_KEEP=50）")
	c.Flags().BoolVar(&jsonOut, "json", false, "JSON 输出")
	return c
}

// applyArchive 把候选写成归档文件再从主表删除，返回（归档文件路径, 真删掉的条数）。
//
// 归档文件权限 0600、目录 0700（含记忆正文）；文件名按秒但独占创建（同秒重跑不覆盖
// 上一份唯一副本）；每条笔记一行 store.Note + 有声明边时紧跟一行 archiveRels。
func applyArchive(db *store.DB, dbPath string, cands []store.Note) (string, int, error) {
	dir := filepath.Join(filepath.Dir(dbPath), "archive")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", 0, err
	}
	archived := make(map[int64]bool, len(cands))
	ids := make([]any, 0, len(cands))
	for _, n := range cands {
		archived[n.ID] = true
		ids = append(ids, n.ID)
	}
	// 声明边按 (src,dst,kind) 去重：两端都在本批里的边会被 NoteRels 各回一份，
	// 不去重的话归档文件里写两遍、恢复时重复计数。
	relsByNote := make(map[int64][]store.NoteRel, len(cands))
	seenRel := map[archiveRelKey]bool{}
	for _, n := range cands {
		rels, err := db.NoteRels(n.ID)
		if err != nil {
			return "", 0, err
		}
		for _, rel := range rels {
			k := archiveRelKey{rel.Src, rel.Dst, rel.Kind}
			if seenRel[k] {
				continue
			}
			seenRel[k] = true
			relsByNote[n.ID] = append(relsByNote[n.ID], rel)
		}
	}
	// 主表里 superseded_by 指向被归档笔记的行：删之前必须解除（外键）；
	// 保留下来的行把引用记进归档文件，恢复时接回。
	rows, err := db.R().Query(`SELECT id, superseded_by, text FROM notes WHERE superseded_by IN (`+placeholders(len(ids))+`)`, ids...)
	if err != nil {
		return "", 0, err
	}
	var refs []archiveSuperseded
	var clearIDs []any
	refIdent := map[int64]string{} // 旧 id → 归档时正文 sha256（恢复时校验身份）
	for rows.Next() {
		var id, sup int64
		var text string
		if err := rows.Scan(&id, &sup, &text); err != nil {
			rows.Close()
			return "", 0, err
		}
		clearIDs = append(clearIDs, id)
		if !archived[id] {
			refs = append(refs, archiveSuperseded{NoteID: id, SupersededBy: sup})
			refIdent[id] = sha256Hex(text)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", 0, err
	}
	rows.Close()
	// 恢复时可能按旧 id 引用到的外部笔记（被归档笔记的 superseded_by 目标、
	// 声明边里不在本批的端点）都记下正文指纹：restore 沿用旧 id 前比对。
	extIDs := map[int64]bool{}
	for _, n := range cands {
		if n.SupersededBy > 0 && !archived[n.SupersededBy] {
			extIDs[n.SupersededBy] = true
		}
	}
	for _, rels := range relsByNote {
		for _, rel := range rels {
			if !archived[rel.Src] {
				extIDs[rel.Src] = true
			}
			if !archived[rel.Dst] {
				extIDs[rel.Dst] = true
			}
		}
	}
	if len(extIDs) > 0 {
		args := make([]any, 0, len(extIDs))
		for id := range extIDs {
			args = append(args, id)
		}
		erows, err := db.R().Query(`SELECT id, text FROM notes WHERE id IN (`+placeholders(len(args))+`)`, args...)
		if err != nil {
			return "", 0, err
		}
		for erows.Next() {
			var id int64
			var text string
			if err := erows.Scan(&id, &text); err != nil {
				erows.Close()
				return "", 0, err
			}
			refIdent[id] = sha256Hex(text)
		}
		if err := erows.Err(); err != nil {
			erows.Close()
			return "", 0, err
		}
		erows.Close()
	}

	f, path, err := createArchiveFile(dir)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	mw := io.MultiWriter(f, h)
	writeLine := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		_, err = mw.Write(append(b, '\n'))
		return err
	}
	for _, n := range cands {
		if err := writeLine(n); err != nil {
			return path, 0, err
		}
		if rels := relsByNote[n.ID]; len(rels) > 0 {
			if err := writeLine(archiveRels{NoteID: n.ID, Rels: rels}); err != nil {
				return path, 0, err
			}
		}
	}
	for _, r := range refs {
		if err := writeLine(r); err != nil {
			return path, 0, err
		}
	}
	if len(refIdent) > 0 {
		if err := writeLine(archiveRefIdent{Refs: refIdent}); err != nil {
			return path, 0, err
		}
	}
	// 末尾追加整文件校验行（自身不计入 hash）
	tail, err := json.Marshal(archiveChecksum{SHA256: hex.EncodeToString(h.Sum(nil))})
	if err != nil {
		return path, 0, err
	}
	if _, err := f.Write(append(tail, '\n')); err != nil {
		return path, 0, err
	}
	if err := f.Sync(); err != nil {
		return path, 0, err
	}
	if err := f.Close(); err != nil {
		return path, 0, err
	}
	if len(clearIDs) > 0 {
		if _, err := db.W().Exec(`UPDATE notes SET superseded_by = NULL WHERE id IN (`+placeholders(len(clearIDs))+`)`, clearIDs...); err != nil {
			return path, 0, err
		}
	}
	var removed int
	for _, n := range cands {
		ok, err := db.DeleteNote(n.ID)
		if err != nil {
			return path, removed, fmt.Errorf("删除 #%d 失败（归档文件已保留在 %s，可 --restore 恢复）: %w", n.ID, path, err)
		}
		if ok {
			removed++
		}
	}
	return path, removed, nil
}

// createArchiveFile 独占创建归档文件（0600）：文件名按秒，同秒重跑撞名就加 -1/-2 后缀，
// 绝不截断上一份唯一副本（以前 os.Create 会直接覆盖）。
func createArchiveFile(dir string) (*os.File, string, error) {
	base := "notes-" + time.Now().Format("20060102-150405")
	for i := 0; i < 1000; i++ {
		name := base + ".jsonl"
		if i > 0 {
			name = fmt.Sprintf("%s-%d.jsonl", base, i)
		}
		path := filepath.Join(dir, name)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			return f, path, nil
		}
		if !os.IsExist(err) {
			return nil, "", err
		}
	}
	return nil, "", fmt.Errorf("归档文件名冲突过多：%s", base)
}

// readArchiveFile 一次读入归档文件并校验完整性，返回内容行（不含校验行）、原始字节
// 与是否为无校验行的旧格式（原始字节供补写校验行用，不再二次读盘）。
//
// 新格式：末行必是 archiveChecksum（sha256 覆盖它之前的全部字节）。校验不一致、
// 或校验行不在末尾（末尾多出空行/任意尾行）都直接报错拒绝恢复，绝不退化成无校验恢复。
// 没有校验行的旧归档文件默认拒绝；allowLegacy 显式放行时才返回并提示。
func readArchiveFile(path string, allowLegacy bool, out io.Writer) ([][]byte, []byte, bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, false, err
	}
	body := raw
	if len(body) > 0 && body[len(body)-1] == '\n' {
		body = body[:len(body)-1]
	}
	lastStart := bytes.LastIndexByte(body, '\n') + 1
	lastLine := body[lastStart:]
	prefix := body[:lastStart] // 含末行前的 '\n'，与写入时逐行 hash 的字节一致
	var cs archiveChecksum
	if json.Unmarshal(bytes.TrimSpace(lastLine), &cs) == nil && cs.SHA256 != "" {
		sum := sha256.Sum256(prefix)
		if !strings.EqualFold(hex.EncodeToString(sum[:]), cs.SHA256) {
			return nil, nil, false, fmt.Errorf("归档文件 sha256 校验失败（文件被改动或损坏，拒绝恢复）：%s", path)
		}
		return splitArchiveLines(prefix), raw, false, nil
	}
	// 末行不是校验行：若前面出现过校验行形状的行，说明校验行被挪离末尾（尾行被追加/截断）→ 拒绝
	for _, ln := range splitArchiveLines(body) {
		var c archiveChecksum
		if json.Unmarshal(bytes.TrimSpace(ln), &c) == nil && c.SHA256 != "" {
			return nil, nil, false, fmt.Errorf("归档文件校验行不在末尾（末尾多出内容，拒绝恢复）：%s", path)
		}
	}
	if !allowLegacy {
		return nil, nil, false, fmt.Errorf("归档文件缺少 sha256 校验行（旧归档格式，拒绝恢复）；确认来源可信后加 --allow-legacy 显式放行：%s", path)
	}
	fmt.Fprintf(out, "⚠ %s 无 sha256 校验行（旧归档格式，--allow-legacy 显式放行），本次未做完整性校验；恢复后会给它补写校验行\n", path)
	return splitArchiveLines(body), raw, true, nil
}

// appendArchiveChecksum 给无校验行的旧归档文件补写末尾校验行（内容行不变），
// 让后续再恢复回到可校验路径。
// 校验和按调用方已读入并放行的 raw 字节算（不再二次读盘，避免放行后被改的内容被一并盖章）；
// 写入走同目录临时文件 + Sync + Rename 原子替换，半途失败不会截断唯一副本。
func appendArchiveChecksum(path string, raw []byte) error {
	body := append([]byte{}, raw...)
	if len(body) > 0 && body[len(body)-1] != '\n' {
		body = append(body, '\n')
	}
	sum := sha256.Sum256(body)
	tail, err := json.Marshal(archiveChecksum{SHA256: hex.EncodeToString(sum[:])})
	if err != nil {
		return err
	}
	full := append(append([]byte{}, body...), tail...)
	full = append(full, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".archive-checksum-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(full); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// splitArchiveLines 按 '\n' 切内容行（保留原始字节，空行由调用方跳过）。
func splitArchiveLines(b []byte) [][]byte {
	if len(b) == 0 {
		return nil
	}
	if b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return bytes.Split(b, []byte("\n"))
}

// restoreArchive 恢复归档文件里的笔记与声明边。
// archiveRestoreResult `archive --restore` 的结构化结果（`--json` 用；人读路径由文案输出）。
type archiveRestoreResult struct {
	Restored      int  `json:"restored"`
	RelsRestored  int  `json:"rels_restored"`
	NoteFailed    int  `json:"note_failed"`
	RefFailed     int  `json:"ref_failed"`
	EdgeFailed    int  `json:"edge_failed"`
	Legacy        bool `json:"legacy,omitempty"`
	ChecksumAdded bool `json:"checksum_added,omitempty"`
	// 旧归档补写校验行前的内容行数与摘要：--json 路径也带出来，避免静默盖章。
	BodyLines     int    `json:"body_lines,omitempty"`
	ContentSHA256 string `json:"content_sha256,omitempty"`
	Path          string `json:"path"`
}

func restoreArchive(db *store.DB, out io.Writer, path string, allowLegacy bool) (archiveRestoreResult, error) {
	// 先整文件校验（单次读入，校验与解析同一份字节，不留 TOCTOU 窗口）：
	// 归档文件损坏/被改动时拒绝恢复，避免任意笔记文本经 restore 进检索并间接进后续 prompt。
	lines, raw, legacy, err := readArchiveFile(path, allowLegacy, out)
	if err != nil {
		return archiveRestoreResult{}, err
	}
	var restored, noteFailed, refFailed, edgeFailed, relsRestored int
	checksumAdded := false
	var legacyBodyLines int
	var legacyContentSHA string
	idMap := map[int64]int64{}     // 归档里的原 id → 恢复后的 id（id 冲突时会换新号）
	inFile := map[int64]bool{}     // 本文件里出现过的原 id（含恢复失败/冲突换号的）
	refIdent := map[int64]string{} // 归档时记下的引用目标正文 sha256（旧 id → hash）
	var pending []archiveRels
	var pendingRefs []archiveSuperseded
	type supFix struct{ noteID, oldSup int64 }
	var supFixes []supFix
	for _, raw := range lines {
		line := strings.TrimSpace(string(raw))
		if line == "" {
			continue
		}
		// 声明边行带 rels_of 判别键，先于 Note 判（store.Note 几乎什么 JSON 都能解出来）
		var ar archiveRels
		if json.Unmarshal([]byte(line), &ar) == nil && ar.NoteID > 0 {
			pending = append(pending, ar)
			continue
		}
		// 归档时解除的 superseded_by 引用行（superseded_ref_of）
		var sr archiveSuperseded
		if json.Unmarshal([]byte(line), &sr) == nil && sr.NoteID > 0 && sr.SupersededBy > 0 {
			pendingRefs = append(pendingRefs, sr)
			continue
		}
		// 引用目标身份表（ref_text_sha256）
		var ri archiveRefIdent
		if json.Unmarshal([]byte(line), &ri) == nil && len(ri.Refs) > 0 {
			for id, sum := range ri.Refs {
				refIdent[id] = sum
			}
			continue
		}
		var n store.Note
		if err := json.Unmarshal([]byte(line), &n); err != nil {
			noteFailed++
			continue
		}
		if n.ID > 0 {
			inFile[n.ID] = true
		}
		oldSup := n.SupersededBy
		// superseded_by 先留空、等全部笔记恢复完按 idMap 回填：id 冲突换了新号时，
		// 旧 id 可能已被别的笔记占用，直接写会静默指向一条无关笔记。
		n.SupersededBy = 0
		got, err := db.RestoreNote(n)
		if err != nil {
			noteFailed++
			continue
		}
		if n.ID > 0 {
			idMap[n.ID] = got
		}
		if oldSup > 0 {
			supFixes = append(supFixes, supFix{noteID: got, oldSup: oldSup})
		}
		restored++
	}
	// verifyRef 确认 id 处的笔记仍是归档时那条（正文 sha256 与归档记录一致）；
	// 没记指纹（旧归档文件）或已对不上（被删后 id 被新笔记占用）一律不算通过。
	verifyRef := func(id int64, want string) bool {
		if id <= 0 || want == "" {
			return false
		}
		var text string
		if err := db.R().QueryRow(`SELECT text FROM notes WHERE id = ?1`, id).Scan(&text); err != nil {
			return false
		}
		return sha256Hex(text) == want
	}
	// resolveRef 把引用目标的归档旧 id 解析为可用 id 并校验身份：
	// 本文件里恢复过的走 idMap（身份由恢复本身保证）；否则必须在主表里且
	// 正文 sha256 与归档记录一致（没记指纹或已对不上都算失败）。
	resolveRef := func(old int64) (int64, bool) {
		if old <= 0 {
			return 0, false
		}
		if v, ok := idMap[old]; ok {
			return v, true
		}
		if inFile[old] {
			return 0, false // 本文件里那条没恢复成功，不回落旧 id
		}
		if !verifyRef(old, refIdent[old]) {
			return 0, false
		}
		return old, true
	}
	for _, fx := range supFixes {
		target, ok := resolveRef(fx.oldSup)
		if !ok {
			refFailed++
			continue
		}
		if _, err := db.W().Exec(`UPDATE notes SET superseded_by = ?1 WHERE id = ?2`, target, fx.noteID); err != nil {
			return archiveRestoreResult{}, err
		}
	}
	for _, r := range pendingRefs {
		target, ok := resolveRef(r.SupersededBy)
		if !ok {
			refFailed++
			continue
		}
		// 保留笔记那行必须仍是归档时那条：归档后被删、id 被新笔记占用时跳过
		if !verifyRef(r.NoteID, refIdent[r.NoteID]) {
			refFailed++
			continue
		}
		res, err := db.W().Exec(`UPDATE notes SET superseded_by = ?1 WHERE id = ?2 AND superseded_by IS NULL`, target, r.NoteID)
		if err != nil {
			return archiveRestoreResult{}, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			refFailed++
		}
	}
	// 声明边按归档时的原 stale 写回：DeleteNote 把 declared 边全标了 stale=1，
	// 只恢复 Note 不恢复边的话 `note rels` 永久显示 ×。
	// 端点身份：本文件里恢复过的按 idMap；不在本文件里的必须确认那行仍是归档时那条（同 resolveRef）。
	seen := map[archiveRelKey]bool{}
	// attempted 按原始三元组记录已处理过的边（无论成功还是跳过）：所属笔记没恢复那边
	// 再写同一份时不再重复计入失败。
	attempted := map[archiveRelKey]bool{}
	failedRels := map[archiveRelKey]bool{}
	for _, ar := range pending {
		if _, ok := idMap[ar.NoteID]; !ok {
			// 所属笔记没恢复（或不在本文件里），它的边全部丢弃；旧归档文件里同一条边
			// 可能挂在两条笔记下各写一份，先按三元组去重，等全部笔记处理完再统一计数
			// （已由另一条恢复笔记成功写回的边不算失败）。
			for _, rel := range ar.Rels {
				failedRels[archiveRelKey{rel.Src, rel.Dst, rel.Kind}] = true
			}
			continue
		}
		n, skipped, err := restoreArchiveRels(db, ar, resolveRef, seen, attempted)
		if err != nil {
			return archiveRestoreResult{}, err
		}
		relsRestored += n
		edgeFailed += skipped
	}
	for k := range failedRels {
		if attempted[k] {
			// 恢复笔记那边已处理过这条原始边（写回成功或已按跳过计数）
			continue
		}
		mk := k
		if src, ok := resolveRef(k.SRC); ok {
			mk.SRC = src
		}
		if dst, ok := resolveRef(k.DST); ok {
			mk.DST = dst
		}
		if !seen[mk] {
			seen[mk] = true
			edgeFailed++
		}
	}
	if legacy {
		// 旧格式刚被显式放行：先把待盖章的内容行数与摘要打出来供人工核对，再补写校验行
		// （不静默盖章，2026-12-29 审查）；后续恢复回到可校验路径。
		body := append([]byte{}, raw...)
		if len(body) > 0 && body[len(body)-1] != '\n' {
			body = append(body, '\n')
		}
		sum := sha256.Sum256(body)
		legacyBodyLines = len(lines)
		legacyContentSHA = hex.EncodeToString(sum[:])
		fmt.Fprintf(out, "⚠ 待补写校验行的旧归档：内容 %d 行 · 正文 sha256=%s（请人工核对来源）\n",
			legacyBodyLines, legacyContentSHA)
		if err := appendArchiveChecksum(path, raw); err != nil {
			fmt.Fprintf(out, "⚠ 未能为旧归档文件补写 sha256 校验行（后续恢复仍需 --allow-legacy）：%v\n", err)
		} else {
			checksumAdded = true
			fmt.Fprintf(out, "已为旧归档文件补写 sha256 校验行，后续恢复将做完整性校验：%s\n", path)
		}
	}
	fmt.Fprintf(out, "已恢复 %d 条笔记（声明边 %d 条）· 失败：笔记 %d 条 / 引用接回 %d 处 / 声明边 %d 条 ← %s\n",
		restored, relsRestored, noteFailed, refFailed, edgeFailed, path)
	return archiveRestoreResult{
		Restored: restored, RelsRestored: relsRestored, NoteFailed: noteFailed,
		RefFailed: refFailed, EdgeFailed: edgeFailed, Legacy: legacy,
		ChecksumAdded: checksumAdded, BodyLines: legacyBodyLines,
		ContentSHA256: legacyContentSHA, Path: path,
	}, nil
}

// restoreArchiveRels 把一条笔记的归档声明边按原值写回，返回（写回的边数, 跳过数）。
// 原 id 与恢复后 id 不同的（id 冲突分配了新号）按 resolveEnd 改写两端；
// 端点不在本文件里时 resolveEnd 会校验该行仍是归档时那条，对不上就跳过并计数。
// 边还在就只改 stale，边不在了（归档后又被删过）就按归档记录重插。
// seen 按改写后的 (src,dst,kind) 去重：旧归档文件里两端都在的边可能写了两遍，
// 恢复时只处理/计数一次。
func restoreArchiveRels(db *store.DB, ar archiveRels, resolveEnd func(int64) (int64, bool), seen, attempted map[archiveRelKey]bool) (int, int, error) {
	n, skipped := 0, 0
	for _, rel := range ar.Rels {
		raw := archiveRelKey{rel.Src, rel.Dst, rel.Kind}
		if attempted[raw] {
			continue
		}
		attempted[raw] = true
		src, ok := resolveEnd(rel.Src)
		if !ok {
			skipped++
			continue
		}
		dst, ok := resolveEnd(rel.Dst)
		if !ok {
			skipped++
			continue
		}
		k := archiveRelKey{src, dst, rel.Kind}
		if seen[k] {
			continue
		}
		seen[k] = true
		stale := 0
		if rel.Stale {
			stale = 1
		}
		res, err := db.W().Exec(`UPDATE note_links SET stale = ?1
			WHERE src = ?2 AND dst = ?3 AND kind = ?4 AND origin = 'declared'`, stale, src, dst, rel.Kind)
		if err != nil {
			return n, skipped, err
		}
		if k, _ := res.RowsAffected(); k > 0 {
			n++
			continue
		}
		// 重插前先确认两端都在库里（与 DeclareNoteRel 的「两端都存在」同口径）
		var have int
		if err := db.R().QueryRow(`SELECT COUNT(*) FROM notes WHERE id IN (?1, ?2)`, src, dst).Scan(&have); err != nil {
			return n, skipped, err
		}
		if have != 2 {
			skipped++
			continue
		}
		if _, err := db.W().Exec(`INSERT OR REPLACE INTO note_links
			(src, dst, kind, weight, built_at, origin, evidence, why, stale)
			VALUES (?1, ?2, ?3, ?4, ?5, 'declared', ?6, ?7, ?8)`,
			src, dst, rel.Kind, rel.Weight, rel.BuiltAt, rel.Evidence, rel.Why, stale); err != nil {
			return n, skipped, err
		}
		n++
	}
	return n, skipped, nil
}
