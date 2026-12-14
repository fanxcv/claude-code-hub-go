import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { describe, expect, test } from "vitest";
import policy from "../../../scripts/release-latest-policy.js";

/**
 * 发布门禁的**离线判据**（M045B-01 至 M045B-05）。
 *
 * 两半：
 * 1. 工作流文本：谁触发、谁钉 SHA、谁依赖谁、`latest` 允许出现在哪一步——这些只能静态核，
 *    真跑一次 tag 发布既不可逆也要动远程凭据。
 * 2. `scripts/release-latest-policy.js`：版本比较与提升判定的真实逻辑，按矩阵逐个跑。
 *
 * 本文件不执行任何 git/gh/docker 命令，也不读任何凭据。
 */

const ROOT = process.cwd();
const readWorkflow = (name: string) =>
  fs.readFileSync(path.join(ROOT, ".github", "workflows", name), "utf8");

const release = readWorkflow("release.yml");
const docker = readWorkflow("docker.yml");

/** 取某个作业的 YAML 片段（顶层键与作业名都是固定缩进，按缩进切块即可）。 */
function jobBlock(source: string, jobId: string): string {
  const lines = source.split("\n");
  const start = lines.indexOf(`  ${jobId}:`);
  if (start < 0) throw new Error(`工作流里没有作业 ${jobId}`);
  const block: string[] = [];
  for (const line of lines.slice(start + 1)) {
    if (/^ {0,2}\S/.test(line)) break;
    block.push(line);
  }
  return block.join("\n");
}

function published(tag: string, overrides: Record<string, unknown> = {}) {
  return {
    tag_name: tag,
    draft: false,
    prerelease: false,
    ...overrides,
  };
}

describe("发布工作流的静态口径", () => {
  test("M045B-01 tag 只有一个入口，且每个下游作业都钉在解析出的 SHA 上", () => {
    expect(release).toMatch(/^on:\n {2}push:\n {4}tags:\n {6}- "v\*"\n {2}workflow_call:/m);
    // docker.yml 不再监听 tag：否则同一 tag 会同时跑两套流程，且其中一套没有测试门禁。
    expect(docker).not.toMatch(/^ {2}push:/m);
    expect(docker).toContain("uses: ./.github/workflows/release.yml");

    for (const jobId of ["ui", "test", "image", "build", "promote"]) {
      expect(jobBlock(release, jobId)).toContain("ref: ${{ needs.resolve.outputs.sha }}");
    }
    // 唯一不钉 SHA 的 checkout 是 resolve 自己（它要读分支上的 package.json 才能解析 tag）。
    const checkouts = (release.match(/uses: actions\/checkout@v4/g) ?? []).length;
    const pinned = (release.match(/ref: \$\{\{ needs\.resolve\.outputs\.sha \}\}/g) ?? []).length;
    expect(pinned).toBe(checkouts - 1);
  });

  test("M045B-01 镜像与二进制共用同一套门禁，失败/取消/跳过都推不出镜像", () => {
    expect(jobBlock(release, "image")).toContain("needs: [resolve, ui, test]");
    expect(jobBlock(release, "build")).toContain("needs: [resolve, ui, test]");
    expect(jobBlock(release, "release")).toContain("needs: [resolve, build]");
    expect(jobBlock(release, "promote")).toContain("needs: [resolve, image, release]");
    // 同一份 UI 产物：镜像与二进制都下载 ui 作业的 artifact，不各自再导出一次。
    expect(jobBlock(release, "image")).toContain("name: uiapp-assets");
    expect(jobBlock(release, "build")).toContain("name: uiapp-assets");
    // 任何「失败也继续」的开关都会让上面这些依赖形同虚设。
    expect(release).not.toContain("continue-on-error");
    expect(release).not.toContain("if: always()");
  });

  test("M045B-02 手工补发按真实 tag 解析提交，解析不出即失败，且不发二进制、不推 latest", () => {
    const resolve = jobBlock(release, "resolve");
    expect(resolve).toContain('ref="refs/tags/v${version}"');
    expect(resolve).toContain("git rev-parse --verify --quiet");
    // 版本一致性比的是该提交的 package.json，不是当前分支的。
    expect(resolve).toContain("package.under-gate.json");
    expect(resolve).toContain('publish="false"');
    expect(resolve).toContain("exit 1");
    expect(jobBlock(release, "build")).toContain("if: needs.resolve.outputs.publish == 'true'");
    expect(jobBlock(release, "release")).toContain("if: needs.resolve.outputs.publish == 'true'");
    // 版本标签先推；latest 只允许出现在 promote。
    expect(jobBlock(release, "image")).not.toContain(":latest");
    expect(jobBlock(release, "promote")).toContain(":latest");
    expect(docker).toContain("secrets: inherit");
    expect(docker).toContain("version: ${{ inputs.version }}");
  });

  test("M045B-03 预发布标志正确，且预发布与草稿都不参与 latest", () => {
    expect(jobBlock(release, "release")).toContain(
      "prerelease: ${{ needs.resolve.outputs.prerelease == 'true' }}"
    );
    expect(jobBlock(release, "release")).toContain("draft: false");
    expect(jobBlock(release, "promote")).toContain("needs.resolve.outputs.prerelease == 'false'");

    expect(policy.isStableVersion("1.15.0-rc.1")).toBe(false);
    expect(policy.isStableVersion("1.15.0-beta.2")).toBe(false);
    expect(policy.isStableVersion("1.15.0")).toBe(true);
    expect(policy.selectLatestVersion([published("v1.15.0-rc.1"), published("v1.14.5")])).toBe(
      "1.14.5"
    );
    expect(
      policy.selectLatestVersion([published("v1.15.0", { draft: true }), published("v1.14.5")])
    ).toBe("1.14.5");
  });
});

