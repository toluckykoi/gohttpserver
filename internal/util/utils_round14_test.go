package util

import "testing"

// 文件名可包含 %0A/%0D 解码出的换行；日志清洗必须连换行/制表一起剥离，
// 否则攻击者能在访问日志里伪造整行记录。
func TestSanitizeLogInputRemovesAllControlChars(t *testing.T) {
	input := "a\nb\rc\td\x00e\x7ff"
	if got := SanitizeLogInput(input); got != "abcdef" {
		t.Fatalf("SanitizeLogInput(%q) = %q, want %q", input, got, "abcdef")
	}
}

func TestSanitizeLogInputKeepsUnicode(t *testing.T) {
	const name = "目录/文件-😀.txt"
	if got := SanitizeLogInput(name); got != name {
		t.Fatalf("SanitizeLogInput(%q) = %q, want unchanged", name, got)
	}
}
