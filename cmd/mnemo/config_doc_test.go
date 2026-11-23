package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/retrieve"
)

// TestEveryEnvKeyIsDiscoverable 代码里每一个 MNEMO_* 键都必须**能被用户查到**：
// 要么在排序旋钮注册表里（`mnemo config weights all` 会打印），要么写进了 README/docs。
//
// 为什么要有这条（与 P0 的死键同族）：README 说"配置三处"，但真实配置面是一堆隐式环境变量。
// 隐形的旋钮有两个方向的害处 ——
//   - 用户不知道怎么调（只能读源码）；
//   - 我们自己在 calibrate/tests 里写错键名也没人发现（P0 就是 `MNEMO_NOTE_W` 全仓无人读）。
//
// 已知边界：键放在变量里再传进去的（`getenv(k)`）扫不到；这跟注册表测试同一个限制。
func TestEveryEnvKeyIsDiscoverable(t *testing.T) {
	root := filepath.Join("..", "..")
	inCode := envKeys(t, root)
	if len(inCode) < 50 {
		t.Fatalf("只扫到 %d 个键，AST 扫描大概率坏了", len(inCode))
	}

	registered := map[string]bool{}
	for _, w := range retrieve.Weights() {
		registered[w.Key] = true
	}
	documented := docText(t, root)

	var missing []string
	for key, pos := range inCode {
		if registered[key] {
			continue
		}
		if strings.Contains(documented, key) {
			continue
		}
		missing = append(missing, key+"（"+pos+"）")
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("这些键既不在注册表也没写进文档（用户只能读源码才知道）：\n  %s",
			strings.Join(missing, "\n  "))
	}
}

// envKeys 扫全仓非测试 .go 文件，收集所有作为"读环境变量的调用"的 MNEMO_ 字面量 → 位置。
func envKeys(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (strings.HasPrefix(name, ".") || name == "testdata" || name == "dist" || name == "bin") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		af, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("解析 %s: %v", path, err)
		}
		ast.Inspect(af, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			name := ""
			switch f := call.Fun.(type) {
			case *ast.Ident:
				name = f.Name
			case *ast.SelectorExpr:
				name = f.Sel.Name
			}
			if !strings.Contains(strings.ToLower(name), "env") {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			key, err := strconv.Unquote(lit.Value)
			if err != nil || !strings.HasPrefix(key, "MNEMO_") {
				return true
			}
			out[key] = fset.Position(call.Pos()).String()
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("扫 %s: %v", root, err)
	}
	return out
}

// docText README + docs/*.md 的全文（"这个键写没写进文档"的判据）。
func docText(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	paths, err := filepath.Glob(filepath.Join(root, "docs", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	paths = append(paths, filepath.Join(root, "README.md"))
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("读 %s: %v", p, err)
		}
		b.Write(raw)
	}
	if b.Len() < 10000 {
		t.Fatalf("文档只有 %d 字节，路径大概率不对", b.Len())
	}
	return b.String()
}
