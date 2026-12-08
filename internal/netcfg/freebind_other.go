//go:build !linux

package netcfg

func setFreebind(int, bool) {}