describe("latest 提升判定", () => {
  test("M045B-04 逐段数值比较；未发布的更高 tag 不阻断；旧正式版不回退", () => {
    expect(policy.compareStableVersions("1.10.0", "1.9.9")).toBe(1);
    expect(policy.compareStableVersions("1.9.9", "1.10.0")).toBe(-1);
    expect(policy.compareStableVersions("1.14.5", "1.14.5")).toBe(0);

    const published10 = [published("v1.9.9"), published("v1.10.0")];
    expect(policy.selectLatestVersion(published10)).toBe("1.10.0");
    expect(policy.shouldPromoteLatest("1.10.0", published10)).toBe(true);
    // 逆序完成：1.9.9 晚于 1.10.0 发布时，不能把 latest 拉回去。
    expect(policy.shouldPromoteLatest("1.9.9", published10)).toBe(false);
    // 更高版本只是打了 tag、还没正式发布：不参与比较，也不阻断本次提升。
    expect(
      policy.shouldPromoteLatest("1.10.0", [
        published("v1.10.0"),
        published("v1.11.0", { draft: true }),
      ])
    ).toBe(true);
    // gh api 分页形态：一页一个数组，展开后仍是同一判定。
    expect(policy.selectLatestVersion([[published("v1.9.9")], [published("v1.10.0")]])).toBe(
      "1.10.0"
    );
  });

  test("M045B-04 历史正式版即使只记录分支也不得回退", () => {
    const historical = published("v1.20.0", { target_commitish: "main" });
    expect(policy.selectLatestVersion([historical, published("v1.14.5")])).toBe("1.20.0");
    expect(policy.shouldPromoteLatest("1.14.5", [historical, published("v1.14.5")])).toBe(false);
    expect(() => policy.selectLatestVersion([[{}]])).toThrow();
    expect(jobBlock(release, "promote")).toContain(
      `test "$(git rev-parse 'FETCH_HEAD^{commit}')" = "$GATED_SHA"`
    );
  });

  test("M045B-05 比较失败不推进；跨版本锁内复查；双仓同规则、无 Hub 凭据只推 GHCR", () => {
    const promote = jobBlock(release, "promote");
    // 跨版本串行 + 锁内重新比较：并发完成时后到者看得到先到者。
    expect(promote).toContain("group: release-latest");
    expect(promote).toContain("--paginate --slurp");
    expect(promote).toContain("set -euo pipefail");
    expect(promote.indexOf("锁内重新比较")).toBeLessThan(promote.indexOf("imagetools create"));
    // 双仓同一 digest、同一规则；没有 Hub 凭据时只推 GHCR。
    expect(promote).toContain("${IMAGE_GHCR}:latest");
    expect(promote).toContain("${IMAGE_DOCKERHUB}:latest");
    expect(promote).toContain("needs.image.outputs.dockerhub");
    expect(jobBlock(release, "image")).toContain("secrets.DOCKERHUB_USERNAME != ''");

    // 读不到 Release 列表 = 比较失败：必须 exit≠0 且不打印 promote（调用方 set -e 会中止）。
    const missing = policy.run([
      "--current",
      "1.14.5",
      "--releases-file",
      path.join(ROOT, "tests", "no-such-releases.json"),
    ]);
    expect(missing.exitCode).toBe(1);
    expect(missing.lines.join("\n")).not.toContain("decision=promote");
  });

  test("M045B-05 CLI 只对最高已发布稳定版打印 promote", () => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), "release-latest-policy-"));
    try {
      const file = path.join(dir, "releases.json");
      fs.writeFileSync(
        file,
        JSON.stringify([[published("v1.9.9")], [published("v1.10.0")]]),
        "utf8"
      );

      const newest = policy.run(["--current", "1.10.0", "--releases-file", file]);
      expect(newest.exitCode).toBe(0);
      expect(newest.lines).toContain("decision=promote");

      const older = policy.run(["--current", "1.9.9", "--releases-file", file]);
      expect(older.exitCode).toBe(0);
      expect(older.lines).toContain("decision=skip");
      expect(older.lines.join("\n")).toContain("latest=1.10.0");

      const prerelease = policy.run(["--current", "1.10.0-rc.1", "--releases-file", file]);
      expect(prerelease.lines).toContain("decision=skip");
    } finally {
      fs.rmSync(dir, { recursive: true, force: true });
    }
  });
});
