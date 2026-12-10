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
#
# 体积那一格**从 README 现读**（2026-12-11 审查）：写死 17.7 的后果是"发版后产物变 17.8，
# 这条门禁仍按旧值判绿"，然后站点与 README 长期各说一套（v0.5.9 就是这样）。
# 依赖数 / 工具面字节同理由 check-docs-consistency 那几项盯着，这里只跟体积这一个会随发版变的数。
STAT_NUMBERS = ["17.7", "0", "6", "632", "8"]  # 第 0 格会被 readme_arm64_size() 覆盖


def readme_arm64_size():
    """README 里承诺的 darwin/arm64 产物体积（如 `17.8 MiB（darwin/arm64）`）。取不到返回 None。"""
    path = os.path.join(ROOT, "README.md")
    try:
        with open(path, encoding="utf-8") as f:
            text = f.read()
    except OSError:
        return None
    # 写法放宽到 check-docs-consistency.py 认的那几种（2026-12-11 审查）：README 里可能是
    # `17.8 MiB（darwin/arm64）`、`**17.8 MiB**（darwin/arm64）` 或 `17.8 MiB (darwin/arm64)`。
    # 只认一种的话，README 换成加粗形态后这里取不到 → 期望值空 → 门禁要么假绿要么拿旧常量判红。
    m = re.search(r"(\d+\.\d+)\s*MiB\**\s*[（(]\s*darwin/arm64[^）)]*[）)]", text)
    return m.group(1) if m else None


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

    # 1. 零外部资源：“会加载外部东西”的属性一律拦外域，<a href> 例外（文档链接不是资源）。
    #
    # 2026-12-09 审查：以前只看扩展名（`.css/.js/.woff/.png…`），`<script src="https://cdn.example/track">`
    # 这种不带扩展名的统计/信标地址就能绕过去 —— 而页面承诺的是"不采集访问统计、不加载任何第三方资源"。
    # 现在按**标签+属性**判：`src` 出现在任何元素上、或 `href` 出现在非 <a> 元素上（link/preload/iframe…），
    # 只要是外域/协议相对就是硬伤；外链一律只看 <a href>。
    for page in pages:
        html = read(os.path.join(SITE, page))
        hard, soft = [], []
        for tag_m in re.finditer(r"<([a-zA-Z][\w-]*)((?:[^>\"']|\"[^\"]*\"|'[^']*')*)>", html):
            tag = tag_m.group(1).lower()
            attrs = tag_m.group(2)
            for a_m in re.finditer(r'(src|href|data-src|poster)\s*=\s*["\']([^"\']+)["\']', attrs):
                attr, u = a_m.group(1).lower(), a_m.group(2).strip()
                if u.startswith(("data:", "mailto:", "#")):
                    continue
                ext = u.startswith(("http://", "https://", "//"))
                if not ext:
                    continue
                if tag == "a" and attr == "href":
                    # 锚文本的外链不是资源：只把非白名单域名记进备注，不进硬伤
                    if "github.com" not in u and "gitee.com" not in u:
                        soft.append(u)
                    continue
                hard.append(f"<{tag} {attr}={u}>")
        # 行内 style / <style> 里的 url(...) 同样算资源
        for m in re.finditer(r'url\(\s*["\']?([^)"\']+)', html):
            u = m.group(1).strip()
            if u.startswith(("http://", "https://", "//")):
                hard.append(f"url({u})")
        detail = "没有任何外域样式/脚本/字体/图片"
        if hard:
            detail = f"外域资源：{hard[:3]}"
        elif soft:
            detail += f"（锚文本外链 {len(soft)} 处，非资源）"
        add(f"零外部资源 · {page}", not hard, detail)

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
    #
    # 体积格从 README 现读；**读不到就不拿旧常量冒充**（2026-12-11 审查）：以前 size 为 None 时
    # want[0] 仍是写死的 "17.7"，README 一换写法就报「期望 17.7 / 实际 17.8」，还随页面循环重复两遍。
    size = readme_arm64_size()
    if size is None:
        add("数字条 · 体积期望值", False,
            "README 里取不到「X.Y MiB（darwin/arm64）」—— 体积格无法核对（不拿旧常量冒充）")
    for page in pages:
        html = read(os.path.join(SITE, page))
        m = re.search(r'<ul class="stats">(.*?)</ul>', html, re.S)
        if not m:
            add(f"数字条 · {page}", False, "找不到 .stats")
            continue
        got = re.findall(r"<b>([^<]+)</b>", m.group(1))
        if size is None:
            ok = got[1:] == STAT_NUMBERS[1:]
            add(f"数字条 · {page}", ok,
                f"{' / '.join(got)}（体积格未核：README 取不到）" if ok
                else f"期望 后四格 {' / '.join(STAT_NUMBERS[1:])}，实际 {' / '.join(got[1:])}")
            continue
        want = [size] + STAT_NUMBERS[1:]
        ok = got == want
        add(f"数字条 · {page}", ok,
            f"{' / '.join(got)}" if ok else f"期望 {' / '.join(want)}（体积取自 README），实际 {' / '.join(got)}")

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