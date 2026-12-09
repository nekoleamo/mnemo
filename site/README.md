# site/ —— 官网（纯静态，零外部资源）

```
site/
├── index.html       中文首页
├── en/index.html    英文首页（同一份 style.css，<body class="lang-en"> 把 h1 放到 88px）
├── style.css        全部样式（令牌 + 通用组件 + 本站组件，四段拼一个文件）
└── README.md        本文件
```

## 发布路径

`https://nekoleamo.github.io/mnemo/`（中文）、`https://nekoleamo.github.io/mnemo/en/`（英文）。
发布由 `.github/workflows/pages.yml` 做：`site/**` 或 `README*.md` 有改动 → 注入版本号 → 跑门禁 →
`upload-pages-artifact(site)` → `deploy-pages`。仓库设置只需做一次：**Settings → Pages → Source = GitHub Actions**。

> 为什么不用 `gh-pages` 分支：那样每次发布都会产生一个只有构建产物的提交，`git log` 里看不出站点改了什么；
> Actions 直接发 artifact，`site/` 就是唯一真相。

## 版本号注入（别手改）

首页里版本出现两次（顶栏 `.ver`、页脚 `.mark`），都写成 `data-version` 的文本节点：

```html
<span class="ver" data-version>v0.5.6</span>
```

workflow 用 `sed -i 's/data-version>[^<]*</data-version>vX.Y.Z</'` 按 tag 注入。
**本地看到的版本可能落后**（它是最后一次手写的占位），线上永远等于 tag —— 别为了让本地好看去改它，
改了下次发版会被覆盖，而且两份数会短暂不一致。

## 本地预览

```bash
python3 -m http.server -d site 8000     # 然后开 http://127.0.0.1:8000/
```

直接双击 `index.html` 也行（没有构建、没有 AJAX，`file://` 下样式与脚本都能跑）。

## 自检（改完必须跑）

```bash
python3 scripts/check-site.py        # 零外部资源 / 对比度 / 九个区块 / 统计条数字
python3 scripts/precheck-public.py --offline   # 站点也会被扫（私有词、真会话 id、家密钥形态）
impeccable detect site/              # 设计反模式（可选；实跑 0 条，留 1 条 advisory：正文 em-dash 16 处）
```

那条 advisory（`em-dash-overuse`）**有意不修**：文案里的破折号是作者写的，不是生成痕迹；
要它闭嘴就加 `--no-advisory`。⚠️ `impeccable detect site/` 只对纯 `.css` 部分规则生效
（需要解析 DOM 的规则会跳过），要全量就把 dev server 地址或构建后的 `.html` 给它。

2026-12-09 它报过一条**真**问题：三个带字的按钮 hover 底用的是 `--brand-light`（#2f8a70），
白字压上去只有 4.03:1（低于 AA 4.5）—— 现在带字的 hover 底单列 `--brand-hover`
（浅色档 #14594a = 7.87:1，深色档仍用亮一档 #8ee0c6，因为那边字是深墨），
`check-site.py` 里也跟着加了两条断言。`--brand-light` 自此只给图形/描边用。

`check-site.py` 钉住四件事，其中两件是最容易在改版时悄悄破的：

- **零外部资源**：一旦引了 CDN / 第三方字体 / 统计脚本，站点的隐私承诺（`SECURITY.md` 里写着
  "无统计、无 Cookie、无第三方字体"）就假了；
- **对比度**：品牌四档 + 两档 hover 底在纸色与深色底上的实际比值。改色必须重算；
  `--brand-light` 只做图形/描边的 hover 表面，**带字的按钮 hover 底用 `--brand-hover`**。

浏览器侧的量法（无头 Chrome，两页都要）：

```bash
"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" --headless --disable-gpu \
  --window-size=500,900 --virtual-time-budget=3000 --dump-dom "file://$PWD/site/index.html" \
  | grep -o '<title>[^<]*</title>'      # 需要先临时插一段把 scrollWidth/clientWidth 写进 title 的脚本
```

⚠️ 无头 Chrome 的**最小视口宽是 500px**：给它 `--window-size=390,...` 仍然报 500 宽。
所以移动端溢出的判据是"500px 下 `scrollWidth == clientWidth`"，不是"390 下"。

## 回滚

`site/` 全是静态文件：`git revert <提交>` 后重跑 pages workflow（`workflow_dispatch`）即可。
线上出问题时也可以先 `Settings → Pages → Source = None` 立刻下线，再慢慢查。

## 样式从哪来

骨架来自一份**仓外**的排版蓝本（纸感排版的落地页：粘顶药丸导航 + hero 双栏 + 全宽终端窗 +
衬线数字条），本仓只改了两件事：品牌四档换成 mnemo 的绿、中文标题尺寸降到 64px（`-0.02em`）。
蓝本本身不进仓库（它带着别的产品的文案与私有路径），要复用时改 `--brand` 一族与
`.install` / `.term` / `.stats` / `.frag` 四组内容即可，组件层不用重写。