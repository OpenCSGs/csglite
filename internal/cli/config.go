package cli

import (
	"context"
	"fmt"
	"github.com/opencsgs/csglite/ee/cluster"
	"os"
	"path/filepath"
	"strings"

	"github.com/opencsgs/csglite/internal/cloud"
	"github.com/opencsgs/csglite/internal/cloudauth"
	"github.com/opencsgs/csglite/internal/config"
	"github.com/spf13/cobra"
)

type configKeySpec struct {
	name        string
	description string
}

var configKeySpecs = []configKeySpec{
	{name: "console_auth_mode", description: "Console login policy: auto (local/LAN exempt) or required; restart to apply"},
	{
		name:        "server_url",
		description: "CSGHub server URL for model marketplace (default: " + config.DefaultServerURL + ")",
	},
	{
		name:        "ai_gateway_url",
		description: "AI Gateway URL for cloud inference models (default: " + cloud.DefaultBaseURL + ")",
	},
	{
		name:        "storage_dir",
		description: "Root storage directory (default: ~/.csghub-lite; sets both model_dir and dataset_dir)",
	},
	{
		name:        "model_dir",
		description: "Directory for downloaded models (default: ~/.csghub-lite/models)",
	},
	{
		name:        "dataset_dir",
		description: "Directory for downloaded datasets (default: ~/.csghub-lite/datasets)",
	},
	{
		name:        "listen_addr",
		description: "Local server listen address (default: " + config.DefaultListenAddr + ")",
	},
	{
		name:        "cluster_secret",
		description: "Shared secret; machines installed with the same secret form one LAN compute cluster automatically",
	},
	{
		name:        "cluster_name",
		description: "Display name for the automatically formed cluster (default: CSGLite Cluster)",
	},
	{
		name:        "token",
		description: "Access token for CSGHub authentication (default: not set)",
	},
}

func newConfigCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Manage csghub-lite configuration",
		Long: strings.Join([]string{
			"Manage csghub-lite configuration.",
			"Configurable keys:\n" + configKeysHelpText(),
			"Examples:\n" +
				"  csghub-lite config show\n" +
				"  csghub-lite config get server_url\n" +
				"  csghub-lite config unset ai_gateway_url\n" +
				"  csghub-lite config set storage_dir /data/csghub-lite\n" +
				"  csghub-lite config set listen_addr :8080",
		}, "\n\n"),
	}

	cmd.AddCommand(newConfigSetCmd(), newConfigUnsetCmd(), newConfigGetCmd(), newConfigShowCmd())
	return cmd
}

func newConfigSetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "set KEY VALUE",
		Short: "Set a configuration value",
		Long: strings.Join([]string{
			"Set a configuration value.",
			"Available keys:\n" + configKeysHelpText(),
			"Examples:\n" +
				"  csghub-lite config set server_url https://my-csghub.example.com\n" +
				"  csghub-lite config set ai_gateway_url https://my-gateway.example.com\n" +
				"  csghub-lite config set storage_dir /data/csghub-lite\n" +
				"  csghub-lite config set listen_addr :8080",
		}, "\n\n"),
		Args: cobra.ExactArgs(2),
		RunE: runConfigSet,
	}
}

func newConfigUnsetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "unset KEY",
		Short: "Unset a configuration value",
		Long: strings.Join([]string{
			"Unset a configuration value and fall back to its default.",
			"Available keys:\n" + configKeysHelpText(),
			"Examples:\n" +
				"  csghub-lite config unset server_url\n" +
				"  csghub-lite config unset ai_gateway_url",
		}, "\n\n"),
		Args: cobra.ExactArgs(1),
		RunE: runConfigUnset,
	}
}

func newConfigGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "get KEY",
		Short: "Get a configuration value",
		Long: strings.Join([]string{
			"Get a configuration value.",
			"Available keys:\n" + configKeysHelpText(),
			"Examples:\n" +
				"  csghub-lite config get server_url\n" +
				"  csghub-lite config get ai_gateway_url",
		}, "\n\n"),
		Args: cobra.ExactArgs(1),
		RunE: runConfigGet,
	}
}

func newConfigShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show",
		Short: "Show all configuration",
		RunE:  runConfigShow,
	}
}

