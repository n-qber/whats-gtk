//go:build !linux || !cgo

package memreclaim

func trimNativeHeap() {}
