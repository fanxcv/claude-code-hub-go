package adminapi

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
)

// 本文件钉住两条内存边界：写出器早退必须回收 excelize 临时文件；CSV/XLSX 的上限必须
// 在内容进入内存（CSV 增量缓冲、XLSX 压缩字节流）时就生效，而不是整表拼完再量。

var errExportTestRead = errors.New("test: 注入读取失败")

// exportTestLargeRows 造足够大的批：excelize 把单元格文本截到 32767 个 UTF-16 单元，
// 故 600 行 × 32 KiB 明细 XML 约 19 MiB，会越过 16 MiB 落盘阈值，让「临时文件确实产生」
// 可被观测。
func exportTestLargeRows(count, textBytes int) []usageLogsExportRow {
	text := strings.Repeat("x", textBytes)
	rows := make([]usageLogsExportRow, count)
	for index := range rows {
		rows[index] = exportSampleRow()
		rows[index].UserName = text
	}
	return rows
}

func exportTestTempFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读 TMPDIR 失败: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "excelize-") {
			names = append(names, entry.Name())
		}
	}
	return names
}

func exportTestAssertNoTemp(t *testing.T, dir string) {
	t.Helper()
	if leftovers := exportTestTempFiles(t, dir); len(leftovers) != 0 {
		t.Fatalf("早退后仍有临时文件: %v", leftovers)
	}
}

// TestExportEarlyExitCleanup 分别注入读取、进度回调、写入、取消四类错误：先确认首批发出了
// 临时文件，再断言 assembleUsageLogsExport 返回后残留为 0。
func TestExportEarlyExitCleanup(t *testing.T) {
	bigRows := exportTestLargeRows(600, 1<<20)
	build := usageLogsExportBuild{format: "xlsx", location: time.UTC, timezone: "UTC"}
	continuingCursor := &store.UsageLogCursor{}

	t.Run("读取错误", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("TMPDIR", dir)
		calls := 0
		read := func(
			context.Context, store.UsageLogFilters, *store.UsageLogCursor, bool,
		) ([]usageLogsExportRow, bool, *store.UsageLogCursor, bool, error) {
			calls++
			if calls == 1 {
				return bigRows, true, continuingCursor, false, nil
			}
			if files := exportTestTempFiles(t, dir); len(files) == 0 {
				t.Fatal("注入读取错误前应已产生 excelize 临时文件")
			}
			return nil, false, nil, false, errExportTestRead
		}
		if _, err := assembleUsageLogsExport(context.Background(), build, 0, read); !errors.Is(err, errExportTestRead) {
			t.Fatalf("应透传读取错误，实得 %v", err)
		}
		if calls != 2 {
			t.Fatalf("应读取两批，实得 %d", calls)
		}
		exportTestAssertNoTemp(t, dir)
	})

	t.Run("进度回调错误", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("TMPDIR", dir)
		withProgress := build
		withProgress.onProgress = func(int64, int64, bool) error {
			if files := exportTestTempFiles(t, dir); len(files) == 0 {
				t.Fatal("进度回调时首批发出的临时文件应存在")
			}
			return errExportTestRead
		}
		read := func(
			context.Context, store.UsageLogFilters, *store.UsageLogCursor, bool,
		) ([]usageLogsExportRow, bool, *store.UsageLogCursor, bool, error) {
			return bigRows, true, continuingCursor, false, nil
		}
		if _, err := assembleUsageLogsExport(context.Background(), withProgress, 0, read); !errors.Is(err, errExportTestRead) {
			t.Fatalf("应透传进度错误，实得 %v", err)
		}
		exportTestAssertNoTemp(t, dir)
	})

	t.Run("写入错误", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("TMPDIR", dir)
		overRows := make([]usageLogsExportRow, exportMaxRows)
		calls := 0
		read := func(
			context.Context, store.UsageLogFilters, *store.UsageLogCursor, bool,
		) ([]usageLogsExportRow, bool, *store.UsageLogCursor, bool, error) {
			calls++
			if calls == 1 {
				return bigRows, true, continuingCursor, false, nil
			}
			if files := exportTestTempFiles(t, dir); len(files) == 0 {
				t.Fatal("注入写入错误前应已产生 excelize 临时文件")
			}
			return overRows, false, nil, false, nil
		}
		if _, err := assembleUsageLogsExport(context.Background(), build, 0, read); !errors.Is(err, errUsageLogsExportRowLimit) {
			t.Fatalf("应透传行数上限错误，实得 %v", err)
		}
		if calls != 2 {
			t.Fatalf("应在第二批写入失败，实得 %d 批", calls)
		}
		exportTestAssertNoTemp(t, dir)
	})

	t.Run("取消错误", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("TMPDIR", dir)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		calls := 0
		read := func(
			context.Context, store.UsageLogFilters, *store.UsageLogCursor, bool,
		) ([]usageLogsExportRow, bool, *store.UsageLogCursor, bool, error) {
			calls++
			if calls > 1 {
				t.Fatal("取消后不该再读下一批")
			}
			defer cancel()
			return bigRows, true, continuingCursor, false, nil
		}
		withProgress := build
		withProgress.onProgress = func(int64, int64, bool) error {
			if files := exportTestTempFiles(t, dir); len(files) == 0 {
				t.Fatal("取消前首批发出的临时文件应存在")
			}
			return nil
		}
		if _, err := assembleUsageLogsExport(ctx, withProgress, 0, read); !errors.Is(err, context.Canceled) {
			t.Fatalf("批间应响应取消失败，实得 %v", err)
		}
		exportTestAssertNoTemp(t, dir)
	})
}

