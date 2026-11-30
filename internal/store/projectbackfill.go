package store

import (
	"database/sql"
	"fmt"
	"strings"

	"github.com/nekoleamo/mnemo/internal/project"
)

// ProjectBackfillItem 一条"该改但还没改"的 project（--dry 的样本行）。
type ProjectBackfillItem struct {
	Table string
	ID    string // 字符串承载：facts/notes/cards 是 INTEGER，sessions 是 TEXT（同一套代码吃两种）
	From  string
	To    string
	Why   string // cwd（从会话 cwd 回填） | norm（归一化） | home（家目录 → *）
}

// ProjectBackfillReport 一次回填的账面。
type ProjectBackfillReport struct {
	Dry      bool
	Applied  int
	Reverted int
	Total    int // 需要改写的行数（--dry 时是"将会改"的条数）
	ByTable  map[string]int
	Items    []ProjectBackfillItem // --dry 时最多留 ProjectBackfillSample 条样本
	// Revertable 有 project_raw 可回退的行数（--revert 只认它）。
	Revertable int
}

// ProjectBackfillSample --dry 时保留多少条样本（够看出"改的是不是同一批"就行）。
const ProjectBackfillSample = 20

// normProject 包内助手：多处函数的参数就叫 `project`（遮蔽了包名），
// 直接写 project.Normalize(...) 会编译不过 —— 用这个小函数把意图写清楚。
func normProject(p string) string { return project.Normalize(p) }

// projectBackfillTables 回填覆盖的四张表。
//
// 为什么 sessions 也在里面（方案 §3.2 只列了三张）：`sessions.project` 在导入时就是裸 cwd
// （adapters/sources/adapter.go:247），本机 595 条里 585 条是 `/Users/...` 形态 —— 同一个缺陷。
// 不回填它的话，"按项目筛会话"（`--project mnemo`）依然一条都筛不到，
// 而 B1 的实体按 (project, norm) 去重也会跟着把同一个项目拆成多份。
var projectBackfillTables = []string{"sessions", "facts", "notes", "cards"}

// NormalizeProjects 把 facts/notes/cards 的 project 回填成规范形态（B0 / v14）。
//
// 三条设计约束（都来自实测，别改）：
//  1. **不塞进 schema 迁移**：迁移是不可逆的门，回填是可重试的作业。混在一起会把
//     "升级失败"和"数据看起来奇怪"变成同一种病，而且回滚手段不同（前者靠快照，后者靠 --revert）。
//  2. **`$HOME` 那批先按 `session.cwd` 回填再归一**：本机有 469 条事实的 project 是 `/Users/dev`，
//     直接归一成 `*` 等于一次性抹平它们的归属；有 cwd 的会话还能把项目找回来。
//  3. **原值存进 project_raw**（NULL = 没回填过）：`--revert` 靠它读回，这是"可重试"的前提。
//
// 幂等：已经规范的行不动；project_raw 只写一次（COALESCE 语义由 SQL 的 CASE 保证）。
func (d *DB) NormalizeProjects(dry bool) (ProjectBackfillReport, error) {
	rep := ProjectBackfillReport{Dry: dry, ByTable: map[string]int{}}
	if d.w == nil && !dry {
		return rep, ErrReadOnly
	}
	// 一次事务写三张表：中途失败不留"一半改了一半没改"的库。
	var tx *sql.Tx
	if !dry {
		var err error
		tx, err = d.w.Begin()
		if err != nil {
			return rep, err
		}
		defer tx.Rollback()
	}
	for _, t := range projectBackfillTables {
		rows, err := d.projectRows(t)
		if err != nil {
			return rep, err
		}
		for _, r := range rows {
			to, why := d.backfillTarget(t, r)
			if to == r.from || (to == "" && r.from == "") {
				continue
			}
			rep.Total++
			rep.ByTable[t]++
			if len(rep.Items) < ProjectBackfillSample {
				rep.Items = append(rep.Items, ProjectBackfillItem{Table: t, ID: r.id, From: r.from, To: to, Why: why})
			}
			if dry {
				continue
			}
			if err := d.applyProject(tx, t, r, to); err != nil {
				return rep, err
			}
			rep.Applied++
		}
	}
	if !dry {
		if err := tx.Commit(); err != nil {
			return rep, err
		}
	}
	// 可回退条数单独数：--dry 也要能看到（否则"能不能撤销"得上手试）。
	if n, err := d.revertableCount(); err == nil {
		rep.Revertable = n
	}
	return rep, nil
}

