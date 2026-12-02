//go:build !linux && !darwin && !windows

package main

import "errors"

func newPlatformClipboard() (clipBackend, error) {
	return nil, errors.New("当前系统不支持剪贴板同步")
}
