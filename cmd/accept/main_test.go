package main

import (
	"bytes"
	"strings"
	"testing"
)

const reachableJob = `{
  "cabinets": [["a",1],["b",1],["buffer",1]],
  "boxes": [["x","a","red"],["y","b","blue"]],
  "target": [["x","b"],["y","a"]],
  "bufferWindow": [1,2],
  "permitCount": 3
}`

const badLayoutJob = `{
  "cabinets": [["a",2],["b",1]],
  "boxes": [["x","a","red"],["y","a","blue"]],
  "target": [["x","b"],["y","b"]],
  "permitCount": 8
}`

func TestCLIRunJSON(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"-stdin", "-json"}, strings.NewReader(reachableJob), &out); err != nil {
		t.Fatalf("run 失败: %v", err)
	}
	got := out.String()
	for _, want := range []string{`"verdict": "REACHABLE"`, `"moveCount": 3`, `"bufferPeak": 1`} {
		if !strings.Contains(got, want) {
			t.Errorf("输出缺少 %s\n%s", want, got)
		}
	}
}

func TestCLIHumanReport(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"-stdin"}, strings.NewReader(reachableJob), &out); err != nil {
		t.Fatalf("run 失败: %v", err)
	}
	got := out.String()
	for _, want := range []string{"结论: REACHABLE", "oracle 重放: 序列逐步合法且到达目标", "盒 x"} {
		if !strings.Contains(got, want) {
			t.Errorf("人类可读输出缺少 %q\n%s", want, got)
		}
	}
}

func TestCLIBadLayout(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"-stdin", "-json"}, strings.NewReader(badLayoutJob), &out); err != nil {
		t.Fatalf("run 失败: %v", err)
	}
	if !strings.Contains(out.String(), "BAD_LAYOUT") {
		t.Errorf("期望 BAD_LAYOUT，输出: %s", out.String())
	}
}

func TestCLIMissingInput(t *testing.T) {
	var out bytes.Buffer
	if err := run(nil, strings.NewReader(""), &out); err == nil {
		t.Fatal("无输入时应返回错误")
	}
}

func TestCLIInvalidJSON(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"-stdin"}, strings.NewReader("{not json"), &out); err == nil {
		t.Fatal("非法 JSON 应返回错误")
	}
}
