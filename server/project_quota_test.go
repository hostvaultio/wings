package server

import (
	"encoding/json"
	"testing"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/remote"
)

func TestSuspensionSurvivesRejectedProjectQuotaConfiguration(t *testing.T) {
	cfg := &config.Configuration{AuthenticationToken: "test"}
	cfg.System.ProjectQuotaInodeLimit = 64
	config.Set(cfg)
	defer config.Set(&config.Configuration{AuthenticationToken: "test"})

	s := &Server{}
	err := s.SyncWithConfiguration(remote.ServerConfigurationResponse{
		Settings: json.RawMessage(`{"suspended":true,"mounts":[{"source":"/external","target":"/extra","read_only":false}]}`),
	})
	if err == nil {
		t.Fatal("accepted a writable custom mount with project quotas")
	}
	if !s.IsSuspended() {
		t.Fatal("rejected storage settings prevented suspension")
	}
}
