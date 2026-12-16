#!/usr/bin/env node
// 离线自检 reference/pi-remote-v2-session.patch：不触网、不安装、不写任何文件、不执行补丁里的代码。
//   1) 在 @narumitw/pi-codex-compact 安装目录干跑 git apply --check -p1，确认真实文件能干净应用；
//      该安装目录位于一个忽略 npm/ 的上层 git 仓库内，plain git apply 会静默「Skipped patch」并返回 0，
//      故用 GIT_CEILING_DIRECTORIES 让 git 不发现上层仓库；--check 只校验，不落盘。
//   2) 核补丁改动行与真实文件：只新增 remote-v2 条件变量、只把 sessionId 传参换成
//      codexV2 || openaiResponsesV2；其余行由补丁上下文与 --check 保证未动，dist/index.ts 是包的运行入口。
//   3) 用本机 pi-ai 的 openai-responses 打包器在内存中发假请求（假 fetch、占位凭据），确认 sessionId
//      变成网关读的 prompt_cache_key 与 session-id / x-client-request-id 头；缺所需文件即报错退出，不跳过。
// 用法：node reference/pi-remote-v2-session-verify.mjs
// 环境变量（可选）：PI_CODEX_COMPACT_DIR（安装目录）、PI_AI_DIR（pi-ai 包目录）。
// 应用与还原（由使用者决定，在安装目录内执行；补丁路径按本文件位置自行给出）：
//   GIT_CEILING_DIRECTORIES=$(dirname "$PWD") git apply -p1 --check <补丁>   # 干跑
//   GIT_CEILING_DIRECTORIES=$(dirname "$PWD") git apply -p1 <补丁>           # 应用
//   GIT_CEILING_DIRECTORIES=$(dirname "$PWD") git apply -R -p1 <补丁>        # 还原
// 覆盖边界：只覆盖 protocol 为 remote-v2 且 model.api 为 openai-responses 的会话 id 透传；
//   其他协议/API（azure-openai-responses、remote-compact、context-management 等）不在补丁范围内。