// RevertProjects 从 project_raw 读回原值（回填之前长什么样就长什么样）。
func (d *DB) RevertProjects(dry bool) (int, error) {
	if d.w == nil && !dry {
		return 0, ErrReadOnly
	}
	total := 0
	var tx *sql.Tx
	if !dry {
		var err error
		tx, err = d.w.Begin()
		if err != nil {
			return 0, err
		}
		defer tx.Rollback()
	}
	for _, t := range []string{"facts", "notes", "cards"} {
		// sessions 的还原见下面单独一条：它的原值就是 cwd，不靠 project_raw。
		if dry {
			var n int
			if err := d.r[0].QueryRow(`SELECT COUNT(*) FROM ` + t + ` WHERE project_raw IS NOT NULL`).Scan(&n); err != nil {
				return total, err
			}
			total += n
			continue
		}
		res, err := tx.Exec(`UPDATE ` + t + ` SET project = project_raw, project_raw = NULL WHERE project_raw IS NOT NULL`)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += int(n)
	}
	// sessions 单独还原：它的 project 在导入时**就是 cwd 原值**（adapters/sources/adapter.go:247），
	// 所以不需要额外的 project_raw 列 —— 写回 cwd 就是原值。
	// 少数没有 cwd 的会话（本机 6/595）保持现状，并在输出里说明。
	if dry {
		var n int
		if err := d.r[0].QueryRow(`SELECT COUNT(*) FROM sessions WHERE COALESCE(cwd,'')<>'' AND project <> cwd`).Scan(&n); err != nil {
			return total, err
		}
		total += n
	} else {
		res, err := tx.Exec(`UPDATE sessions SET project = cwd WHERE COALESCE(cwd,'')<>'' AND project <> cwd`)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += int(n)
	}
	if !dry {
		if err := tx.Commit(); err != nil {
			return total, err
		}
	}
	return total, nil
}

// NonNormalizedProjects 三张表里 project 还不规范的条数（doctor 用，只读）。
//
// 为什么按"回填后会不会变"来判断，而不是查 `project LIKE '/%'`：规范与否的定义只有
// Normalize 一个来源，两处各写一套判断就会出现"doctor 说 0、--dry 说 469 条"。
func (d *DB) NonNormalizedProjects(limit int) (total int, sample []ProjectBackfillItem, err error) {
	if limit <= 0 {
		limit = ProjectBackfillSample
	}
	for _, t := range projectBackfillTables {
		rows, err := d.projectRows(t)
		if err != nil {
			return total, sample, err
		}
		for _, r := range rows {
			to, why := d.backfillTarget(t, r)
			if to == r.from || (to == "" && r.from == "") {
				continue
			}
			total++
			if len(sample) < limit {
				sample = append(sample, ProjectBackfillItem{Table: t, ID: r.id, From: r.from, To: to, Why: why})
			}
		}
	}
	return total, sample, nil
}

type projectRow struct {
	id        string
	from      string
	sessionID string
}

