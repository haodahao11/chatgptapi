//go:build !windows && !linux && !darwin

package admin

import "errors"

func diskSpaceBytes(path string) (int64, int64, error) {
	return 0, 0, errors.New("当前平台尚不支持磁盘容量查询")
}
