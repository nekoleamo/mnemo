package store

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// 仓库内记忆（project memory committed in the repository）：`.mnemo/memory.jsonl`。
//
// 为什么单独一个文件而不是只放库：库是本机的、不进版本控制。项目级的结论
// （"这么定过了" / "这条路走不通"）应该**跟着仓库走** —— 换机器 clone 下来就带着，
// 团队里每个人看到的同一份（仓库内一个 jsonl，随 git 走）。
//
// 与库的关系：**两边都有，文件是分发渠道**。`note add --scope repo` 同时写两边；
// `note repo import` 把文件里库里还没有的补进来（新机器 clone 后的那一步）。
//
// 格式（一行一条，按 hash 排序、按 hash 去重，配 `merge=union` 属性 → 两边各自追加也能合并）：
//
//	{"hash":"<正文哈希>","kind":"decision","text":"结论","tags":["a","b"]}
//
// 为什么按 hash 排序而不是按时间：git 的 union 合并是"两边行都留下"，
// 只有**两边同一位置的行相同**才等于没冲突；时间戳在两边必然不同，按它排会制造重复交错的 diff。
type RepoNote struct {
	Hash string   `json:"hash"`
	Kind string   `json:"kind"`
	Text string   `json:"text"`
	Tags []string `json:"tags,omitempty"`
}

// RepoDirName 仓库内记忆目录名（.mnemo）。
const RepoDirName = ".mnemo"

// RepoMemoryFile 仓库内记忆文件名。
const RepoMemoryFile = "memory.jsonl"

