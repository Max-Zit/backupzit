//go:build !linux && !windows && !darwin

package agent

import "github.com/max-zit/backupzit/internal/api"

func collectResources() *api.AgentResources { return nil }