func runConfigSet(cmd *cobra.Command, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}

	key, value := strings.TrimSpace(args[0]), args[1]
	syncToken := false
	clearOAuth := false
	switch key {
	case "server_url":
		serverURL := strings.TrimSpace(value)
		if serverURL == "" {
			serverURL = config.DefaultServerURL
		}
		if serverURL != strings.TrimSpace(cfg.ServerURL) {
			syncToken = strings.TrimSpace(cfg.Token) != "" || cloudauth.HasActiveOAuthSession(cfg)
			clearOAuth = true
			cfg.Token = ""
			cfg.OpenCSGAPIKey = ""
		}
		cfg.ServerURL = serverURL
	case "ai_gateway_url":
		gatewayURL := strings.TrimSpace(value)
		if gatewayURL != strings.TrimSpace(cfg.AIGatewayURL) {
			cfg.OpenCSGAPIKey = ""
		}
		cfg.AIGatewayURL = gatewayURL
	case "storage_dir":
		dir, err := requiredPathValue(value)
		if err != nil {
			return fmt.Errorf("invalid storage_dir: %w", err)
		}
		cfg.ModelDir = config.ModelDirForStorage(dir)
		cfg.DatasetDir = config.DatasetDirForStorage(dir)
		if err := ensureDir(cfg.ModelDir); err != nil {
			return fmt.Errorf("creating model directory: %w", err)
		}
		if err := ensureDir(cfg.DatasetDir); err != nil {
			return fmt.Errorf("creating dataset directory: %w", err)
		}
	case "model_dir":
		dir, err := requiredPathValue(value)
		if err != nil {
			return fmt.Errorf("invalid model_dir: %w", err)
		}
		cfg.ModelDir = dir
		if err := ensureDir(cfg.ModelDir); err != nil {
			return fmt.Errorf("creating model directory: %w", err)
		}
	case "dataset_dir":
		dir, err := requiredPathValue(value)
		if err != nil {
			return fmt.Errorf("invalid dataset_dir: %w", err)
		}
		cfg.DatasetDir = dir
		if err := ensureDir(cfg.DatasetDir); err != nil {
			return fmt.Errorf("creating dataset directory: %w", err)
		}
	case "console_auth_mode":
		mode, err := config.ParseConsoleAuthMode(value)
		if err != nil {
			return err
		}
		cfg.Console.AuthMode = mode
	case "listen_addr":
		cfg.ListenAddr = strings.TrimSpace(value)
	case "token":
		clearOAuth = true
		cfg.Token = strings.TrimSpace(value)
		cfg.OpenCSGAPIKey = ""
	case "cluster_secret":
		secret := strings.TrimSpace(value)
		if len(secret) < cluster.MinAutoFormSecretLen {
			return fmt.Errorf("cluster_secret must be at least %d characters", cluster.MinAutoFormSecretLen)
		}
		if len(secret) < cluster.RecommendedAutoFormSecretLen {
			fmt.Fprintf(os.Stderr, "Warning: a short cluster secret is easy to guess; %d or more characters are recommended.\n", cluster.RecommendedAutoFormSecretLen)
		}
		cfg.Cluster.Secret = secret
	case "cluster_name":
		cfg.Cluster.Name = strings.TrimSpace(value)
	default:
		return fmt.Errorf("unknown config key %q (valid: %s)", key, supportedConfigKeys())
	}

	if err := config.Save(cfg); err != nil {
		return fmt.Errorf("saving config: %w", err)
	}
	if clearOAuth {
		if mgr, mgrErr := cloudauth.DefaultManager(); mgrErr == nil {
			_ = mgr.RevokeAndDelete(commandContext(cmd))
		}
	}
	if key == "token" {
		warnIfTokenSyncFailed(cfg)
	} else if key == "server_url" || syncToken {
		warnIfAuthReloadFailed(cfg)
	}

	fmt.Printf("Set %s = %s\n", key, displayConfigValue(cfg, key))
	if key == "cluster_secret" || key == "cluster_name" || key == "console_auth_mode" {
		fmt.Println("Restart the server for the settings to take effect: csghub-lite restart")
	}
	return nil
}

func runConfigUnset(cmd *cobra.Command, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}

	key := strings.TrimSpace(args[0])
	syncToken := false
	clearOAuth := false
	switch key {
	case "server_url":
		if strings.TrimSpace(cfg.ServerURL) != config.DefaultServerURL {
			syncToken = strings.TrimSpace(cfg.Token) != "" || cloudauth.HasActiveOAuthSession(cfg)
			clearOAuth = true
			cfg.Token = ""
			cfg.OpenCSGAPIKey = ""
		}
		cfg.ServerURL = config.DefaultServerURL
	case "ai_gateway_url":
		if strings.TrimSpace(cfg.AIGatewayURL) != "" {
			cfg.OpenCSGAPIKey = ""
		}
		cfg.AIGatewayURL = ""
	case "console_auth_mode":
		cfg.Console.AuthMode = ""
	case "cluster_secret":
		cfg.Cluster.Secret = ""
	case "cluster_name":
		cfg.Cluster.Name = ""
	default:
		return fmt.Errorf("config key %q cannot be unset (valid: server_url, ai_gateway_url, cluster_secret, cluster_name, console_auth_mode)", key)
	}

	if err := config.Save(cfg); err != nil {
		return fmt.Errorf("saving config: %w", err)
	}
	if clearOAuth {
		if mgr, mgrErr := cloudauth.DefaultManager(); mgrErr == nil {
			_ = mgr.RevokeAndDelete(commandContext(cmd))
		}
	}
	if key == "server_url" || syncToken {
		warnIfAuthReloadFailed(cfg)
	}

	fmt.Printf("Unset %s; using %s\n", key, displayConfigValue(cfg, key))
	return nil
}

