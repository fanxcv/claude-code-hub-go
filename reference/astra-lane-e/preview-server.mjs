#!/usr/bin/env node
// 使用记录页最小离线预览服务器：只服务静态导出产物 + 本 fixture 的 mock API，
// 不连接 PG/Redis/上游，不代表后端 E2E。before/after 通过 --dist 指向各自导出目录复用同一 fixture。
import fs from "node:fs";
import http from "node:http";
import path from "node:path";
import { fileURLToPath } from "node:url";
import {
  buildBootstrap,
  FIXTURE,
  listMockRoutes,
  selectMockResponse,
} from "./fixture.mjs";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const args = process.argv.slice(2);

function readArg(name, fallback) {
  const index = args.indexOf(`--${name}`);
  return index >= 0 && args[index + 1] ? args[index + 1] : fallback;
}

function hasFlag(name) {
  return args.includes(`--${name}`);
}

const distDir = path.resolve(readArg("dist", process.env.CCH_PREVIEW_DIST || path.resolve(__dirname, "../../out")));
const port = Number(readArg("port", process.env.CCH_PREVIEW_PORT || "4173"));
const host = readArg("host", "127.0.0.1");

const MIME = {
  ".html": "text/html; charset=utf-8",
  ".js": "text/javascript; charset=utf-8",
  ".mjs": "text/javascript; charset=utf-8",
  ".css": "text/css; charset=utf-8",
  ".json": "application/json; charset=utf-8",
  ".svg": "image/svg+xml",
  ".png": "image/png",
  ".jpg": "image/jpeg",
  ".ico": "image/x-icon",
  ".woff2": "font/woff2",
  ".txt": "text/plain; charset=utf-8",
};

function sendJson(res, status, body) {
  const payload = JSON.stringify(body);
  res.writeHead(status, {
    "content-type": "application/json; charset=utf-8",
    "cache-control": "no-store",
  });
  res.end(payload);
}

function readCookie(req, name) {
  const cookieHeader = req.headers.cookie || "";
  for (const segment of cookieHeader.split(";")) {
    const [key, ...rest] = segment.trim().split("=");
    if (key === name) return decodeURIComponent(rest.join("="));
  }
  return undefined;
}

function resolvePreviewRole(req, url) {
  const role = url.searchParams.get("role") || readCookie(req, "cch_preview_role") || "admin";
  return role === "user" ? "user" : "admin";
}

function resolvePreviewTheme(req, url) {
  const theme = url.searchParams.get("theme") || readCookie(req, "cch_preview_theme");
  return theme === "dark" || theme === "light" ? theme : undefined;
}

function injectPreviewHtml(html, { role, locale, theme }) {
  const bootstrapJson = JSON.stringify(buildBootstrap(role, locale)).replace(/</g, "\\u003c");
  const snippets = [
    `<script>window.__CCH_BOOTSTRAP__=${bootstrapJson};document.cookie="cch_preview_role=${role}; path=/";</script>`,
  ];
  if (theme) {
    snippets.push(
      `<script>localStorage.setItem("claude-code-hub-theme","${theme}");document.cookie="cch_preview_theme=${theme}; path=/";document.documentElement.classList.toggle("dark", ${JSON.stringify(theme === "dark")});</script>`
    );
  }
  const injection = snippets.join("");
  if (/<head[^>]*>/i.test(html)) {
    return html.replace(/<head[^>]*>/i, (match) => `${match}${injection}`);
  }
  return `${injection}${html}`;
}

function resolveStaticFile(urlPath) {
  const decoded = decodeURIComponent(urlPath);
  const normalized = decoded.endsWith("/") ? `${decoded}index.html` : decoded;
  const candidates = [
    normalized,
    `${normalized.replace(/\/$/, "")}/index.html`,
    `${normalized}.html`,
  ];
  for (const candidate of candidates) {
    const fullPath = path.resolve(distDir, `.${candidate}`);
    if (!fullPath.startsWith(distDir + path.sep)) continue;
    if (fs.existsSync(fullPath) && fs.statSync(fullPath).isFile()) return fullPath;
  }
  return null;
}

function handleApi(req, res, url, role) {
  if (url.pathname === "/api/v1/usage-logs/stream" && req.method === "GET") {
    res.writeHead(200, {
      "content-type": "text/event-stream; charset=utf-8",
      "cache-control": "no-cache",
      connection: "keep-alive",
    });
    res.write(": preview stream connected\n\n");
    return;
  }
  if (req.method === "POST" && url.pathname === "/api/v1/usage-logs/exports") {
    req.resume();
    req.on("end", () => sendJson(res, 200, selectMockResponse(url.pathname, role)));
    return;
  }
  if (req.method === "GET") {
    const body = selectMockResponse(url.pathname, role);
    if (body !== undefined) {
      sendJson(res, 200, body);
      return;
    }
  }
  sendJson(res, 404, { detail: "Preview mock route not found", path: url.pathname });
}

