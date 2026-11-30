package opsmail

import (
	"strings"
	"testing"
	"time"
)

func TestNewRequiresFullConfig(t *testing.T) {
	if w, err := New(Config{}); w != nil || err != nil {
		t.Fatalf("全空应为不启用: %v %v", w, err)
	}
	if _, err := New(Config{Host: "smtp.example.com"}); err == nil {
		t.Fatal("半配置必须报错")
	}
	full := Config{Host: "smtp.example.com", Username: "notify@example.com", Password: "x", OpsTo: "a@example.com, b@example.com"}
	w, err := New(full)
	if err != nil || len(w.to) != 2 || w.site != "https://omnisline.com" {
		t.Fatalf("完整配置: %+v %v", w, err)
	}
	full.OpsTo = "not-an-address"
	if _, err := New(full); err == nil {
		t.Fatal("无效收件人必须报错")
	}
}

func TestBuildMessageEncodesSubjectAndBlocksHeaderInjection(t *testing.T) {
	msg := string(buildMessage("notify@example.com", []string{"ops@example.com"}, "[万象] 2 项\r\nBcc: evil@example.com", "第一行\n第二行",
		time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)))
	head, body, ok := strings.Cut(msg, "\r\n\r\n")
	if !ok {
		t.Fatal("缺少头部与正文分隔")
	}
	if strings.Contains(head, "\r\nBcc:") {
		t.Fatalf("标题中的换行不得注入头部: %q", head)
	}
	if !strings.Contains(head, "Subject: =?utf-8?q?") || !strings.Contains(head, "Content-Type: text/plain; charset=utf-8") {
		t.Fatalf("头部编码不正确: %q", head)
	}
	if body != "第一行\r\n第二行" {
		t.Fatalf("正文行尾应为 CRLF: %q", body)
	}
}