func runConfigGet(cmd *cobra.Command, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}

	key := args[0]
	switch key {
	case "server_url":
		fmt.Println(cfg.ServerURL)
	case "ai_gateway_url":
		fmt.Println(effectiveAIGatewayURL(cfg))
	case "storage_dir":
		fmt.Println(cfg.StorageDir())
	case "model_dir":
		fmt.Println(cfg.ModelDir)
	case "dataset_dir":
		fmt.Println(cfg.DatasetDir)
	case "console_auth_mode":
		mode, err := cfg.EffectiveConsoleAuthMode()
		if err != nil {
			return err
		}
		fmt.Println(mode)
	case "listen_addr":
		fmt.Println(cfg.ListenAddr)
	case "token":
		fmt.Println(displayCloudAuthToken(cfg))
	case "cluster_secret":
		fmt.Println(maskedToken(cfg.Cluster.Secret))
	case "cluster_name":
		fmt.Println(cfg.Cluster.Name)
	default:
		return fmt.Errorf("unknown config key %q (valid: %s)", key, supportedConfigKeys())
	}
	return nil
}

func runConfigShow(cmd *cobra.Command, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}

	mode, err := cfg.EffectiveConsoleAuthMode()
	if err != nil {
		return err
	}
	fmt.Printf("console_auth_mode: %s\n", mode)
	fmt.Printf("server_url:      %s\n", cfg.ServerURL)
	fmt.Printf("ai_gateway_url:  %s\n", effectiveAIGatewayURL(cfg))
	fmt.Printf("storage_dir:     %s\n", cfg.StorageDir())
	fmt.Printf("model_dir:       %s\n", cfg.ModelDir)
	fmt.Printf("dataset_dir:     %s\n", cfg.DatasetDir)
	fmt.Printf("listen_addr:     %s\n", cfg.ListenAddr)
	if strings.TrimSpace(cfg.Token) == "" && cloudauth.HasActiveOAuthSession(cfg) {
		fmt.Printf("auth_mode:       oauth\n")
	}
	fmt.Printf("token:           %s\n", displayCloudAuthToken(cfg))
	fmt.Printf("cluster_secret:  %s\n", maskedToken(cfg.Cluster.Secret))
	fmt.Printf("cluster_name:    %s\n", cfg.Cluster.Name)
	return nil
}

func requiredPathValue(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", fmt.Errorf("path cannot be empty")
	}
	return filepath.Clean(trimmed), nil
}

func ensureDir(path string) error {
	return os.MkdirAll(path, 0o755)
}

func maskedToken(token string) string {
	if token == "" {
		return "(not set)"
	}
	if len(token) <= 4 {
		return token + "****"
	}
	return token[:4] + "****"
}

func supportedConfigKeys() string {
	names := make([]string, 0, len(configKeySpecs))
	for _, spec := range configKeySpecs {
		names = append(names, spec.name)
	}
	return strings.Join(names, ", ")
}

func configKeysHelpText() string {
	var builder strings.Builder
	for i, spec := range configKeySpecs {
		if i > 0 {
			builder.WriteByte('\n')
		}
		fmt.Fprintf(&builder, "  %-15s %s", spec.name, spec.description)
	}
	return builder.String()
}

func effectiveAIGatewayURL(cfg *config.Config) string {
	if strings.TrimSpace(cfg.AIGatewayURL) == "" {
		return cloud.DefaultBaseURL
	}
	return strings.TrimSpace(cfg.AIGatewayURL)
}

func displayConfigValue(cfg *config.Config, key string) string {
	switch key {
	case "console_auth_mode":
		mode, err := config.ParseConsoleAuthMode(cfg.Console.AuthMode)
		if err != nil {
			return cfg.Console.AuthMode
		}
		return mode
	case "storage_dir":
		return cfg.StorageDir()
	case "model_dir":
		return cfg.ModelDir
	case "dataset_dir":
		return cfg.DatasetDir
	case "listen_addr":
		return cfg.ListenAddr
	case "server_url":
		return cfg.ServerURL
	case "ai_gateway_url":
		return effectiveAIGatewayURL(cfg)
	case "token":
		return displayCloudAuthToken(cfg)
	case "cluster_secret":
		return maskedToken(cfg.Cluster.Secret)
	case "cluster_name":
		return cfg.Cluster.Name
	default:
		return ""
	}
}

func displayCloudAuthToken(cfg *config.Config) string {
	if cfg != nil && strings.TrimSpace(cfg.Token) == "" && cloudauth.HasActiveOAuthSession(cfg) {
		return "(oauth session)"
	}
	if cfg == nil {
		return maskedToken("")
	}
	return maskedToken(cfg.Token)
}

func commandContext(cmd *cobra.Command) context.Context {
	if cmd != nil && cmd.Context() != nil {
		return cmd.Context()
	}
	return context.Background()
}
