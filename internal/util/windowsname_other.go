//go:build !windows

package util

// WindowsLongPathBase 在非 Windows 平台无意义；调用方仅在 Windows 分支使用。
func WindowsLongPathBase(string) string { return "" }

// WindowsShortPathName 在非 Windows 平台无意义；调用方仅在 Windows 分支使用。
func WindowsShortPathName(string) string { return "" }
