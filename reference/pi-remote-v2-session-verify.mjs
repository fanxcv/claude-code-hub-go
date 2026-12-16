#!/usr/bin/env node
// 离线自检 pi-remote-v2-session.patch：不触网、不读凭据、不写安装目录。
//   1) 把补丁应用到安装包文件的临时副本，确认两个文件（源码 src/、实际入口 dist/）都能干净命中且只改两行；
//   2) 取出「会话 id 选项」表达式，按 route.protocol / model.api 矩阵比对打补丁前后；
//   3) 用本机 pi-ai 的 openai-responses 在内存中发一次假请求，确认 sessionId 会被翻译成
//      prompt_cache_key 与会话头（即网关读的字段）。
// 用法：node reference/pi-remote-v2-session-verify.mjs
// 环境变量（可选）：PI_CODEX_COMPACT_DIR、PI_AI_DIR；目录不存在时第 3 步会 SKIP。
// 应用与回退（用户自行决定，在 @narumitw/pi-codex-compact 安装目录内执行）：
//   patch -p1 --dry-run < reference/pi-remote-v2-session.patch   # 先看能否应用
//   patch -p1 < reference/pi-remote-v2-session.patch             # 应用
//   patch -p1 -R < reference/pi-remote-v2-session.patch          # 回退
// 注意：该安装目录位于一个把 npm/ 写进 .gitignore 的 git 仓库内，直接 git apply 会静默
//   「Skipped patch」并返回 0；要走 git 必须脱离那个仓库：
//   GIT_DIR=$(mktemp -d) GIT_WORK_TREE=<安装目录> git apply -p1 --check <补丁绝对路径>
// 仍无 session 的条件：protocol 不是 remote-v2（auto 模式下 openai-responses 走 responses-compact）、
//   model.api 为 azure-openai-responses 或其他 API、或网关侧未读 prompt_cache_key / session-id 头。

