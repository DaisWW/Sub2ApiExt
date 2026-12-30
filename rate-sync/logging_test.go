package main

import (
	"strings"
	"testing"
)

func TestClassifyLogLine(t *testing.T) {
	tests := []struct {
		name   string
		line   string
		status logStatus
	}{
		{name: "success update", line: "2026/08/26 09:21:14 已更新账号 foo(1) 上游倍率", status: logStatusOK},
		{name: "failure", line: "2026/08/26 09:21:14 [foo] 同步失败: 请求上游失败", status: logStatusFail},
		{name: "skip", line: "2026/08/26 09:21:14 [foo] 暂不自动: 多账号", status: logStatusSkip},
		{name: "summary failure", line: "2026/08/26 09:21:14 同步检查完成: 可用绑定=1 已检查=1 检查正常=0 暂不自动=0 失败=1", status: logStatusFail},
		{name: "summary skip", line: "2026/08/26 09:21:14 同步检查完成: 可用绑定=2 已检查=1 检查正常=1 暂不自动=1 失败=0", status: logStatusSkip},
		{name: "summary success", line: "2026/08/26 09:21:14 同步检查完成: 可用绑定=1 已检查=1 检查正常=1 暂不自动=0 失败=0", status: logStatusOK},
		{name: "recheck only", line: "同步检查完成: 自动同步正常=0 已核价待复查=3", status: logStatusInfo},
		{name: "normal with idle", line: "同步检查完成: 自动同步正常=1 已核价待复查=3", status: logStatusOK},
		{name: "first bill", line: "同步检查完成: 自动同步正常=0 等待首次计费=1", status: logStatusSkip},
		{name: "cooldown", line: "同步检查完成: 自动同步正常=1 上游限流待重试=1", status: logStatusSkip},
		{name: "usage cooldown", line: "[test] 本轮跳过: 已识别模板 sub2api_usage 请求失败: 上游返回 HTTP 429", status: logStatusSkip},
		{name: "unavailable", line: "同步检查完成: 自动同步正常=1 尚未支持取价=1", status: logStatusFail},
		{name: "access", line: "同步检查完成: 自动同步正常=1 等待首次计费=1 上游权限异常=1", status: logStatusFail},
		{name: "checked", line: "2026/08/26 09:21:14 [foo] 检查: 无新增用量", status: logStatusOK},
		{name: "stable", line: "2026/08/26 09:21:14 [foo] 倍率稳定: 当前 0.1000 = 预期 0.1000", status: logStatusOK},
		{name: "preview", line: "2026/08/26 09:21:14 [foo] 预览更新: 原 0.2000 -> 预期 0.1000", status: logStatusOK},
		{name: "run", line: "2026/08/26 09:21:13 开始自动发现并同步价格", status: logStatusRun},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyLogLine(tt.line); got != tt.status {
				t.Fatalf("classifyLogLine() = %q, want %q", got, tt.status)
			}
		})
	}
}

func TestStatusLogWriterAddsMarkerAfterTimestamp(t *testing.T) {
	var output strings.Builder
	writer := &statusLogWriter{dst: &output}
	if _, err := writer.Write([]byte("2026/08/26 09:21:14 [foo] 已更新账号 foo(1) 上游倍率\n")); err != nil {
		t.Fatal(err)
	}
	if got := output.String(); !strings.Contains(got, "2026/08/26 09:21:14 [OK] [foo] 已更新账号") {
		t.Fatalf("missing status marker: %q", got)
	}
}

func TestStatusLogWriterCanColorOnlyTheMarker(t *testing.T) {
	var output strings.Builder
	writer := &statusLogWriter{dst: &output, color: true}
	if _, err := writer.Write([]byte("2026/08/26 09:21:14 [foo] 同步失败: 请求上游失败\n")); err != nil {
		t.Fatal(err)
	}
	got := output.String()
	if !strings.Contains(got, ansiRed+"[FAIL] "+ansiReset) {
		t.Fatalf("missing red failure marker: %q", got)
	}
	if strings.Contains(got, ansiRed+"[FAIL] "+ansiReset+"2026") {
		t.Fatal("color should not wrap the whole line")
	}
}

func TestStatusLogWriterDoesNotDuplicateMarker(t *testing.T) {
	var output strings.Builder
	writer := &statusLogWriter{dst: &output}
	line := "2026/08/26 09:21:14 [FAIL] [foo] 同步失败: 请求上游失败\n"
	if _, err := writer.Write([]byte(line)); err != nil {
		t.Fatal(err)
	}
	if got := output.String(); got != line {
		t.Fatalf("marker duplicated or line changed: %q", got)
	}
}

func TestStatusLogWriterDoesNotDecorateTableMarker(t *testing.T) {
	var output strings.Builder
	writer := &statusLogWriter{dst: &output}
	line := "2026/08/26 09:21:14 [TABLE] 账户倍率同步（账号数=1）\n"
	if _, err := writer.Write([]byte(line)); err != nil {
		t.Fatal(err)
	}
	if got := output.String(); got != line {
		t.Fatalf("table marker duplicated or line changed: %q", got)
	}
}
