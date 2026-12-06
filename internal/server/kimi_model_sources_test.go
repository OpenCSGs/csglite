package server

import (
	"testing"

	"github.com/opencsgs/csglite/pkg/api"
)

func TestGroupKimiModelSourcesGroupsBySource(t *testing.T) {
	models := []api.ModelInfo{
		{Model: "Qwen3-0.6B", Source: "local"},
		{Model: "glm-5", Source: "cloud"},
		{Model: "kimi-k3", Source: "cloud"},
		{Model: "deepseek-flash", Source: "pool:missing-pool"},
	}

	groups := groupKimiModelSources(models, "http://127.0.0.1:11435")
	if len(groups) != 2 {
		t.Fatalf("group count = %d, want 2: %#v", len(groups), groups)
	}
	if groups[0].Source != "local" || groups[0].BaseURL != "http://127.0.0.1:11435/ai-gateway/providers/local" {
		t.Fatalf("local group = %#v", groups[0])
	}
	if len(groups[0].Models) != 1 || groups[0].Models[0].Model != "Qwen3-0.6B" {
		t.Fatalf("local models = %#v", groups[0].Models)
	}
	if groups[1].Source != "cloud" || groups[1].BaseURL != "http://127.0.0.1:11435/ai-gateway/providers/csghub" {
		t.Fatalf("cloud group = %#v", groups[1])
	}
	if len(groups[1].Models) != 2 {
		t.Fatalf("cloud models = %#v", groups[1].Models)
	}
}

func TestGroupKimiModelSourcesSkipsUnroutableSources(t *testing.T) {
	models := []api.ModelInfo{
		{Model: "deepseek-flash", Source: "pool:missing-pool"},
		{Model: "glm-5", Source: "cloud"},
	}

	groups := groupKimiModelSources(models, "http://127.0.0.1:11435")
	if len(groups) != 1 || groups[0].Source != "cloud" {
		t.Fatalf("groups = %#v, want only the cloud group", groups)
	}
}
