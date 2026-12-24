//go:build windows

package admin

import (
	"path/filepath"

	"golang.org/x/sys/windows"
)

func diskSpaceBytes(path string) (int64, int64, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return 0, 0, err
	}
	name, err := windows.UTF16PtrFromString(absolute)
	if err != nil {
		return 0, 0, err
	}
	var available, total, free uint64
	if err := windows.GetDiskFreeSpaceEx(name, &available, &total, &free); err != nil {
		return 0, 0, err
	}
	return int64(total), int64(available), nil
}
