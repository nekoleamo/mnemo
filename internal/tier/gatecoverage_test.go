package tier

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// 这套测试守的是**表 ↔ 代码**这一环。同包里的其它用例只检查表自身自洽
// （key 唯一、Kind 合法、pro 是 base 超集），它们挡不住下面这件事：
//
//	今天加一条要模型的新路，只在 All 里登记、任何入口都不写闸门 —— 表内测试全绿。
//
// 而 2026-11-24 的边界失守正是这个形状：文档写着"base 零模型"，主链路却在调模型。
// 所以这里把源码扫一遍，把"表里登记的能力"和"代码里真的拦它的地方"对齐：
//
//	TestProCapsAreGatedInCode     ProCaps（要模型 + Gate=pro）的每个 key，必须在闸门函数的实参里出现
//	                             （或在 llmauto 那种"能力表 + 通用闸门"的文件里登记）
//	TestGateKeysAreRegistered    代码里当能力 key 用的字面量必须登记过（挡住拼错/改名漏改）
//	TestNoRawTierCompare         internal/tier 包外禁止 `x == tier.Pro` 这类裸比较
//
// 三条都是"加新通道时立刻变红"，而不是"读代码时希望有人记得"。

// gateFuncs 闸门函数名：能力 key 以字面量实参出现在这些调用里，才算"代码里真的拦了"。
var gateFuncs = map[string]bool{
	"requireTierFor": true, // cmd/mnemo/tiergate.go：档位闸门（返回可执行的下一步）
	"requireCap":     true, // cmd/mnemo/tiergate.go：档位 + 能力开关两道闸
	"llmBlocked":     true, // cmd/mnemo/llmauto.go：档位 + 能力开关 + LLM 通道三道闸
	"Allows":         true, // internal/tier：这张表自己的判断
	"Usable":         true, // internal/tier：按 key 判当前档位（替代 `== tier.Pro`）
	"UsableIn":       true,
}

// tableDriven 闸门由**能力表**驱动、静态扫不到字面量实参的能力：key 在步骤表里，
// 真正的拦在 `llmBlocked(db, s.Key)` 那一处（key 是变量）。
//
// 只放真的是这个形状的能力。谁往这里加一行，等于声称"这个 key 就登记在右边那个文件里、
// 而那个文件确实调用了通用闸门" —— 测试两边都会核。
var tableDriven = map[string]string{
	"synth-generate": "cmd/mnemo/llmauto.go",
}

// skipDirs 不参与扫描的目录（产物、备份、第三方）。
var skipDirs = map[string]bool{
	".git": true, ".backups": true, "dist": true, "data": true, "tmp": true, "node_modules": true,
}

type codeScan struct {
	files      int
	gated      map[string]string // 能力 key → 第一次被闸门拦下的位置
	keyTables  map[string]string // 能力 key → 在"通用闸门"文件里登记的 key 表位置
	unknownKey map[string]string // 当能力 key 用、但 All 里没登记
	rawCompare []string          // internal/tier 包外的 `tier.Pro` / `tier.Base` 比较
}

// scanCode 扫整个模块的非测试代码。root = 仓库根（本包在 internal/tier 下）。
func scanCode(t *testing.T) codeScan {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	res := codeScan{
		gated:      map[string]string{},
		keyTables:  map[string]string{},
		unknownKey: map[string]string{},
	}
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		src, rerr := os.ReadFile(path)
		if rerr != nil {
			t.Fatalf("读 %s：%v", rel, rerr)
		}
		f, perr := parser.ParseFile(fset, path, src, parser.ParseComments)
		if perr != nil {
			t.Fatalf("解析 %s：%v", rel, perr)
		}
		res.files++
		scanFile(fset, f, src, rel, &res)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.files < 50 {
		// 走到这里说明路径算错了/被 skip 了 —— 空扫一遍会让三条规则全部"通过"。
		t.Fatalf("只扫到 %d 个文件，基本肯定是路径错了（期望整个模块）", res.files)
	}
	return res
}

func scanFile(fset *token.FileSet, f *ast.File, src []byte, rel string, res *codeScan) {
	pos := func(n ast.Node) string {
		p := fset.Position(n.Pos())
		return rel + ":" + itoa(p.Line)
	}
	inTierPkg := strings.HasPrefix(rel, "internal/tier/")

	// 两道要按文件决断的东西：①这个文件里有没有"通用闸门"（key 由变量传入）；
	// ②文件里出现的 `Key: "…"`（llmauto 的能力表就是这么登记的）。
	genericGate := false
	declaredKeys := map[string]string{}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.KeyValueExpr:
			if id, ok := x.Key.(*ast.Ident); ok && id.Name == "Key" {
				if lit, ok := x.Value.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					declaredKeys[unquote(lit.Value)] = pos(x)
				}
			}
		case *ast.CallExpr:
			name := callName(x.Fun)
			if !gateFuncs[name] {
				return true
			}
			for _, a := range x.Args {
				if _, isLit := a.(*ast.BasicLit); !isLit {
					genericGate = true // requireTierFor(t, key) / llmBlocked(db, s.Key)
				}
			}
		}
		return true
	})

	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			name := callName(x.Fun)
			if !gateFuncs[name] {
				return true
			}
			for _, a := range x.Args {
				lit, ok := a.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				key := unquote(lit.Value)
				if _, known := Lookup(key); !known {
					if _, seen := res.unknownKey[key]; !seen {
						res.unknownKey[key] = pos(x) + "（" + name + " 的实参）"
					}
					continue
				}
				if _, ok := res.gated[key]; !ok {
					res.gated[key] = pos(x) + "（" + name + "）"
				}
			}
		case *ast.BinaryExpr:
			// 裸比较，两种写法治标不治本地绕过能力表：
			//   tier.Resolve(db.Tier()) == tier.Pro   （常量比较）
			//   tier != "pro"                          （字符串比较，连类型都不经过）
			if inTierPkg {
				return true
			}
			if x.Op != token.EQL && x.Op != token.NEQ {
				return true
			}
			for _, side := range []ast.Expr{x.X, x.Y} {
				hit := false
				switch v := side.(type) {
				case *ast.SelectorExpr:
					if pkg, ok := v.X.(*ast.Ident); ok && pkg.Name == "tier" &&
						(v.Sel.Name == "Pro" || v.Sel.Name == "Base") {
						hit = true
					}
				case *ast.BasicLit:
					k := unquote(v.Value)
					if v.Kind == token.STRING && (k == "pro" || k == "base") {
						hit = true
					}
				}
				if hit {
					res.rawCompare = append(res.rawCompare,
						pos(x)+"："+exprText(fset, src, x)+" → 用 tier.Usable(src, \"能力key\") 或 tier.IsPro(t)")
					break
				}
			}
		}
		return true
	})

	if genericGate {
		for k, at := range declaredKeys {
			if _, known := Lookup(k); !known {
				continue // 不是能力 key 的 Key: 字段（别的结构体），不归这条规则管
			}
			if _, ok := res.keyTables[k]; !ok {
				res.keyTables[k] = at
			}
		}
	}
}