// TestExportContentBudget 钉住内容上限：CSV 把 BOM、表头、行间分隔符都算进同一份
// UTF-8 字节预算；XLSX 在压缩字节流越过上限前就拒绝。边界用同构的小预算验证
// （精确填满 / 再超 1 字节），zip 限额器另按真实的 32 MiB / 32 MiB+1 字节验证。
func TestExportContentBudget(t *testing.T) {
	t.Run("CSV 增量预算含 BOM 表头分隔符", func(t *testing.T) {
		writer := newUsageLogsExportCsvWriter("UTC")
		if writer.contentLimit != exportMaxContent {
			t.Fatalf("默认内容上限应为 %d，实得 %d", exportMaxContent, writer.contentLimit)
		}
		base := writer.buffer.Len()
		if want := len(exportCsvBOM) + len(exportBuildCsvHeaderLine("UTC")); base != want {
			t.Fatalf("BOM+表头应占 %d 字节，实得 %d", want, base)
		}
		row := exportSampleRow()
		row.UserName = ""
		line := exportBuildCsvRow(&row, time.UTC)
		separatorBytes := 1

		writer.contentLimit = base + separatorBytes + len(line)
		if err := writer.addBatch([]usageLogsExportRow{row}); err != nil {
			t.Fatalf("恰好填满上限应允许: %v", err)
		}
		if writer.buffer.Len() != writer.contentLimit {
			t.Fatalf("应恰好填满 %d 字节，实得 %d", writer.contentLimit, writer.buffer.Len())
		}
		content, err := writer.Finish()
		if err != nil {
			t.Fatalf("恰好填满时 Finish 不该失败: %v", err)
		}
		if len(content) != writer.contentLimit {
			t.Fatalf("正文应为 %d 字节，实得 %d", writer.contentLimit, len(content))
		}

		over := newUsageLogsExportCsvWriter("UTC")
		over.contentLimit = over.buffer.Len() + separatorBytes + len(line) - 1
		before := over.buffer.Len()
		if err := over.addBatch([]usageLogsExportRow{row}); !errors.Is(err, errUsageLogsExportSizeLimit) {
			t.Fatalf("超 1 字节应报 errUsageLogsExportSizeLimit，实得 %v", err)
		}
		if over.buffer.Len() != before {
			t.Fatalf("越界时缓冲应保持原样：%d -> %d", before, over.buffer.Len())
		}
		content, err = over.Finish()
		if err != nil {
			t.Fatalf("未写入超限内容时 Finish 不该失败: %v", err)
		}
		if len(content) != before {
			t.Fatalf("Finish 只该返回表头 %d 字节，实得 %d", before, len(content))
		}
	})

	t.Run("XLSX 压缩字节边界", func(t *testing.T) {
		rows := []usageLogsExportRow{exportSampleRow(), exportSampleRow()}
		payload := exportTestXlsxPayload(t, rows, exportMaxContent)
		writer, err := newUsageLogsExportXlsxWriter(time.UTC, "UTC")
		if err != nil {
			t.Fatalf("建写出器失败: %v", err)
		}
		if writer.contentLimit != exportMaxContent {
			t.Fatalf("默认内容上限应为 %d，实得 %d", exportMaxContent, writer.contentLimit)
		}
		_ = writer.Close()

		exact := exportTestXlsxPayload(t, rows, len(payload))
		if len(exact) != len(payload) {
			t.Fatalf("恰好等于上限应完整导出：want %d bytes, got %d", len(payload), len(exact))
		}

		over, err := newUsageLogsExportXlsxWriter(time.UTC, "UTC")
		if err != nil {
			t.Fatalf("建写出器失败: %v", err)
		}
		defer func() { _ = over.Close() }()
		over.contentLimit = len(payload) - 1
		if err := over.addBatch(rows); err != nil {
			t.Fatalf("addBatch 失败: %v", err)
		}
		if _, err := over.Finish(); !errors.Is(err, errUsageLogsExportSizeLimit) {
			t.Fatalf("压缩字节超 1 字节应报 errUsageLogsExportSizeLimit，实得 %v", err)
		}
	})

	t.Run("zip 限额器 33554432/33554433", func(t *testing.T) {
		limiter := &exportZipLimitWriter{destination: io.Discard, remaining: exportMaxContent}
		chunk := make([]byte, 1<<20)
		for written := 0; written < exportMaxContent; written += len(chunk) {
			if _, err := limiter.Write(chunk); err != nil {
				t.Fatalf("上限内写入失败: %v", err)
			}
		}
		if limiter.remaining != 0 {
			t.Fatalf("恰好写满后余量应为 0，实得 %d", limiter.remaining)
		}
		if _, err := limiter.Write([]byte{0}); !errors.Is(err, errUsageLogsExportSizeLimit) {
			t.Fatalf("第 %d 字节应被拒绝，实得 %v", exportMaxContent+1, err)
		}
	})
}

func exportTestXlsxPayload(t *testing.T, rows []usageLogsExportRow, limit int) []byte {
	t.Helper()
	writer, err := newUsageLogsExportXlsxWriter(time.UTC, "UTC")
	if err != nil {
		t.Fatalf("建写出器失败: %v", err)
	}
	writer.contentLimit = limit
	if err := writer.addBatch(rows); err != nil {
		t.Fatalf("addBatch 失败: %v", err)
	}
	payload, err := writer.Finish()
	if err != nil {
		t.Fatalf("Finish 失败: %v", err)
	}
	return payload
}
