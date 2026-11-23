package main

import (
	"html"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// M4 编辑体验的用例：页的乐观并发 + 历史版本/diff + 笔记编辑。
//
// 钉的是一条底线：**编辑不能静默丢数据**。
// 两个标签页同时改一页时，后保存的那个必须看到冲突页（带差异），而不是悄悄覆盖前一个。

// seedPage 造一页并返回 (id, 当前 rev)。
func seedPage(t *testing.T, s *uiServer) (int64, int) {
	t.Helper()
	seedMemoryLayers(t, s.db.Path())
	pid := int64(uiJSON(t, s.routes(), "/api/pages").(map[string]any)["rows"].([]any)[0].(map[string]any)["id"].(float64))
	db, err := store.OpenRead(s.dbPath)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	defer db.Close()
	p, err := db.PageByID(pid)
	if err != nil || p == nil {
		t.Fatalf("读页: %v", err)
	}
	return pid, p.Revision
}

func pageForm(rev int, content string) url.Values {
	return url.Values{
		"question": {"这个项目的构建/测试惯例是什么"},
		"content":  {content},
		"keywords": {"构建"},
		"rev":      {strconv.Itoa(rev)},
	}
}

// TestUIPageSaveConflict 基线 rev 对不上：不写库、渲染冲突页并给出差异。
func TestUIPageSaveConflict(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()
	pid, rev := seedPage(t, s)
	idStr := strconv.FormatInt(pid, 10)

	// 先用"正确基线"存一次，制造别人改过的现场
	if rec := uiPost(t, h, "/pages/"+idStr+"/edit", s.token, pageForm(rev, "go build ./...\n别人刚改的正文"), nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("第一次保存应 303，实际 %d：%s", rec.Code, rec.Body.String())
	}
	db, err := store.OpenRead(s.dbPath)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	p, _ := db.PageByID(pid)
	if p.Revision != rev+1 {
		t.Fatalf("rev 应 +1，实际 %d", p.Revision)
	}
	revsBefore, _ := db.PageRevisions(pid, 50)
	db.Close()

	// 拿着旧基线再存：冲突页，且**库不变**
	rec := uiPost(t, h, "/pages/"+idStr+"/edit", s.token, pageForm(rev, "我本地改的正文\n第二行"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("冲突应回页面（200），实际 %d：%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"这一页刚被改过", "没有保存", "基于当前版重新编辑", "diff-add", "diff-del"} {
		if !strings.Contains(body, want) {
			t.Fatalf("冲突页缺 %q：\n%s", want, body)
		}
	}
	if strings.Contains(body, "强制覆盖") && strings.Contains(body, `value="overwrite"`) {
		t.Fatal("不该给「强制覆盖」按钮（丢数据的决定不该做成按钮）")
	}
	db2, err := store.OpenRead(s.dbPath)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	defer db2.Close()
	p2, _ := db2.PageByID(pid)
	if strings.Contains(p2.ContentMD, "我本地改的") {
		t.Fatalf("冲突时不能写库，实际正文：%q", p2.ContentMD)
	}
	revsAfter, _ := db2.PageRevisions(pid, 50)
	if len(revsAfter) != len(revsBefore) {
		t.Fatalf("冲突时不该新增历史版本：%d → %d", len(revsBefore), len(revsAfter))
	}

	// 缺 rev 字段：400（不猜）
	rec = uiPost(t, h, "/pages/"+idStr+"/edit", s.token, url.Values{
		"question": {"x"}, "content": {"y"},
	}, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("缺 rev 应 400，实际 %d", rec.Code)
	}
}

// TestUIPageRevisionsDiff 历史版本列表 + 单版 diff：每行给"与当前版差几行"，单版能看到旧正文。
func TestUIPageRevisionsDiff(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()
	pid, rev := seedPage(t, s)
	idStr := strconv.FormatInt(pid, 10)

	// 存两版，正文里有明确的增加/删除
	if rec := uiPost(t, h, "/pages/"+idStr+"/edit", s.token, pageForm(rev, "第一行\n第二行\n第三行"), nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("保存 v2 应 303，实际 %d", rec.Code)
	}
	if rec := uiPost(t, h, "/pages/"+idStr+"/edit", s.token, pageForm(rev+1, "第一行\n第三行\n第四行"), nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("保存 v3 应 303，实际 %d：%s", rec.Code, rec.Body.String())
	}

	rec := doUI(t, h, "GET", "/pages/"+idStr+"/revisions", uiTestHost)
	if rec.Code != 200 {
		t.Fatalf("历史列表应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"历史版本", "rev " + strconv.Itoa(rev+2), "diff-add", "diff-del", "看差异"} {
		if !strings.Contains(body, want) {
			t.Fatalf("历史列表缺 %q：\n%s", want, body)
		}
	}
	// 最新一版（= 当前正文的留档）与当前版一致 → 不该显示差异
	if !strings.Contains(body, "与当前版一致") {
		t.Fatalf("最新留档应与当前版一致：\n%s", body)
	}

	// 单版：能看到那一版正文 + 与当前版的行级 diff
	rec = doUI(t, h, "GET", "/pages/"+idStr+"/revisions/"+strconv.Itoa(rev+1), uiTestHost)
	if rec.Code != 200 {
		t.Fatalf("单版应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	// html/template 会把 "+" 输出成 &#43;（转义是模板的行为，不是内容问题），断言前先解回
	body = html.UnescapeString(rec.Body.String())
	if !strings.Contains(body, "- 第二行") {
		t.Fatalf("v2 有、当前没有的行应显示为 - 行：\n%s", body)
	}
	if !strings.Contains(body, "+ 第四行") {
		t.Fatalf("当前有、v2 没有的行应显示为 + 行：\n%s", body)
	}

	// 不存在的版本 / 坏 id → 404
	if rec := doUI(t, h, "GET", "/pages/"+idStr+"/revisions/9999", uiTestHost); rec.Code != 404 {
		t.Fatalf("不存在的版本应 404，实际 %d", rec.Code)
	}
	if rec := doUI(t, h, "GET", "/pages/abc/revisions", uiTestHost); rec.Code != 404 {
		t.Fatalf("坏 id 应 404，实际 %d", rec.Code)
	}
}

// TestUILineDiff 行级 diff 的基本性质（不依赖 HTTP：模板/VM 都靠它）。
func TestUILineDiff(t *testing.T) {
	d := lineDiff("a\nb\nc", "a\nB\nc")
	add, del := diffStat(d)
	if add != 1 || del != 1 {
		t.Fatalf("改一行应是 +1/−1，实际 +%d/−%d：%+v", add, del, d)
	}
	if d[0].Op != " " || d[0].Text != "a" {
		t.Fatalf("首行不变应放在最前：%+v", d)
	}
	if same := lineDiff("同一段\n正文", "同一段\n正文"); len(same) != 2 {
		t.Fatalf("完全相同应原样返回两行：%+v", same)
	} else if add, del := diffStat(same); add != 0 || del != 0 {
		t.Fatalf("完全相同不该有差异行：+%d/−%d", add, del)
	}
	// 尾部换行不该造出多余空行
	if got := splitLines("x\n"); len(got) != 1 {
		t.Fatalf("末尾换行不该产生空行：%v", got)
	}
	// 超大输入走整段替换（保住"能看出来变了"）
	big := strings.Repeat("行\n", diffLineLimit+10)
	if d := lineDiff(big, big+"新行\n"); len(d) == 0 {
		t.Fatal("超大输入也要有差异输出")
	}
}

// TestUINoteEdit 笔记编辑：写入 + prev_text 留旧值 + 状态迁移 + 陈旧 updated_at 冲突。
func TestUINoteEdit(t *testing.T) {
	s := newTestUI(t)
	h := s.routes()
	seedMemoryLayers(t, s.db.Path())

	rows := uiJSON(t, h, "/api/notes").(map[string]any)["rows"].([]any)
	if len(rows) == 0 {
		t.Fatal("fixture 里应有笔记")
	}
	nid := int64(rows[0].(map[string]any)["id"].(float64))
	idStr := strconv.FormatInt(nid, 10)

	rec := doUI(t, h, "GET", "/notes/"+idStr+"/edit", uiTestHost)
	if rec.Code != 200 {
		t.Fatalf("笔记编辑页应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	form := rec.Body.String()
	for _, want := range []string{`name="text"`, `name="at"`, `name="kind"`, `name="state"`, `action="/notes/` + idStr + `/edit"`} {
		if !strings.Contains(form, want) {
			t.Fatalf("编辑表单缺 %q：\n%s", want, form)
		}
	}

	db, err := store.Open(s.dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	before, err := db.NotesByIDs([]int64{nid})
	if err != nil {
		t.Fatalf("读笔记: %v", err)
	}
	cur := before[nid]
	updatedAt := strconv.FormatInt(cur.UpdatedAt, 10)
	db.Close()

	// 正常保存：正文改了、旧正文进 prev_text、updated_at 变了
	rec = uiPost(t, h, "/notes/"+idStr+"/edit", s.token, url.Values{
		"text":    {"改过的正文：沙箱里跑构建必须走 tools/sandbox.sh"},
		"kind":    {"convention"},
		"state":   {"accepted"},
		"project": {cur.Project},
		"at":      {updatedAt},
	}, nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("保存应 303，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "ok=note-save") {
		t.Fatalf("回执应是 note-save，实际 %q", loc)
	}
	db2, err := store.OpenRead(s.dbPath)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	after, _ := db2.NotesByIDs([]int64{nid})
	db2.Close()
	got := after[nid]
	if !strings.Contains(got.Text, "改过的正文") {
		t.Fatalf("正文没写进去：%q", got.Text)
	}
	if got.PrevText != cur.Text {
		t.Fatalf("旧正文应留进 prev_text：%q ≠ %q", got.PrevText, cur.Text)
	}

	// 拿着旧 updated_at 再存：冲突页（200 + 提示），且不写库
	rec = uiPost(t, h, "/notes/"+idStr+"/edit", s.token, url.Values{
		"text": {"我本地的第二份修改"},
		"at":   {updatedAt},
	}, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "刚被改过") {
		t.Fatalf("陈旧版本应给冲突页，实际 %d：%s", rec.Code, rec.Body.String())
	}
	db3, err := store.OpenRead(s.dbPath)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	final, _ := db3.NotesByIDs([]int64{nid})
	db3.Close()
	if strings.Contains(final[nid].Text, "第二份修改") {
		t.Fatalf("冲突时不能写库，实际：%q", final[nid].Text)
	}

	// 缺 at / 空正文：400；未知 id：404
	if rec := uiPost(t, h, "/notes/"+idStr+"/edit", s.token, url.Values{"text": {"x"}}, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("缺 at 应 400，实际 %d", rec.Code)
	}
	if rec := uiPost(t, h, "/notes/"+idStr+"/edit", s.token, url.Values{"text": {"  "}, "at": {"1"}}, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("空正文应 400，实际 %d", rec.Code)
	}
	if rec := doUI(t, h, "GET", "/notes/999999/edit", uiTestHost); rec.Code != http.StatusNotFound {
		t.Fatalf("未知笔记应 404，实际 %d", rec.Code)
	}
}
