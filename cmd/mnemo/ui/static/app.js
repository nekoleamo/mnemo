// mnemo ui 的前端只做四件事（M1 的硬约束，见方案 §T7）：
//   1. 搜索防抖 300ms      —— 表单本身能用，禁用 JS 也能按回车
//   2. j / k 上下移动       —— 键盘浏览列表
//   3. y 复制当前行 id      —— 贴到终端里跑 mnemo 命令
//   4. <details> 记住展开态 —— 会话详情里折叠长正文
//
// 超出这四件事就该改成服务端 <form>（无 JS 可用），或记进 M3/M4。
// 这里不发任何请求、不拼 URL、不解析 JSON：数据一律由服务端渲染好。
(() => {
  "use strict";

  const LS_OPEN = "mnemo.ui.details";

  // ---------- 1) 搜索防抖 300ms ----------
  for (const input of document.querySelectorAll('form.filters input[type="search"]')) {
    let timer = 0;
    input.addEventListener("input", () => {
      clearTimeout(timer);
      // 1 个字符不值一次服务端查询（中文输入法组字期间也会反复触发 input）
      if (input.value.trim().length < 2) return;
      timer = setTimeout(() => {
        if (input.form && typeof input.form.requestSubmit === "function") {
          input.form.requestSubmit();
        }
      }, 300);
    });
  }

  // ---------- 2) j / k 移动 + 3) y 复制 id ----------
  const rows = () => Array.from(document.querySelectorAll("[data-row]"));
  let cur = -1;

  const focusRow = (i) => {
    const list = rows();
    if (!list.length) return;
    const next = Math.max(0, Math.min(list.length - 1, i));
    if (cur >= 0 && list[cur]) list[cur].classList.remove("focus");
    cur = next;
    const el = list[cur];
    el.classList.add("focus");
    el.scrollIntoView({ block: "nearest" });
  };

  const toast = (msg) => {
    const el = document.createElement("div");
    el.className = "toast";
    el.textContent = msg;
    document.body.appendChild(el);
    setTimeout(() => el.remove(), 1200);
  };

  document.addEventListener("keydown", (ev) => {
    // 在输入框里打字时不当快捷键用
    const t = ev.target;
    if (t && (t.tagName === "INPUT" || t.tagName === "TEXTAREA" || t.isContentEditable)) return;
    if (ev.metaKey || ev.ctrlKey || ev.altKey) return;

    switch (ev.key) {
      case "j":
        ev.preventDefault();
        focusRow(cur < 0 ? 0 : cur + 1);
        break;
      case "k":
        ev.preventDefault();
        focusRow(cur < 0 ? 0 : cur - 1);
        break;
      case "y": {
        const list = rows();
        const el = cur >= 0 ? list[cur] : null;
        const id = el && el.dataset.id;
        if (!id) return;
        ev.preventDefault();
        if (navigator.clipboard && navigator.clipboard.writeText) {
          navigator.clipboard.writeText(id).then(
            () => toast("已复制 " + id),
            () => toast("复制失败（浏览器不给权限）"),
          );
        } else {
          toast("这个浏览器不支持复制");
        }
        break;
      }
      default:
        break;
    }
  });

  // ---------- 4) <details> 记住展开态 ----------
  const readState = () => {
    try {
      return JSON.parse(localStorage.getItem(LS_OPEN) || "{}");
    } catch {
      return {};
    }
  };
  const writeState = (state) => {
    try {
      localStorage.setItem(LS_OPEN, JSON.stringify(state));
    } catch {
      /* 隐私模式下写不了：记住展开态是锦上添花，失败就算了 */
    }
  };

  const details = document.querySelectorAll("details[data-key]");
  if (details.length) {
    const state = readState();
    for (const d of details) {
      const saved = state[d.dataset.key];
      if (typeof saved === "boolean") d.open = saved;
      d.addEventListener("toggle", () => {
        const s = readState();
        s[d.dataset.key] = d.open;
        writeState(s);
      });
    }
  }
})();
