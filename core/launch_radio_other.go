//go:build !darwin || !cgo

package core

func startupRadio(string) (string, bool) { return "", false }
