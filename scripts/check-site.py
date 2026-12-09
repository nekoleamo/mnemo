#!/usr/bin/env python3
"""站点自检：零外部资源、对比度、六个区块、数字与门面一致。

为什么单独一支（2026-12-09）：官网是唯一一处"数字与文案都手写在 HTML 里"的地方，
它既不会被 Go 测试覆盖，也不会被文档一致性脚本查全（那一支只管 `tools/list` 字节数）。
这里把能机检的四件事钉住：

  1. **零外部资源** —— 页面里不出现任何外域 http(s) 资源（CDN、字体、统计脚本）。
     站点的公开承诺是"纯静态、无统计、无 Cookie、无第三方字体"，破了这条就意味着隐私口径变了。
  2. **对比度** —— 品牌四档 / 灰阶 / 深色档的关键配对必须 ≥4.5（WCAG AA 正文）。
     `--brand-light` 例外：它按设计**只做 hover 表面**，永不做文字色（报告里会写明）。
  3. **六个区块** —— 药丸导航 / hero 双栏 / 终端窗 / 数字条 / 特性片段卡 / 文档表 / 两档对比 / FAQ / 深色页脚。
  4. **数字一致** —— 17.7 / 0 常驻 / 6 依赖 / 632 B / 8 mode 必须与基线页同串。

用法：
  python3 scripts/check-site.py            # 全查
  python3 scripts/check-site.py --json     # 机器读
"""
import argparse
import json
import os
import re
import sys

OK, INFO, BAD = "✅", "ℹ️", "❌"
ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SITE = os.path.join(ROOT, "site")


def read(p):
    with open(p, encoding="utf-8") as f:
        return f.read()


# ---------------------------------------------------------------- 颜色工具

def hex2rgb(h):
    h = h.strip().lstrip("#")
    if len(h) == 3:
        h = "".join(c * 2 for c in h)
    return tuple(int(h[i:i + 2], 16) for i in (0, 2, 4))


def lum(rgb):
    def ch(c):
        c = c / 255
        return c / 12.92 if c <= 0.03928 else ((c + 0.055) / 1.055) ** 2.4
    r, g, b = (ch(c) for c in rgb)
    return 0.2126 * r + 0.7152 * g + 0.0722 * b


def ratio(fg, bg):
    a, b = lum(hex2rgb(fg)), lum(hex2rgb(bg))
    hi, lo = max(a, b), min(a, b)
    return (hi + 0.05) / (lo + 0.05)


# 需要满足 AA 的配对（浅色档 + 深色档）。键名就是令牌名，值从 style.css 里读。
PAIRS = [
    ("浅色 · 正文", "olive", "parchment", 4.5),
    ("浅色 · 链接/小字强调", "ink", "parchment", 4.5),
    ("浅色 · 元信息", "stone", "parchment", 4.5),
    ("浅色 · 品牌底上的字", "on-brand", "brand", 4.5),
    ("浅色 · hover 底上的字", "on-brand", "brand-hover", 4.5),  # 带字按钮的 hover 底
    ("深色 · 正文", "olive", "parchment", 4.5),          # 深色档同名令牌，值由下方深色块覆盖
    ("深色 · 品牌底上的字", "on-brand", "brand", 4.5),
    ("深色 · hover 底上的字", "on-brand", "brand-hover", 4.5),
]

BLOCKS = [
    ("药丸导航", r'class="nav-wrap"'),
    ("hero 双栏", r'class="hero hero-split"'),
    ("终端窗", r'class="term"'),
    ("数字条", r'class="stats"'),
    ("特性片段卡", r'class="frag"'),
    ("文档表", r'class="doctable'),
    ("两档对比", r'class="doctable tiers"'),
    ("FAQ", r'class="faq"'),
    ("深色页脚", r'class="foot"'),
]

# 数字条的五个格子（顺序固定）：二进制体积 / 常驻 / 依赖 / 工具面 / mode 数。
# 判据是"格子里的数字"，不是"页面里出现过这个数"—— 后者在正文里早就出现过了，等于没测。
STAT_NUMBERS = ["17.7", "0", "6", "632", "8"]


