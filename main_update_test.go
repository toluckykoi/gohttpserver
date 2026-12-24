package main

import (
	"net/url"
	"testing"
)

// TestUpdateServerConfigUsesHTTPS 校验内置更新源为预期的 HTTPS 地址（不发起任何网络请求）。
func TestUpdateServerConfigUsesHTTPS(t *testing.T) {
	u, err := url.Parse(updateServerConfig.BaseURL)
	if err != nil {
		t.Fatalf("解析内置更新地址失败: %v", err)
	}
	if u.Scheme != "https" {
		t.Errorf("内置更新地址应使用 https，当前为 %q", u.Scheme)
	}
	if u.Host != "update.toluckykoi.com" {
		t.Errorf("内置更新地址主机应为 update.toluckykoi.com，当前为 %q", u.Host)
	}
	if u.Path != "/" {
		t.Errorf("内置更新地址应保留尾部斜杠，当前路径为 %q", u.Path)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		t.Errorf("内置更新地址不应包含用户信息、查询串或片段: %q", updateServerConfig.BaseURL)
	}
}