func (d *DB) projectRows(table string) ([]projectRow, error) {
	// facts 带 session_id：$HOME 那批要按会话 cwd 回填（notes/cards 的会话列口径不同，
	// 有就顺手用，没有就纯归一化 —— 它们没有 469 条这种规模的问题）。
	var q string
	switch table {
	case "sessions":
		// 第三个字段在这里是 **cwd**：sessions.project 在导入时就等于 cwd，
		// 所以归一化的目标可以直接由 cwd 算出（比"再归一化一次 project"更准）。
		q = `SELECT id, COALESCE(project,''), COALESCE(cwd,'') FROM sessions`
	case "facts":
		q = `SELECT id, COALESCE(project,''), COALESCE(session_id,'') FROM facts`
	case "notes":
		// 排除 `scope='repo'`：仓库记忆的 project **故意**存仓库根的绝对路径（见 AddNote 的注释
		// —— 归一成目录名会让两个同名仓库的记忆混成一份）。不排除的话 doctor 会把它们当成
		// "还没归一"的脏数据一直催（2026-11-30 在做 repo note 时被暴露，库里 13 条）。
		q = `SELECT id, COALESCE(project,''), COALESCE(source_session,'') FROM notes
		     WHERE COALESCE(scope,'') != 'repo'`
	default:
		q = `SELECT id, COALESCE(project,''), COALESCE(session_id,'') FROM cards`
	}
	rows, err := d.r[0].Query(q)
	if err != nil {
		// 表不存在（v14 之前的老库）：不当错误，跳过
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var out []projectRow
	for rows.Next() {
		var r projectRow
		if err := rows.Scan(&r.id, &r.from, &r.sessionID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// backfillTarget 一条记录的目标 project 与理由。
func (d *DB) backfillTarget(table string, r projectRow) (to, why string) {
	if table == "sessions" {
		// 会话的 project 就是 cwd（见 projectRows 的注释），从 cwd 归一最准。
		if c := project.Normalize(r.sessionID); c != "" {
			return c, "cwd"
		}
		return project.Normalize(r.from), "norm"
	}
	norm := project.Normalize(r.from)
	if norm != project.All {
		return norm, "norm"
	}
	if r.from == project.All {
		return project.All, "" // 本来就是全局
	}
	// 归一后落到 * → 说明它是家目录形态。先试会话 cwd，找不回项目才认 *。
	if table == "facts" && r.sessionID != "" {
		var cwd string
		if err := d.r[0].QueryRow(`SELECT COALESCE(cwd,'') FROM sessions WHERE id = ?1`, r.sessionID).Scan(&cwd); err == nil {
			if c := project.Normalize(cwd); c != "" && c != project.All {
				return c, "cwd"
			}
		}
	}
	return project.All, "home"
}

// applyProject 改一行并把原值存进 project_raw（只写一次：已有原值就保留）。
//
// sessions 例外：它没有 project_raw 列，也不需要 —— project 在导入时就等于 cwd，
// 还原直接写回 cwd（见 RevertProjects）。
func (d *DB) applyProject(tx *sql.Tx, table string, r projectRow, to string) error {
	if table == "sessions" {
		if _, err := tx.Exec(`UPDATE sessions SET project = ?1 WHERE id = ?2`, to, r.id); err != nil {
			return fmt.Errorf("sessions#%s: %w", r.id, err)
		}
		return nil
	}
	_, err := tx.Exec(`UPDATE `+table+` SET project = ?1, project_raw = CASE WHEN project_raw IS NULL THEN ?2 ELSE project_raw END
		WHERE id = ?3`, to, r.from, r.id)
	if err != nil {
		return fmt.Errorf("%s#%s: %w", table, r.id, err)
	}
	return nil
}

func (d *DB) revertableCount() (int, error) {
	total := 0
	for _, t := range []string{"facts", "notes", "cards"} {
		var n int
		if err := d.r[0].QueryRow(`SELECT COUNT(*) FROM ` + t + ` WHERE project_raw IS NOT NULL`).Scan(&n); err != nil {
			if strings.Contains(err.Error(), "no such table") || strings.Contains(err.Error(), "no such column") {
				continue // v14 之前的老库
			}
			return total, err
		}
		total += n
	}
	return total, nil
}
