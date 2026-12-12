//go:build !linux

package tasks

import "os"

func syncDir(*os.Root, string) error { return nil }
