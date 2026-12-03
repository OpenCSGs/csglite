package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/opencsgs/csglite/ee/cluster"
	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/model"
	"github.com/opencsgs/csglite/internal/server"
	"github.com/spf13/cobra"
)

func newImportCmd() *cobra.Command {
	var overwrite bool
	cmd := &cobra.Command{
		Use:     "import MODEL PATH",
		Short:   "Import a model directory, archive, or single weights file",
		Long:    "Copy a model into the configured local model library. MODEL uses the namespace/name format, and the service can be stopped.",
		Example: "  csghub-lite import local/my-model ./my-model",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(args[0]) == "" {
				return fmt.Errorf("model ID is required")
			}
			if args[1] == "" {
				return fmt.Errorf("model path is required")
			}
			path := filepath.Clean(args[1])
			info, err := os.Lstat(path)
			if err != nil {
				return fmt.Errorf("reading model source: %w", err)
			}
			kind := model.ImportSourceFile
			switch {
			case info.IsDir():
				kind = model.ImportSourceDirectory
			case !info.Mode().IsRegular():
				return fmt.Errorf("expected a regular file or directory: %s", path)
			case isModelArchive(path):
				kind = model.ImportSourceArchive
			}
			cfg, err := config.Load()
			if err != nil {
				return fmt.Errorf("loading config: %w", err)
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			manager := model.NewManager(cfg)
			lm, err := manager.ImportContext(ctx, model.ImportOptions{
				ModelID:   args[0],
				Source:    path,
				Kind:      kind,
				Overwrite: overwrite,
				BeforeInstall: func(modelID string) error {
					deployments, err := cluster.ReadLocalDeployments(filepath.Join(cfg.StorageDir(), "cluster"))
					if err != nil {
						return fmt.Errorf("checking managed deployments: %w", err)
					}
					for _, d := range deployments {
						if d.ArtifactSource == "opencsg" && d.Repository == modelID && d.Status.Phase != "deleted" && d.Desired != "deleted" {
							return fmt.Errorf("model is used by managed deployment %s", d.Name)
						}
					}
					return nil
				},
			})
			if err != nil {
				return fmt.Errorf("importing model: %w", err)
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(server.LocalModelImportResponse(cfg, manager, lm))
		},
	}
	cmd.Flags().BoolVar(&overwrite, "overwrite", false, "replace an existing model of this ID")
	return cmd
}

func isModelArchive(path string) bool {
	name := strings.ToLower(path)
	return strings.HasSuffix(name, ".zip") || strings.HasSuffix(name, ".tar") || strings.HasSuffix(name, ".tar.gz") || strings.HasSuffix(name, ".tgz")
}
