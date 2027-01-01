// mnemo-inject — 每轮把 mnemo 的召回压成一小段塞进上下文（"不叫也会来"的形态）。
//
// ⚠ 这个文件是 **mnemo setup 的内嵌模板**（`go test ./cmd/mnemo` 会校验它存在）；
// 装到 `~/.pi/agent/extensions/mnemo-inject.ts`。改这里 = 改所有新装机器。
// 版本标记（doctor 用它判断"装了但可能是手工旧版"）：mnemo-hook-version: 8
// 三道闸（缺一条都会让这层变成负担）：
//   1. MNEMO_INJECT=0 全局关（默认开，预算 1200 B ≈ 300 token）
//   2. prompt 少于 6 个字符不注入（"继续"、"ok" 这类追问查不出东西）
//   3. 子进程 300 ms 超时（实测冷启动 45~60 ms；超时即放弃，绝不阻塞主链路）
// 任何异常都静默：记忆是增强，不是依赖。
//
// 回滚：删掉这个文件即恢复 pull-only（mnemo 二进制不用动）。
import { execFileSync } from "node:child_process";
import { existsSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";

const HOME = homedir();
// 二进制与库路径**都由 `mnemo setup` 渲染成绝对路径**（占位符定义在 cmd/mnemo/hook.go）。
// 仓库里这份是源模板，占位符原样保留；装到 pi 那边的那份已经是真路径。
//
// 解析顺序：MNEMO_BIN（显式覆盖）→ 渲染进来的安装位 → PATH 里的 mnemo。
// 为什么不再写死某个仓库路径（2026-11-26 事故，2026-12-06 复核）：钩子曾指
// `~/Documents/Working/<某项目>/bin/mnemo`（别的机器的布局，本机根本不存在）→ 静默退到
// PATH 里的 v0.4.4 旧构建，而旧构建每轮 inject 会顺手 spawn maintain（写连接）→ 旧迁移链
// 把库升到 v8、删掉 session_vectors。真机唯一入口只能是**安装位**；仓库构建要靠显式
// `export MNEMO_BIN` 才生效（开发期自测），绝不进真机配置。
// 未渲染的占位符按空串处理 —— 否则会把字面量 "__MNEMO_DB__" 当成路径去 stat。
const RENDERED_BIN = "__MNEMO_BIN__";
const RENDERED_DB = "__MNEMO_DB__";
const live = (v: string) => (v.startsWith("__MNEMO_") ? "" : v);
const BIN = process.env.MNEMO_BIN || live(RENDERED_BIN) || "mnemo";
// 库路径与 mcp-adapter.json 里登记的那一个同源（都由 setup 渲染）：两边必须指向同一个库，
// 否则 MCP 召回与注入各说各话。
const DB = process.env.MNEMO_DB || live(RENDERED_DB) || join(HOME, ".mnemo", "mnemo.db");
const BUDGET = process.env.MNEMO_INJECT_BUDGET || "1200";
const TIMEOUT_MS = Number(process.env.MNEMO_INJECT_TIMEOUT_MS || "300");
const MIN_PROMPT = 6;

// MNEMO_INJECT_AUTO（P3 实验开关，**默认关**）：读本地 adopt 统计，连续 N 轮 0 采纳
// 就把预算 1200B 降到 600B（实测注入块头部 2~3 条已经覆盖大部分命中，掉预算换 token）。
// 统计来自 `mnemo feedback adopt --json --hook per_turn`（零模型、只读库）；**每次进程只查一次**
// （模块级缓存）—— 每轮 spawn 一次会把 300ms 预算吃掉一半。
// 开关关时不 spawn（行为逐字节不变）；统计取不到/不够 N 轮时保持默认预算（实验绝不改默认）。
const AUTO = process.env.MNEMO_INJECT_AUTO === "1";
const AUTO_MIN_ROUNDS = Number(process.env.MNEMO_INJECT_AUTO_N || "5");
const AUTO_BUDGET = "600";
let autoBudget: string | undefined;

function effectiveBudget(): string {
  if (!AUTO) return BUDGET;
  if (autoBudget === undefined) {
    autoBudget = "";
    try {
      const raw = execFileSync(
        BIN,
        ["feedback", "adopt", "--db", DB, "--json", "--days", "1", "--hook", "per_turn"],
        {
          windowsHide: true,
          encoding: "utf8",
          timeout: 2000,
          killSignal: "SIGKILL",
          stdio: ["ignore", "pipe", "ignore"],
        },
      );
      const st = JSON.parse(raw) as { injects?: number; adopted?: number };
      if (Number(st.injects || 0) >= AUTO_MIN_ROUNDS && Number(st.adopted || 0) === 0) {
        autoBudget = AUTO_BUDGET;
      }
    } catch {
      // 统计拿不到（库锁定/二进制不在）：保持默认预算
    }
  }
  return autoBudget || BUDGET;
}

// 一轮注入的召回（stdin 喂 prompt，stdout 拿块，无命中就是空）。
// sessionId：当前 pi 会话 id，记账用 —— `mnemo feedback adopt` 靠它把"注入了什么"与
// "后来那个会话里发生了什么"对上。拿不到就照旧不传（只是那条注入无法判采纳，不影响注入本身）。
function recall(prompt: string, sessionId?: string): string {
  // --hook per_turn：pi 的 before_agent_start 每轮都触发。不传它，注入日志里所有行
  // 都记成 session_start，"会话开头那次"与"每轮那次"的采纳率就永远分不开。
  const args = ["inject", "--db", DB, "--budget", effectiveBudget(), "--hook", "per_turn"];
  if (sessionId) args.push("--session", sessionId);
  try {
    return execFileSync(BIN, args, {
      windowsHide: true,
      input: prompt,
      encoding: "utf8",
      timeout: TIMEOUT_MS,
      killSignal: "SIGKILL",
      maxBuffer: 256 * 1024,
      stdio: ["pipe", "pipe", "ignore"],
    }).trim();
  } catch {
    // 超时 / 二进制不在 / 库被锁：全当"这轮没有记忆"
    return "";
  }
}

export default function (pi: any) {
  // 同一段召回不重复注入两次：用户连说两轮一样的话时，第二块只是白烧 token。
  let last = "";

  pi.on("before_agent_start", async (event: any, ctx: any) => {
    try {
      if (process.env.MNEMO_INJECT === "0") return;
      if (!event || event.messageType !== "user") return;
      const prompt = String(event.prompt || "").trim();
      if ([...prompt].length < MIN_PROMPT) return;
      if (!existsSync(BIN) || !existsSync(DB)) return;
      // pi 的 session id 与索引里的会话 id 同源（adapter 从 session 文件名取），
      // 所以它可以直接用来对上"后来发生了什么"。
      const sid = typeof ctx?.sessionManager?.getSessionId === "function"
        ? ctx.sessionManager.getSessionId()
        : undefined;
      const block = recall(prompt, sid);
      if (!block || block === last) return;
      last = block;
      // display: true —— 召回块要让人看得见：看不见的记忆读起来就像模型在猜。
      return { message: { customType: "mnemo-inject", content: block, display: true } };
    } catch {
      // 记忆注入永远不该把会话打断
    }
  });
}
