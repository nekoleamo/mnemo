package retrieve

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// isEnvCall 判断一个调用是不是"读环境变量"：getenv(...) / os.Getenv(...) / envFloat(...) 等。
func isEnvCall(call *ast.CallExpr) bool {
	switch f := call.Fun.(type) {
	case *ast.Ident:
		return strings.Contains(strings.ToLower(f.Name), "env")
	case *ast.SelectorExpr:
		return strings.Contains(strings.ToLower(f.Sel.Name), "env")
	}
	return false
}

// TestRegistryCoversCode 注册表与代码不许漂移（用 go/ast 扫真实调用点）。
//
// 两个方向都要挡：
//   - 代码里有 `envFloat("MNEMO_X", …)` 但注册表没登记 → 旋钮是隐形的（这就是 review §P2-1）；
//   - 注册表登记了 MNEMO_Y 但没人用 → 文档在骗人。
//
// 这条比"人肉对一遍文档"可靠得多，也是这个项目对"配置三处"那句话的兑现方式。
func TestRegistryCoversCode(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	// 2026-11-29（A2）：embedding 的配置解析搬到了 internal/vector（docs 包也要用，
	// 而 retrieve 已经 import docs，反向引用成环）。注册表仍在本包，所以扫描要跟过去 ——
	// 否则 MNEMO_EMBED_* 会变成"登记了但代码里没人读"的假警报。
	moved, err := filepath.Glob(filepath.Join("..", "vector", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, moved...)
	fset := token.NewFileSet()
	inCode := map[string]string{} // key → 文件:行
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatalf("解析 %s: %v", f, err)
		}
		ast.Inspect(af, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if !isEnvCall(call) {
				return true
			}
			if len(call.Args) == 0 {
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
			inCode[key] = fset.Position(call.Pos()).String()
			return true
		})
	}
	if len(inCode) < 20 {
		t.Fatalf("只扫到 %d 个旋钮，解析大概率有问题", len(inCode))
	}
	var missing []string
	for key, pos := range inCode {
		if _, ok := WeightSpecOf(key); !ok {
			missing = append(missing, key+"（"+pos+"）")
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("这些旋钮在代码里但注册表没登记（隐形的配置 = 文档失真）：\n  %s",
			strings.Join(missing, "\n  "))
	}
	var stale []string
	for _, w := range Weights() {
		if _, ok := inCode[w.Key]; !ok {
			stale = append(stale, w.Key)
		}
	}
	sort.Strings(stale)
	if len(stale) > 0 {
		t.Fatalf("注册表登记了但代码里没人读（文档在骗人）：\n  %s", strings.Join(stale, "\n  "))
	}
}

// TestRegistryDefaultsMatchLiterals 登记的字面量默认值必须与实际调用点一致。
//
// 只比对"调用点第二个参数是数字字面量"的那些（用常量的调用点靠常量本身保证，
// 例如 noteDefaultW）。这样"改了调用点忘了改文档"会被抓住。
func TestRegistryDefaultsMatchLiterals(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	fset := token.NewFileSet()
	checked := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(af, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) < 2 {
				return true
			}
			if !isEnvCall(call) {
				return true
			}
			keyLit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || keyLit.Kind != token.STRING {
				return true
			}
			key, _ := strconv.Unquote(keyLit.Value)
			spec, ok := WeightSpecOf(key)
			if !ok {
				return true
			}
			defLit, ok := call.Args[1].(*ast.BasicLit)
			if !ok {
				return true // 常量默认值，跳过
			}
			got := strings.TrimSpace(defLit.Value)
			if strings.HasPrefix(got, `"`) {
				got, _ = strconv.Unquote(got)
			}
			if !sameDefault(got, spec.Default) {
				t.Fatalf("%s 的默认值不一致：代码 %s / 注册表 %s（改一处忘另一处）", key, got, spec.Default)
			}
			checked++
			return true
		})
	}
	if checked < 10 {
		t.Fatalf("只比对到 %d 处字面量默认值，解析大概率有问题", checked)
	}
}

// sameDefault 比默认值：数字按数值比（0.040 与 0.04 是同一个默认值），其余按字符串。
func sameDefault(a, b string) bool {
	if a == b {
		return true
	}
	fa, errA := strconv.ParseFloat(a, 64)
	fb, errB := strconv.ParseFloat(b, 64)
	return errA == nil && errB == nil && fa == fb
}

// TestRegistryIntegrity 注册表自身：key 唯一、kind 合法、有说明。
func TestRegistryIntegrity(t *testing.T) {
	seen := map[string]bool{}
	for _, w := range Weights() {
		if seen[w.Key] {
			t.Fatalf("重复登记：%s", w.Key)
		}
		seen[w.Key] = true
		if !strings.HasPrefix(w.Key, "MNEMO_") {
			t.Fatalf("key 必须以 MNEMO_ 开头：%s", w.Key)
		}
		if w.Doc == "" || w.Channel == "" {
			t.Fatalf("%s 缺 channel/doc（注册表的价值就在这两列）", w.Key)
		}
		switch w.Kind {
		case "float", "int", "string":
		default:
			t.Fatalf("%s 的 kind 不合法：%s", w.Key, w.Kind)
		}
	}
	_ = os.Getenv
}

// TestCalibRangesAreSane 可校准候选值的三条不变量。
//
// 为什么要有（P0 的死键事故同族）：候选值以前手写在 cmd/mnemo/calibrate.go，与这里只能
// "包含"、无法保证一致 —— 于是出现过三个键全仓无人读、9 个维度里 3 个空转。现在候选值
// 跟旋钮同处一个文件，用测试钉死"别写歪"：
//   - 每个可校准键都必须是注册表里的真旋钮（否则就是死键）；
//   - 候选值至少 2 个（坐标上升要有得选）、不重复（重复等于白跑）；
//   - **必须包含默认值**（否则校准回不到默认，起点也不算"生产默认值"）。
func TestCalibRangesAreSane(t *testing.T) {
	if len(calibRanges) < 5 {
		t.Fatalf("可校准旋钮只有 %d 个，是不是表被写坏了", len(calibRanges))
	}
	for key, rng := range calibRanges {
		spec, ok := WeightSpecOf(key)
		if !ok {
			t.Fatalf("%s 不在注册表里 —— 校准维度会空转", key)
		}
		if len(rng) < 2 {
			t.Fatalf("%s 只有 %d 个候选值，坐标上升无从选择", key, len(rng))
		}
		seen := map[float64]bool{}
		for _, v := range rng {
			if seen[v] {
				t.Fatalf("%s 的候选值 %v 重复", key, v)
			}
			seen[v] = true
		}
		def, err := strconv.ParseFloat(spec.Default, 64)
		if err != nil {
			t.Fatalf("%s 的默认值 %q 不是数字，没法当校准起点", key, spec.Default)
		}
		if !seen[def] {
			t.Fatalf("%s 的候选值 %v 不含默认值 %v（校准会回不到默认）", key, rng, def)
		}
	}
	// 顺序来自注册表：同一份注册表两次取到的序列必须一致（校准日志可复现）
	first := strings.Join(CalibKeys(), ",")
	if second := strings.Join(CalibKeys(), ","); first != second {
		t.Fatalf("CalibKeys 顺序不稳定：%s vs %s", first, second)
	}
}
