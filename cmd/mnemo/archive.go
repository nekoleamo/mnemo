package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// MNEMO_ARCHIVE_DAYS / KEEP 的默认值：只归档很久以前的失效结论，最近的留着人工复查。
func archiveDays() int {
	n := envIntDefault("MNEMO_ARCHIVE_DAYS", 180)
	if n < 1 {
		n = 1
	}
	return n
}

func archiveKeep() int {
	n := envIntDefault("MNEMO_ARCHIVE_KEEP", 50)
	if n < 0 {
		n = 0
	}
	return n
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

// archiveRelKey 声明边去重键：两端都在同一批归档里时 NoteRels 会各回一份。
type archiveRelKey struct {
	SRC, DST int64
	Kind     string
}

// archiveCmd 体积归档（P7）：把过期的失效结论（rejected/superseded）搬出主表，
// 原始 events / sessions / facts 一律不动；默认 dry-run，可恢复到原表。
func archiveCmd() *cobra.Command {
	var dbPath, restore string
	var apply, jsonOut bool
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
				return restoreArchive(db, out, restore)
			}

			if !cmd.Flags().Changed("days") {
				days = archiveDays()
			}
			if !cmd.Flags().Changed("keep") {
				keep = archiveKeep()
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
	rows, err := db.R().Query(`SELECT id, superseded_by FROM notes WHERE superseded_by IN (`+placeholders(len(ids))+`)`, ids...)
	if err != nil {
		return "", 0, err
	}
	var refs []archiveSuperseded
	var clearIDs []any
	for rows.Next() {
		var id, sup int64
		if err := rows.Scan(&id, &sup); err != nil {
			rows.Close()
			return "", 0, err
		}
		clearIDs = append(clearIDs, id)
		if !archived[id] {
			refs = append(refs, archiveSuperseded{NoteID: id, SupersededBy: sup})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", 0, err
	}
	rows.Close()

	f, path, err := createArchiveFile(dir)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	writeLine := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		_, err = f.Write(append(b, '\n'))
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

// restoreArchive 恢复归档文件里的笔记与声明边。
func restoreArchive(db *store.DB, out io.Writer, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	var restored, failed, relsRestored int
	idMap := map[int64]int64{} // 归档里的原 id → 恢复后的 id（id 冲突时会换新号）
	inFile := map[int64]bool{} // 本文件里出现过的原 id（含恢复失败/冲突换号的）
	var pending []archiveRels
	var pendingRefs []archiveSuperseded
	type supFix struct{ noteID, oldSup int64 }
	var supFixes []supFix
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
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
		var n store.Note
		if err := json.Unmarshal([]byte(line), &n); err != nil {
			failed++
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
			failed++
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
	if err := sc.Err(); err != nil {
		return err
	}
	// 旧 id → 恢复后的 id；目标不在本文件但还在主表就沿用原 id。
	// 在本文件里却恢复失败的（原 id 可能被无关笔记复用）不回落，留空更安全。
	resolveSup := func(old int64) int64 {
		if old <= 0 {
			return 0
		}
		if v, ok := idMap[old]; ok {
			return v
		}
		if inFile[old] {
			return 0
		}
		var have int
		if err := db.R().QueryRow(`SELECT COUNT(*) FROM notes WHERE id = ?1`, old).Scan(&have); err == nil && have > 0 {
			return old
		}
		return 0
	}
	for _, fx := range supFixes {
		target := resolveSup(fx.oldSup)
		if target == 0 {
			continue
		}
		if _, err := db.W().Exec(`UPDATE notes SET superseded_by = ?1 WHERE id = ?2`, target, fx.noteID); err != nil {
			return err
		}
	}
	for _, r := range pendingRefs {
		target := resolveSup(r.SupersededBy)
		if target == 0 {
			continue
		}
		if _, err := db.W().Exec(`UPDATE notes SET superseded_by = ?1 WHERE id = ?2 AND superseded_by IS NULL`, target, r.NoteID); err != nil {
			return err
		}
	}
	// 声明边按归档时的原 stale 写回：DeleteNote 把 declared 边全标了 stale=1，
	// 只恢复 Note 不恢复边的话 `note rels` 永久显示 ×。
	seen := map[archiveRelKey]bool{}
	for _, ar := range pending {
		if _, ok := idMap[ar.NoteID]; !ok {
			continue // 那条笔记没恢复成功（或不在本文件里），不复活它的边
		}
		n, err := restoreArchiveRels(db, ar, idMap, seen)
		if err != nil {
			return err
		}
		relsRestored += n
	}
	fmt.Fprintf(out, "已恢复 %d 条笔记（声明边 %d 条，失败 %d 条）← %s\n", restored, relsRestored, failed, path)
	return nil
}

// restoreArchiveRels 把一条笔记的归档声明边按原值写回，返回写回的边数。
// 原 id 与恢复后 id 不同的（id 冲突分配了新号）按 idMap 改写两端；
// 边还在就只改 stale，边不在了（归档后又被删过）就按归档记录重插。
// seen 按改写后的 (src,dst,kind) 去重：旧归档文件里两端都在的边可能写了两遍，
// 恢复时只处理/计数一次。
func restoreArchiveRels(db *store.DB, ar archiveRels, idMap map[int64]int64, seen map[archiveRelKey]bool) (int, error) {
	n := 0
	for _, rel := range ar.Rels {
		src, dst := rel.Src, rel.Dst
		if v, ok := idMap[src]; ok {
			src = v
		}
		if v, ok := idMap[dst]; ok {
			dst = v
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
			return n, err
		}
		if k, _ := res.RowsAffected(); k > 0 {
			n++
			continue
		}
		// 重插前先确认两端都在库里（与 DeclareNoteRel 的「两端都存在」同口径）
		var have int
		if err := db.R().QueryRow(`SELECT COUNT(*) FROM notes WHERE id IN (?1, ?2)`, src, dst).Scan(&have); err != nil {
			return n, err
		}
		if have != 2 {
			continue
		}
		if _, err := db.W().Exec(`INSERT OR REPLACE INTO note_links
			(src, dst, kind, weight, built_at, origin, evidence, why, stale)
			VALUES (?1, ?2, ?3, ?4, ?5, 'declared', ?6, ?7, ?8)`,
			src, dst, rel.Kind, rel.Weight, rel.BuiltAt, rel.Evidence, rel.Why, stale); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