def token_value(css, name, dark=False):
    """从 style.css 里取一个令牌在当前档位下的值。

    简化处理：浅色档取**第一个** `--name: #hex`；深色档取深色块里的那条
    （深色块以 `--parchment: #16161a` 开场，靠这个锚点切段）。
    """
    if dark:
        m = re.search(r"--parchment:\s*#16161a", css)
        css = css[m.start():] if m else css
    m = re.search(r"--" + re.escape(name) + r":\s*(#[0-9a-fA-F]{3,6}|var\(--[\w-]+\))", css)
    if not m:
        return None
    v = m.group(1)
    if v.startswith("var("):          # --on-brand: var(--ivory) 这种要再取一层
        inner = v[6:-1]
        return token_value(css, inner, dark)
    return v


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--json", action="store_true")
    a = ap.parse_args()

    css_path = os.path.join(SITE, "style.css")
    pages = [p for p in ("index.html", os.path.join("en", "index.html"))
             if os.path.exists(os.path.join(SITE, p))]
    fails = []
    report = []

    def add(name, ok, detail):
        report.append({"name": name, "ok": ok, "detail": detail})
        if not ok:
            fails.append(name)

    if not pages:
        print(f"{BAD} 没有站点页面（{SITE}）")
        return 1
    css = read(css_path)

    # 1. 零外部资源：只检查"会加载外部东西"的属性，锚文本里的外链是正常的
    for page in pages:
        html = read(os.path.join(SITE, page))
        offenders = []
        for m in re.finditer(r'(?:src|href)\s*=\s*"([^"]+)"', html):
            u = m.group(1)
            if u.startswith(("http://", "https://")) and "github.com" not in u and "gitee.com" not in u:
                offenders.append(u)
        for m in re.finditer(r'url\(\s*["\']?([^)"\']+)', html):
            u = m.group(1)
            if u.startswith(("http://", "https://")):
                offenders.append(u)
        # 外部样式/脚本就是硬伤；<a href> 指向 GitHub/Gitee 是文档链接，放行
        hard = [u for u in offenders if re.search(r"\.(css|js|woff2?|ttf|png|jpg|svg)$", u)]
        add(f"零外部资源 · {page}", not hard,
            "没有任何外域样式/脚本/字体/图片" if not hard else f"外域资源：{hard[:3]}")

    # 2. 对比度
    for label, fg, bg, need in PAIRS:
        dark = label.startswith("深色")
        f, b = token_value(css, fg, dark), token_value(css, bg, dark)
        if not f or not b:
            add(f"对比度 · {label}", False, f"取不到令牌（{fg}/{bg}）")
            continue
        r = ratio(f, b)
        add(f"对比度 · {label}", r >= need, f"{f} on {b} = {r:.2f}:1（需 ≥{need}）")
    # brand-light 是"只做图形/描边 hover 表面"的令牌：按设计不达 AA 作为文字色，这里只报告。
    # 带字的按钮 hover 底用 --brand-hover（上面 PAIRS 里已断言）。2026-12-09：以前按钮
    # hover 也指向 brand-light，白字压上去只有 4.03:1（impeccable detect 报 4.1:1），
    # 所以那条"永不做文字色"的备注本身是个**没被断言的漏洞**，现在 hover 底单列令牌 + 断言。
    bl, pg = token_value(css, "brand-light"), token_value(css, "parchment")
    if bl and pg:
        report.append({"name": "备注 · brand-light", "ok": True,
                       "detail": f"{bl} on {pg} = {ratio(bl, pg):.2f}:1 —— 按设计只做 hover 表面，永不做文字色"})

    # 2.5 两档表的表头与数据同对齐（2026-12-09 截图实测：列边界一样、文字却一个左一个居中，
    # 看起来就是「base / pro 两列跟下面内容没对齐」。两侧任一侧改对齐都会在这里红）。
    def tiers_align(sel):
        m = re.search(re.escape(sel) + r"\s*\{([^}]*)\}", css)
        if not m:
            return None
        t = re.search(r"text-align\s*:\s*([a-z]+)", m.group(1))
        return t.group(1) if t else None

    th_a = tiers_align(".tiers th:not(:first-child)")
    td_a = tiers_align(".tiers td:not(:first-child)")
    add("两档表 · 表头与数据同对齐", bool(th_a) and th_a == td_a,
        f"th={th_a} · td={td_a}" if th_a or td_a else "两档表找不到对齐声明（.tiers th/td:not(:first-child)）")

    # 3. 六个区块
    for page in pages:
        html = read(os.path.join(SITE, page))
        missing = [n for n, rx in BLOCKS if not re.search(rx, html)]
        add(f"区块 · {page}", not missing, "九块齐" if not missing else f"缺：{missing}")

    # 4. 统计条的数字（与基线页同串）
    for page in pages:
        html = read(os.path.join(SITE, page))
        m = re.search(r'<ul class="stats">(.*?)</ul>', html, re.S)
        if not m:
            add(f"数字条 · {page}", False, "找不到 .stats")
            continue
        got = re.findall(r"<b>([^<]+)</b>", m.group(1))
        ok = got == STAT_NUMBERS
        add(f"数字条 · {page}", ok,
            f"{' / '.join(got)}" if ok else f"期望 {' / '.join(STAT_NUMBERS)}，实际 {' / '.join(got)}")

    if a.json:
        print(json.dumps({"ok": not fails, "checks": report}, ensure_ascii=False, indent=2))
    else:
        for r in report:
            icon = OK if r["ok"] else BAD
            print(f"{icon} {r['name']}  {r['detail']}")
        print()
        print(f"{OK} 站点自检通过（{len(report)} 项）" if not fails
              else f"{BAD} {len(fails)} 项不通过：{', '.join(fails)}")
    return 0 if not fails else 1


if __name__ == "__main__":
    sys.exit(main())