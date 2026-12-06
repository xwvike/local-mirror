//go:build windows

package utils

import "golang.org/x/sys/windows"

// DiskFree 返回 path 所在卷上当前用户可用的字节数。测试可替换，
// 用来模拟磁盘满场景
var DiskFree = func(path string) (uint64, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var free uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, nil, nil); err != nil {
		return 0, err
	}
	return free, nil
}