function handleRequest(req, res) {
  const url = new URL(req.url || "/", `http://${req.headers.host || "localhost"}`);
  const role = resolvePreviewRole(req, url);
  const theme = resolvePreviewTheme(req, url);

  if (url.pathname.startsWith("/api/")) {
    handleApi(req, res, url, role);
    return;
  }

  if (url.pathname === "/" || url.pathname === "") {
    res.writeHead(302, { location: `/en/dashboard/logs/${url.search}` });
    res.end();
    return;
  }

  const locale = url.pathname.startsWith("/zh-CN") ? "zh-CN" : "en";
  const filePath = resolveStaticFile(url.pathname);
  if (!filePath) {
    res.writeHead(404, { "content-type": "text/plain; charset=utf-8" });
    res.end("Static preview route not found. Build the UI export first (bun run build) and pass --dist <out>.");
    return;
  }

  const ext = path.extname(filePath).toLowerCase();
  if (ext !== ".html") {
    res.writeHead(200, { "content-type": MIME[ext] || "application/octet-stream" });
    fs.createReadStream(filePath).pipe(res);
    return;
  }

  const html = fs.readFileSync(filePath, "utf8");
  const body = injectPreviewHtml(html, { role, locale, theme });
  res.writeHead(200, { "content-type": "text/html; charset=utf-8" });
  res.end(body);
}

function runCheck() {
  const required = ["logs", "stats", "users", "keys", "providers", "activeSessions", "settings", "overview"];
  for (const key of required) {
    if (!FIXTURE[key]) throw new Error(`fixture 缺少 ${key}`);
  }
  if (FIXTURE.logs.length < 12) throw new Error("fixture 日志行数不足以验证虚拟滚动");
  const first = FIXTURE.logs[0];
  if (!first.providerName || !first.model || first.model.length < 40) {
    throw new Error("fixture 需包含长模型/供应商样例");
  }
  const longError = FIXTURE.logs.find((row) => row.errorMessage && row.errorMessage.length > 300);
  if (!longError) throw new Error("fixture 需包含超过 300 字的长错误样例");
  if (!FIXTURE.logs.some((row) => row.specialSettings?.some((s) => s.type === "protocol_conversion_loss"))) {
    throw new Error("fixture 需包含协议转换损失样例");
  }
  if (!FIXTURE.logs.some((row) => row.hedgeLosers?.length)) {
    throw new Error("fixture 需包含竞速输家计费样例");
  }
  for (const role of ["admin", "user"]) {
    for (const locale of ["en", "zh-CN"]) {
      const bootstrap = buildBootstrap(role, locale);
      if (!bootstrap.session?.user?.role || bootstrap.locale !== locale) {
        throw new Error(`bootstrap 形状异常: ${role}/${locale}`);
      }
    }
  }
  const route = selectMockResponse("/api/v1/usage-logs", "admin");
  if (!route?.logs?.length || route.pageInfo?.total !== FIXTURE.logs.length) {
    throw new Error("usage-logs mock 形状异常");
  }
  if (!selectMockResponse("/api/v1/usage-logs/stats", "admin")?.totalRequests) {
    throw new Error("usage-logs stats mock 形状异常");
  }
  console.log(
    `[preview-check] ok: logs=${FIXTURE.logs.length} users=${FIXTURE.users.length} routes=${listMockRoutes().length} dist=${distDir}`
  );
}

if (hasFlag("check")) {
  runCheck();
  process.exit(0);
}

if (!fs.existsSync(distDir)) {
  console.error(`[preview] dist 不存在：${distDir}`);
  console.error("[preview] 先在对应提交/分支执行 UI 导出（bun run build），再以 --dist 指向其 out 目录。");
  process.exit(1);
}

http
  .createServer(handleRequest)
  .listen(port, host, () => {
    console.log(`[preview] http://${host}:${port}/en/dashboard/logs/`);
    console.log(`[preview] roles: ?role=admin (default) | ?role=user ; themes: ?theme=light | ?theme=dark ; locale: /en or /zh-CN`);
    console.log(`[preview] dist=${distDir} ; mock routes=${listMockRoutes().length} ; 离线 mock，非 PG/Redis E2E`);
  });
