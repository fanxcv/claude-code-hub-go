/**
 * latest 镜像标签的提升判定：只有「已正式发布 + 通过同 SHA 门禁 + 数值稳定版」里最高的那个版本
 * 配得上 latest。
 *
 * 为什么单独成文件：这段判定必须能离线对拍（见 tests/unit/release/release-latest-policy.test.ts），
 * 而工作流里只允许 promote 作业调用它一次——两处各写一遍等于没有判据。
 *
 * 门禁证据：Release 的 `target_commitish` 记录本次门禁固定的提交 SHA（release.yml 显式写入），
 * 只有本流程会写它。历史 Release 没有这个值，于是不参与比较（fail-closed，宁可不动 latest）。
 *
 * shortcut: 证据只到「本流程在某个固定 SHA 上发布过」，不回溯重跑那次门禁；要改口径得先给
 * Release 附上可验证的门禁产物。
 */

const fs = require("node:fs");

const STABLE_VERSION_RE = /^(\d+)\.(\d+)\.(\d+)$/;
const GATED_SHA_RE = /^[0-9a-f]{40}$/;

function parseStableVersion(version) {
  const matched = STABLE_VERSION_RE.exec(typeof version === "string" ? version : "");
  if (!matched) return null;
  return [Number(matched[1]), Number(matched[2]), Number(matched[3])];
}

function isStableVersion(version) {
  return parseStableVersion(version) !== null;
}

/** 逐段数值比较（字符串比较会把 1.10.0 判成小于 1.9.9）。非数值稳定版直接抛错。 */
function compareStableVersions(left, right) {
  const a = parseStableVersion(left);
  const b = parseStableVersion(right);
  if (!a || !b) throw new Error(`无法比较非数值稳定版：${left} / ${right}`);
  for (let i = 0; i < a.length; i++) {
    if (a[i] !== b[i]) return a[i] < b[i] ? -1 : 1;
  }
  return 0;
}

function releaseVersion(release) {
  const tag = typeof release?.tag_name === "string" ? release.tag_name : "";
  return tag.startsWith("v") ? tag.slice(1) : tag;
}

function isGatedStableRelease(release) {
  if (!release || release.draft === true || release.prerelease === true) return false;
  if (!GATED_SHA_RE.test(typeof release.target_commitish === "string" ? release.target_commitish : "")) {
    return false;
  }
  return isStableVersion(releaseVersion(release));
}

/** 展开 Release 列表：`gh api --paginate --slurp` 出来的是「一页一个数组」。 */
function collectReleases(payload) {
  if (!Array.isArray(payload)) throw new Error("Release 列表必须是数组");
  const releases = [];
  for (const entry of payload) {
    if (Array.isArray(entry)) releases.push(...entry);
    else if (entry && typeof entry === "object") releases.push(entry);
    else throw new Error("Release 列表里有非对象元素");
  }
  return releases;
}

/** 返回已发布稳定版里的最高版本；一个都不合格时返回 null。草稿、预发布、无门禁 SHA 的一律不参与。 */
function selectLatestVersion(releases) {
  let winner = null;
  for (const release of collectReleases(releases)) {
    if (!isGatedStableRelease(release)) continue;
    const version = releaseVersion(release);
    if (winner === null || compareStableVersions(version, winner) > 0) winner = version;
  }
  return winner;
}

/** 当前版本只有恰好是最高已发布稳定版时才提升 latest：逆序完成（旧版晚发）与比较失败都不回退。 */
function shouldPromoteLatest(currentVersion, releases) {
  if (!isStableVersion(currentVersion)) return false;
  return selectLatestVersion(releases) === currentVersion;
}

function parseArgs(argv) {
  const args = { current: "", releasesFile: "" };
  for (let i = 0; i < argv.length; i++) {
    if (argv[i] === "--current") args.current = argv[++i] ?? "";
    else if (argv[i] === "--releases-file") args.releasesFile = argv[++i] ?? "";
    else return null;
  }
  return args;
}

/**
 * CLI：打印 `latest=<版本|none>` 与 `decision=promote|skip`。
 * 读不到列表、列表不是数组、当前版本不可解析都算「比较失败」：exitCode=1 时调用方必须中止，
 * 只有明确打印 promote 才允许动 latest。
 */
function run(argv) {
  const args = parseArgs(argv);
  if (!args || !args.current || !args.releasesFile) {
    return { exitCode: 2, lines: ["用法：node scripts/release-latest-policy.js --current <版本> --releases-file <releases.json>"] };
  }

  let releases;
  try {
    releases = JSON.parse(fs.readFileSync(args.releasesFile, "utf8"));
  } catch (err) {
    return { exitCode: 1, lines: [`读取 Release 列表失败（不推进 latest）：${err.message}`] };
  }

  let latest;
  try {
    latest = selectLatestVersion(releases);
  } catch (err) {
    return { exitCode: 1, lines: [`比较 Release 版本失败（不推进 latest）：${err.message}`] };
  }

  if (!isStableVersion(args.current)) {
    return { exitCode: 0, lines: [`latest=${latest ?? "none"}`, "decision=skip", `原因：${args.current} 不是数值稳定版`] };
  }
  if (latest !== args.current) {
    return { exitCode: 0, lines: [`latest=${latest ?? "none"}`, "decision=skip", `原因：最高已发布稳定版是 ${latest ?? "none"}，不是 ${args.current}`] };
  }
  return { exitCode: 0, lines: [`latest=${latest}`, "decision=promote"] };
}

module.exports = {
  compareStableVersions,
  isStableVersion,
  run,
  selectLatestVersion,
  shouldPromoteLatest,
};

if (require.main === module) {
  const out = run(process.argv.slice(2));
  for (const line of out.lines) console.log(line);
  process.exit(out.exitCode);
}
