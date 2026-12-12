//go:build !integration

package main

import (
	"github.com/MoMoJee/fetchlane/internal/config"
	"github.com/MoMoJee/fetchlane/internal/tasks"
)

func enableTestFixture(config.Settings, *tasks.Service) error { return nil }
