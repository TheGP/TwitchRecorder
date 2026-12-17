//go:build !windows

package main

import "os"

func openLiveFile(path string) (*os.File, error) {
	return os.Open(path)
}