// RepoRoot 从 start 向上找含 .git 的目录（找不到返回空串）。
//
// 用 .git 而不是 go.mod：仓库可以是任意语言/单体仓；.git 是唯一"这是仓库根"的通用标记。
func RepoRoot(start string) string {
	dir, err := filepath.Abs(start)
	if err != nil {
		return ""
	}
	for {
		if st, err := os.Stat(filepath.Join(dir, ".git")); err == nil && (st.IsDir() || st.Mode().IsRegular()) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// RepoMemoryPath 仓库记忆文件路径（repoRoot 为空时返回空串）。
func RepoMemoryPath(repoRoot string) string {
	if repoRoot == "" {
		return ""
	}
	return filepath.Join(repoRoot, RepoDirName, RepoMemoryFile)
}

// ReadRepoNotes 读仓库记忆（文件不存在 = 空，不报错）。
func ReadRepoNotes(path string) ([]RepoNote, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []RepoNote
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var n RepoNote
		if err := json.Unmarshal([]byte(line), &n); err != nil {
			// 单行坏了不该让整个仓库记忆不可用（人可能手改过）
			continue
		}
		if n.Text == "" || !ValidNoteKind(n.Kind) {
			continue
		}
		if n.Hash == "" {
			n.Hash = Hash(Normalize(n.Text))
		}
		out = append(out, n)
	}
	return out, sc.Err()
}

// WriteRepoNotes 按 hash 排序写回（去重）。用临时文件 + rename：写一半崩了不会留下半截文件。
func WriteRepoNotes(path string, notes []RepoNote) error {
	if path == "" {
		return fmt.Errorf("仓库记忆路径为空")
	}
	byHash := map[string]RepoNote{}
	for _, n := range notes {
		if n.Text == "" {
			continue
		}
		if n.Hash == "" {
			n.Hash = Hash(Normalize(n.Text))
		}
		byHash[n.Hash] = n
	}
	sorted := make([]RepoNote, 0, len(byHash))
	for _, n := range byHash {
		sorted = append(sorted, n)
	}
	sort.Slice(sorted, func(a, b int) bool { return sorted[a].Hash < sorted[b].Hash })

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), RepoMemoryFile+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	w := bufio.NewWriter(tmp)
	for _, n := range sorted {
		b, err := json.Marshal(n)
		if err != nil {
			tmp.Close()
			return err
		}
		if _, err := w.Write(append(b, '\n')); err != nil {
			tmp.Close()
			return err
		}
	}
	if err := w.Flush(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// AppendRepoNote 追加一条（已存在同 hash 返回 added=false）。写完仍按 hash 排序。
func AppendRepoNote(path string, n RepoNote) (bool, error) {
	if n.Hash == "" {
		n.Hash = Hash(Normalize(n.Text))
	}
	notes, err := ReadRepoNotes(path)
	if err != nil {
		return false, err
	}
	for _, v := range notes {
		if v.Hash == n.Hash {
			return false, nil
		}
	}
	notes = append(notes, n)
	return true, WriteRepoNotes(path, notes)
}

// EnsureUnionAttr 确保 `<repo>/​.gitattributes` 里有仓库记忆的 `merge=union`。
//
// 为什么必须：两个分支各自 `note add --scope repo` 后合并，git 默认会报冲突；
// 而这两行不该冲突（都是"追加一条结论"）—— union 让两边都留下。
func EnsureUnionAttr(repoRoot string) (bool, error) {
	if repoRoot == "" {
		return false, nil
	}
	path := filepath.Join(repoRoot, ".gitattributes")
	want := RepoDirName + "/" + RepoMemoryFile + " merge=union"
	body, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	for _, line := range strings.Split(string(body), "\n") {
		if strings.TrimSpace(line) == want {
			return false, nil
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return false, err
	}
	defer f.Close()
	prefix := ""
	if len(body) > 0 && !strings.HasSuffix(string(body), "\n") {
		prefix = "\n"
	}
	if _, err := f.WriteString(prefix + want + "\n"); err != nil {
		return false, err
	}
	return true, nil
}

// RepoNoteMax 仓库记忆文件的软上限（超过说明该按项目拆或清理了）。
const RepoNoteMax = 2000

// ---- 仓库记忆的卫生（零模型、正则）----
//
// 为什么这件事必须在产品里做：`.mnemo/memory.jsonl` 是**随仓库提交**的文件，
// 而它每次 `note repo` 写入都会重写一遍 —— 只在发布前手动清一次，下次写又会长回来。
// 2026-12-06 实测：43 条里有 2 个真实会话 id、1 处家目录以外的私有路径、1 处裸用户名，
// 而转公开预检因为扩展名白名单漏了 `.jsonl` 一路绿灯（详情见 scripts/precheck-public.py 头注释）。
//
// 只管**所有用户都成立**的形态（会话 id / 家目录）；「私有计划目录」这类个人约定由
// precheck 的第 3 类负责，不进产品。剩下的用 `--replace a=>b` 兜。
var (
	repoSessionIDRx = regexp.MustCompile(`\b01a[0-9a-f]{5}\b`)
	// 家目录：Unix 两处 + Windows 盘符。只吃掉用户段，后面的路径保留语义。
	repoHomeRx = regexp.MustCompile(`(?:/Users|/home)/[A-Za-z0-9._-]+|[A-Za-z]:\\Users\\[^\\\s"']+`)
)

// repoSessionIDAllowPrefix 仓库自己的假值族（夹具用 `01a000xx`）。
const repoSessionIDAllowPrefix = "01a000"

// ScrubRepoText 把一条仓库记忆里的痕迹换成占位符，返回新正文与命中的种类。
//
// extra 是 `(from, to)` 对：个人约定（私有目录名之类）从这里进，不写死在产品里。
func ScrubRepoText(text string, extra [][2]string) (string, []string) {
	out := text
	var kinds []string
	add := func(k string) {
		for _, v := range kinds {
			if v == k {
				return
			}
		}
		kinds = append(kinds, k)
	}
	out = repoSessionIDRx.ReplaceAllStringFunc(out, func(s string) string {
		if strings.HasPrefix(s, repoSessionIDAllowPrefix) {
			return s // 白名单假值不动
		}
		add("会话 id")
		return "<会话>"
	})
	out = repoHomeRx.ReplaceAllStringFunc(out, func(string) string {
		add("家目录")
		return "<家目录>"
	})
	for _, kv := range extra {
		if kv[0] == "" || !strings.Contains(out, kv[0]) {
			continue
		}
		out = strings.ReplaceAll(out, kv[0], kv[1])
		add("自定义:" + kv[0])
	}
	return out, kinds
}

// RepoNoteHygiene 体检一条正文，返回各类痕迹的命中次数（空 = 干净）。
func RepoNoteHygiene(text string) map[string]int {
	hits := map[string]int{}
	for _, m := range repoSessionIDRx.FindAllString(text, -1) {
		if !strings.HasPrefix(m, repoSessionIDAllowPrefix) {
			hits["会话 id"]++
		}
	}
	if n := len(repoHomeRx.FindAllString(text, -1)); n > 0 {
		hits["家目录"] += n
	}
	return hits
}
