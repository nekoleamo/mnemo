// mnemo-inject — 每轮把 mnemo 的召回压成一小段塞进上下文（"不叫也会来"的形态）。
//
// ⚠ 这个文件是 **mnemo setup 的内嵌模板**（`go test ./cmd/mnemo` 会校验它存在）；
// 装到 `~/.pi/agent/extensions/mnemo-inject.ts`。改这里 = 改所有新装机器。
// 版本标记（doctor 用它判断"装了但可能是手工旧版"）：mnemo-hook-version: 4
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
// ⚠ 二进制必须**与库的 schema 版本匹配**（2026-11-26 事故）：默认曾指向 ~/.local/bin/mnemo
// （旧构建、schema v8），而库是由 Working/mnemo 的新构建建的（v5）。每轮用它 inject 时，
// inject 会顺手 spawn maintain（写连接）→ 旧二进制的迁移链把库升到 v8、删掉 session_vectors、
// 改写 meta.schema_version，pro 档英文/复述召回从 43/51/54 掉到 7/14/20 且 doctor 看不出来。
// 现在优先用仓库里的新构建；fallback 才是 ~/.local/bin。要覆盖：export MNEMO_BIN=…
// 解析顺序：MNEMO_BIN → 仓库构建（存在时）→ PATH 里的 mnemo。
// 不要写死 ~/.local/bin：那样换台机器就是"装了一个和库不同 schema 的旧二进制在每轮跑"。
const REPO_BIN = join(HOME, "Documents/Working/proj/bin/mnemo");
const BIN = process.env.MNEMO_BIN || (existsSync(REPO_BIN) ? REPO_BIN : "mnemo");
// 库路径：与 mcp-adapter.json 里登记的一致（真机语料在 Working/mnemo 下，
// ~/.mnemo/mnemo.db 是空库）。两边必须指向同一个库，否则 MCP 召回与注入各说各话。
const DB_CANDIDATES = [
  join(HOME, "Documents/Working/proj/mnemo.db"),
  join(HOME, ".mnemo/mnemo.db"),
];
const DB = process.env.MNEMO_DB || DB_CANDIDATES.find((p) => existsSync(p)) || DB_CANDIDATES[1];
const BUDGET = process.env.MNEMO_INJECT_BUDGET || "1200";
const TIMEOUT_MS = Number(process.env.MNEMO_INJECT_TIMEOUT_MS || "300");
const MIN_PROMPT = 6;

// 一轮注入的召回（stdin 喂 prompt，stdout 拿块，无命中就是空）。
// sessionId：当前 pi 会话 id，记账用 —— `mnemo feedback adopt` 靠它把"注入了什么"与
// "后来那个会话里发生了什么"对上。拿不到就照旧不传（只是那条注入无法判采纳，不影响注入本身）。
function recall(prompt: string, sessionId?: string): string {
  const args = ["inject", "--db", DB, "--budget", BUDGET];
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
