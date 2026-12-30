package cli

import (
	"testing"
	"time"

	"github.com/opencsgs/csglite/ee/cluster"
)

func TestClusterDistributedCLIFlagsAndSubcommands(t *testing.T) {
	root := newClusterCmd()
	found := false
	for _, sub := range root.Commands() {
		if sub.Name() == "distributed" {
			found = true
			if len(sub.Aliases) == 0 || sub.Aliases[0] != "dist" {
				t.Fatalf("expected alias dist, got %v", sub.Aliases)
			}
			wantSubs := map[string]bool{
				"preflight": true, "create": true, "ls": true, "show": true,
				"logs": true, "start": true, "stop": true, "rm": true, "publish": true,
			}
			for _, child := range sub.Commands() {
				delete(wantSubs, child.Name())
			}
			if len(wantSubs) > 0 {
				t.Fatalf("missing distributed subcommands: %v", wantSubs)
			}
		}
	}
	if !found {
		t.Fatal("distributed subcommand not registered under cluster")
	}

	flags := distSpecFlags{
		name:         "ds4-2node",
		engine:       "vllm",
		vllmMode:     "headless",
		kind:         "chat",
		nodes:        "uuid-1, uuid-2",
		tp:           2,
		pp:           1,
		gpuMem:       0.85,
		readyTimeout: 45 * time.Minute,
		autoRecover:  true,
		imageRef:     "10.0.0.5:5000/vllm:gb10",
		imageSource:  "registry",
		modelSource:  "local_path",
		localPath:    "/models/ds4",
		extraEnv:     []string{"NCCL_DEBUG=INFO"},
		extraArgs:    []string{"--max-model-len", "8192"},
	}
	spec, err := flags.toSpec()
	if err != nil {
		t.Fatalf("toSpec failed: %v", err)
	}
	cluster.NormalizeDistributedSpec(&spec)
	if err := cluster.ValidateDistributedSpec(spec); err != nil {
		t.Fatalf("ValidateDistributedSpec failed: %v", err)
	}
	if len(spec.Nodes) != 2 || spec.Nodes[0].NodeUUID != "uuid-1" || spec.Nodes[1].Rank != 1 {
		t.Fatalf("unexpected nodes: %+v", spec.Nodes)
	}
	if spec.ReadyTimeoutSeconds != 2700 || spec.ExtraEnv["NCCL_DEBUG"] != "INFO" {
		t.Fatalf("unexpected spec options: %+v", spec)
	}
}
