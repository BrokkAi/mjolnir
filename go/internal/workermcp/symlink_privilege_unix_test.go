//go:build unix

package workermcp

func symlinkPrivilegeMissing(error) bool { return false }
