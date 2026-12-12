//go:build !linux

package config

import "fmt"

func mounted(string) error { return fmt.Errorf("mount assertions require Linux") }