import { execFileSync } from "node:child_process";
import { cpSync, mkdirSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { homedir, tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const PATCH_PATH = fileURLToPath(new URL("./pi-remote-v2-session.patch", import.meta.url));
const COMPACT_DIR =
  process.env.PI_CODEX_COMPACT_DIR ??
  join(homedir(), ".pi", "agent", "npm", "node_modules", "@narumitw", "pi-codex-compact");
const PI_AI_DIR =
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
  );
const SESSION_ID = "a1b2c3d4-e5f6-7890-abcd-ef1234567890";
const PATCHED_FILES = ["src/codex-compact.ts", "dist/index.ts"];

let failures = 0;
const check = (name, ok, detail = "") => {
  console.log(`${ok ? "PASS" : "FAIL"} ${name}${!ok && detail ? ` -- ${detail}` : ""}`);
  if (!ok) failures += 1;
};
const same = (name, actual, expected) =>
  check(name, JSON.stringify(actual) === JSON.stringify(expected), `期望 ${JSON.stringify(expected)}，实得 ${JSON.stringify(actual)}`);

// 1) 临时副本上应用补丁（安装目录只读）
const workDir = mkdtempSync(join(tmpdir(), "pi-remote-v2-session-"));
const beforeDir = join(workDir, ".before");
const originals = {};
for (const rel of PATCHED_FILES) {
  mkdirSync(join(workDir, dirname(rel)), { recursive: true });
  mkdirSync(join(beforeDir, dirname(rel)), { recursive: true });
  cpSync(join(COMPACT_DIR, rel), join(workDir, rel));
  originals[rel] = readFileSync(join(COMPACT_DIR, rel), "utf8");
  writeFileSync(join(beforeDir, rel), originals[rel]);
}
const git = (args) => {
  try {
    return { ok: true, out: execFileSync("git", args, { cwd: workDir, encoding: "utf8" }) };
  } catch (error) {
    return { ok: false, out: `${error.stdout ?? ""}${error.stderr ?? ""}` };
  }
};
const applied = git(["apply", "-p1", PATCH_PATH]);
check("补丁可在包文件的临时副本上应用", applied.ok, applied.out);
const reversed = git(["apply", "-R", "--check", "-p1", PATCH_PATH]);
check("补丁可反向应用（git apply -R --check）", reversed.ok, reversed.out);

const patched = {};
for (const rel of PATCHED_FILES) patched[rel] = readFileSync(join(workDir, rel), "utf8");

// 只允许这两处改动：codexV2 的定义与其分支保持不变
const EXPECTED_EDITS = {
  "src/codex-compact.ts": [
    `+    const openaiResponsesV2 = route.protocol === "remote-v2" && model.api === "openai-responses";`,
    "-      sessionId: codexV2 ? sessionId : undefined,",
    "+      sessionId: codexV2 || openaiResponsesV2 ? sessionId : undefined,",
  ],
  "dist/index.ts": [
    `+    const openaiResponsesV2 = route.protocol === "remote-v2" && model.api === "openai-responses";`,
    "-      sessionId: codexV2 ? sessionId : void 0,",
    "+      sessionId: codexV2 || openaiResponsesV2 ? sessionId : void 0,",
  ],
};
for (const rel of PATCHED_FILES) {
  const diff = git(["diff", "--no-index", "--unified=0", join(beforeDir, rel), join(workDir, rel)]);
  const edited = diff.out
    .split("\n")
    .filter((line) => /^[+-]/.test(line) && !line.startsWith("+++") && !line.startsWith("---"));
  same(`${rel} 只改动预期两行`, edited, EXPECTED_EDITS[rel]);
}

// 2) 会话 id 选项：补丁前后按 route/API 矩阵比对
const sessionOptionExpr = (text, label) => {
  const line = text.match(/^\s*sessionId: codexV2\b.*$/m)?.[0];
  if (!line) throw new Error(`找不到 sessionId 选项行：${label}`);
  return line.replace(/^\s*sessionId:\s*/, "").replace(/,\s*$/, "").replace(/\bvoid 0\b/g, "undefined");
};
const pickSessionId = (expr, route, model, sessionId) => {
  const codexV2 = route.protocol === "remote-v2" && model.api === "openai-codex-responses";
  const openaiResponsesV2 = route.protocol === "remote-v2" && model.api === "openai-responses";
  const evaluate = new Function("codexV2", "openaiResponsesV2", "route", "model", "sessionId", `return (${expr});`);
  return evaluate(codexV2, openaiResponsesV2, route, model, sessionId);
};
const MATRIX = [
  { protocol: "remote-v2", api: "openai-codex-responses", patched: SESSION_ID, before: SESSION_ID },
  { protocol: "remote-v2", api: "openai-responses", patched: SESSION_ID, before: undefined },
  { protocol: "remote-v2", api: "azure-openai-responses", patched: undefined, before: undefined },
  { protocol: "remote-compact", api: "openai-responses", patched: undefined, before: undefined },
  { protocol: "context-management", api: "openai-responses", patched: undefined, before: undefined },
  { protocol: "remote-v2", api: "anthropic-messages", patched: undefined, before: undefined },
];
for (const rel of PATCHED_FILES) {
  const beforeExpr = sessionOptionExpr(originals[rel], `补丁前 ${rel}`);
  const afterExpr = sessionOptionExpr(patched[rel], `补丁后 ${rel}`);
  for (const row of MATRIX) {
    const route = { protocol: row.protocol };
    const model = { api: row.api };
    const label = `${rel} ${row.protocol}/${row.api}`;
    same(`${label} 补丁后 sessionId`, pickSessionId(afterExpr, route, model, SESSION_ID), row.patched);
    same(`${label} 补丁前 sessionId`, pickSessionId(beforeExpr, route, model, SESSION_ID), row.before);
  }
}

// 3) 打包器如何把 sessionId 变成网关可见字段（假 fetch，无网络、无凭据）
const drain = async (events) => {
  try {
    if (events?.[Symbol.asyncIterator]) for await (const _ of events) void _;
  } catch {
    // 假响应不含完整 SSE，流以 error 事件收尾属预期
  }
};
const translate = async () => {
  const entry = join(PI_AI_DIR, "dist", "api", "openai-responses.js");
  let stream;
  try {
    ({ stream } = await import(pathToFileURL(entry).href));
  } catch (error) {
    console.log(`SKIP pi-ai 打包器检查（找不到 ${entry}，可用 PI_AI_DIR 指定）：${error.message}`);
    return;
  }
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
    while (!request && Date.now() < deadline) await new Promise((resolve) => setTimeout(resolve, 10));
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
await translate();

console.log(failures === 0 ? "ALL CHECKS PASSED" : `${failures} CHECK(S) FAILED`);
process.exitCode = failures === 0 ? 0 : 1;
