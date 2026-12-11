//go:build !linux && !darwin && !windows

package main

import "errors"

func hostMemory() (string, uint64, error) {
	return "", 0, errors.New("host memory measurement unsupported")
}