// TestProCapsAreGatedInCode 只在 pro 才有的能力（要模型的 + Gate=pro），必须在代码里真的被闸门拦住。
func TestProCapsAreGatedInCode(t *testing.T) {
	res := scanCode(t)
	var missing []string
	for _, c := range ProCaps() {
		if at, ok := res.gated[c.Key]; ok {
			_ = at
			continue
		}
		if want, ok := tableDriven[c.Key]; ok {
			if at, found := res.keyTables[c.Key]; found && strings.HasPrefix(at, want+":") {
				continue
			}
			missing = append(missing, c.Key+"（"+c.Name+"）：tableDriven 里写着闸门在 "+want+
				"，但那文件里没扫到通用闸门 + 这条 key（扫描结果："+res.keyTables[c.Key]+"）")
			continue
		}
		missing = append(missing, c.Key+"（"+c.Name+"）")
	}
	// 反向：tableDriven 别留僵尸条目（能力被删/改名后这里会烂掉）。
	for k := range tableDriven {
		if _, ok := Lookup(k); !ok {
			t.Fatalf("tableDriven 里的 %q 已经不在 internal/tier.All 了，删掉这一行", k)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		t.Fatalf("这些能力只在 pro 档（Kind 要模型 或 Gate=pro），但代码里没有任何闸门拦它：\n  %s\n"+
			"闸门函数：tier.Usable / tier.UsableIn / tier.Allows / requireTierFor / llmBlocked；\n"+
			"base 档的承诺靠这一步兜住 —— 没有闸门，base 档就会真的调到模型。",
			strings.Join(missing, "\n  "))
	}
}

// TestGateKeysAreRegistered 代码里当能力 key 用的字符串必须登记过。
//
// 挡的是"改名漏改"和"拼错"：requireTierFor(db, "page-llmm") 今天只会静默返回
// "能力没登记"的错误，看着像功能坏了；这里直接按源码报出来。
func TestGateKeysAreRegistered(t *testing.T) {
	res := scanCode(t)
	if len(res.unknownKey) == 0 {
		return
	}
	var lines []string
	for k, at := range res.unknownKey {
		lines = append(lines, "\""+k+"\" → "+at)
	}
	sort.Strings(lines)
	t.Fatalf("这些字面量被当成能力 key 传给闸门，但 internal/tier.All 里没有：\n  %s\n"+
		"要么在 All 里登记，要么改成正确的 key（未登记 = 不许用，这是有意的）。",
		strings.Join(lines, "\n  "))
}

// TestNoRawTierCompare internal/tier 包外禁止裸比较档位。
//
// 为什么：`tier.Resolve(db.Tier()) == tier.Pro` 把"哪一档"写死在调用点，
// 能力换档/改 Kind 时它一动不动 —— 2026-11-24 的边界失守就是这么发生的。
// 该问能力就问 `tier.Usable(src, "key")`，该问档位就问 `tier.IsPro(t)`。
func TestNoRawTierCompare(t *testing.T) {
	res := scanCode(t)
	if len(res.rawCompare) == 0 {
		return
	}
	sort.Strings(res.rawCompare)
	t.Fatalf("包外还有 %d 处裸比较档位：\n  %s", len(res.rawCompare), strings.Join(res.rawCompare, "\n  "))
}

// callName 调用的函数名（`tier.Allows` 取 "Allows"）。
func callName(fun ast.Expr) string {
	switch x := fun.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return x.Sel.Name
	}
	return ""
}

// unquote 去掉 Go 字符串字面量的引号（能力 key 都是纯 ASCII，不需要反转义）。
func unquote(s string) string { return strings.Trim(s, "`\"") }

// exprText 表达式在源码里的原文（只为报错时人能一眼认出来源行）。
func exprText(fset *token.FileSet, src []byte, e ast.Expr) string {
	p0 := fset.Position(e.Pos()).Offset
	p1 := fset.Position(e.End()).Offset
	if p0 < 0 || p1 > len(src) || p0 >= p1 {
		return "<表达式>"
	}
	return strings.Join(strings.Fields(string(src[p0:p1])), " ")
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