import { spawnSync } from "node:child_process";
import { existsSync, readFileSync } from "node:fs";
import { homedir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const PATCH_PATH = fileURLToPath(new URL("./pi-remote-v2-session.patch", import.meta.url));
const COMPACT_DIR = resolve(
  process.env.PI_CODEX_COMPACT_DIR ??
    join(homedir(), ".pi", "agent", "npm", "node_modules", "@narumitw", "pi-codex-compact"),
);
const PI_AI_DIR = resolve(
  process.env.PI_AI_DIR ??
    join(
      dirname(process.execPath),
      "..",
      "lib",
      "node_modules",
      "@earendil-works",
      "pi-coding-agent",
      "node_modules",
      "@earendil-works",
      "pi-ai",
    ),
);
const SESSION_ID = "a1b2c3d4-e5f6-7890-abcd-ef1234567890";
const PATCHED_FILES = ["src/codex-compact.ts", "dist/index.ts"];
const EXPECTED = {
  "src/codex-compact.ts": {
    codexV2: `    const codexV2 = route.protocol === "remote-v2" && model.api === "openai-codex-responses";`,
    condition: `    const openaiResponsesV2 = route.protocol === "remote-v2" && model.api === "openai-responses";`,
    before: `      sessionId: codexV2 ? sessionId : undefined,`,
    after: `      sessionId: codexV2 || openaiResponsesV2 ? sessionId : undefined,`,
  },
  "dist/index.ts": {
    codexV2: `    const codexV2 = route.protocol === "remote-v2" && model.api === "openai-codex-responses";`,
    condition: `    const openaiResponsesV2 = route.protocol === "remote-v2" && model.api === "openai-responses";`,
    before: `      sessionId: codexV2 ? sessionId : void 0,`,
    after: `      sessionId: codexV2 || openaiResponsesV2 ? sessionId : void 0,`,
  },
};

let failures = 0;
const check = (name, ok, detail = "") => {
  console.log(`${ok ? "PASS" : "FAIL"} ${name}${!ok && detail ? ` -- ${detail}` : ""}`);
  if (!ok) failures += 1;
};
const same = (name, actual, expected) =>
  check(name, JSON.stringify(actual) === JSON.stringify(expected), `期望 ${JSON.stringify(expected)}，实得 ${JSON.stringify(actual)}`);
const countOf = (text, needle) => text.split(needle).length - 1;

const patchChangedLines = (patchText, rel) =>
  (patchText.split(`a/${rel} b/${rel}`)[1] ?? "")
    .split(/^diff --git /m)[0]
    .split("\n")
    .filter((line) => /^[+-]/.test(line) && !/^(---|\+\+\+)/.test(line));

const dryRun = () => {
  const run = spawnSync("git", ["apply", "--check", "-v", "-p1", PATCH_PATH], {
    cwd: COMPACT_DIR,
    env: { ...process.env, GIT_CEILING_DIRECTORIES: dirname(COMPACT_DIR) },
    encoding: "utf8",
  });
  const out = `${run.stdout ?? ""}${run.stderr ?? ""}`.trim();
  return { ok: run.status === 0, out: out || run.error?.message || "" };
};

// 3) 打包器如何把 sessionId 变成网关可见字段（假 fetch，占位凭据，无网络）
const drain = async (events) => {
  try {
    if (events?.[Symbol.asyncIterator]) for await (const _ of events) void _;
  } catch {
    // 假响应不含完整 SSE，流以 error 事件收尾属预期
  }
};
const checkBundlerTranslate = async () => {
  const entry = join(PI_AI_DIR, "dist", "api", "openai-responses.js");
  if (!existsSync(entry)) throw new Error("未找到本机 pi-ai 的 openai-responses 打包器（可用 PI_AI_DIR 指定）");
  const { stream } = await import(pathToFileURL(entry).href);
  const model = {
    api: "openai-responses",
    provider: "openai",
    id: "gpt-5.1-codex",
    baseUrl: "https://api.example.com/v1",
    headers: {},
    input: ["text"],
  };
  const context = { messages: [{ role: "user", content: [{ type: "text", text: "hi" }], timestamp: 0 }] };
  // 与 remote-v2 的选项选择一致：有 sessionId 就不再压 cacheRetention，无 sessionId 时传 "none"
  const remoteV2Options = (sessionId) => ({ sessionId, cacheRetention: sessionId ? undefined : "none" });
  const capture = async (options) => {
    let request;
    const fetch = async (input, init) => {
      const captured = input instanceof Request ? input : new Request(String(input), init);
      const body = await captured.clone().text();
      request = { headers: Object.fromEntries(captured.headers), body: body ? JSON.parse(body) : undefined };
      return new Response("", { status: 200, headers: { "content-type": "text/event-stream" } });
    };
    const events = stream(model, context, { apiKey: "test-key", fetch, maxRetries: 0, ...options });
    const deadline = Date.now() + 5000;
    while (!request && Date.now() < deadline) await new Promise((settle) => setTimeout(settle, 10));
    void drain(events);
    if (!request) throw new Error("打包器没有发出请求");
    return request;
  };
  const withSession = await capture(remoteV2Options(SESSION_ID));
  same("有 sessionId 时 prompt_cache_key 等于会话 id", withSession.body?.prompt_cache_key, SESSION_ID);
  same("有 sessionId 时带 session-id 头", withSession.headers["session-id"], SESSION_ID);
  same("有 sessionId 时带 x-client-request-id 头", withSession.headers["x-client-request-id"], SESSION_ID);
  const withoutSession = await capture(remoteV2Options(undefined));
  same("无 sessionId 时没有 prompt_cache_key", withoutSession.body?.prompt_cache_key, undefined);
  same("无 sessionId 时没有 session-id 头", withoutSession.headers["session-id"], undefined);
  same("无 sessionId 时没有 x-client-request-id 头", withoutSession.headers["x-client-request-id"], undefined);
  const defaultRetention = await capture({});
  same("无 sessionId 且默认缓存档位时仍无 prompt_cache_key", defaultRetention.body?.prompt_cache_key, undefined);
};

const runChecks = async () => {
  if (!existsSync(COMPACT_DIR)) throw new Error("未找到 pi-codex-compact 安装目录（可用 PI_CODEX_COMPACT_DIR 指定）");
  for (const rel of PATCHED_FILES) {
    if (!existsSync(join(COMPACT_DIR, rel))) throw new Error(`安装目录缺少 ${rel}（版本不符？）`);
  }
  const manifest = JSON.parse(readFileSync(join(COMPACT_DIR, "package.json"), "utf8"));
  same("包声明的运行入口是 dist/index.ts", manifest.pi?.extensions, ["./dist/index.ts"]);

  const applied = dryRun();
  check("补丁在安装目录干跑可干净应用（git apply --check，不落盘）", applied.ok, applied.out);
  check(
    "干跑真实检查了两个目标文件（未被 skipped）",
    !/Skipped patch/.test(applied.out) && PATCHED_FILES.every((rel) => applied.out.includes(`Checking patch ${rel}`)),
    applied.out,
  );

  const patchText = readFileSync(PATCH_PATH, "utf8");
  same(
    "补丁只涉及预期两个文件",
    [...patchText.matchAll(/^\+\+\+ b\/(.+)$/gm)].map((match) => match[1]).sort(),
    [...PATCHED_FILES].sort(),
  );
  for (const rel of PATCHED_FILES) {
    const { codexV2, condition, before, after } = EXPECTED[rel];
    const real = readFileSync(join(COMPACT_DIR, rel), "utf8");
    same(`${rel} 补丁内只改预期两行`, patchChangedLines(patchText, rel), [`+${condition}`, `-${before}`, `+${after}`]);
    same(`${rel} 真实文件保留 codexV2 判定`, countOf(real, codexV2), 1);
    same(`${rel} 真实文件中待改的 sessionId 行恰好一处`, countOf(real, before), 1);
    check(`${rel} 安装目录未应用该补丁（已应用请先还原）`, countOf(real, after) === 0, "已检测到补丁后的行");
  }

  await checkBundlerTranslate();
};

try {
  await runChecks();
} catch (error) {
  failures += 1;
  console.error(`ERROR ${error.message}`);
}
console.log(failures === 0 ? "ALL CHECKS PASSED" : `${failures} CHECK(S) FAILED`);
process.exitCode = failures === 0 ? 0 : 1;
