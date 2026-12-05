//go:build windows

package util

import "syscall"

// WindowsLongPathBase 查询 path 在磁盘上的真实文件名（LongName）。Windows 的
// FindFirstFile 即使传入 8.3 短名也会在 cFileName 返回长名；调用方须先确认
// path 存在且不含通配符，避免把 pattern 语义带进访问控制判断。
func WindowsLongPathBase(path string) string {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return ""
	}
	var data syscall.Win32finddata
	h, err := syscall.FindFirstFile(p, &data)
	if err != nil {
		return ""
	}
	syscall.FindClose(h)
	return syscall.UTF16ToString(data.FileName[:])
}

// WindowsShortPathName 返回 path 的 8.3 短名；卷未生成短名或路径不存在时返回空串。
func WindowsShortPathName(path string) string {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return ""
	}
	buf := make([]uint16, 32768)
	n, err := syscall.GetShortPathName(p, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:n])
}
