package modelregistry

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/opencsgs/csglite/internal/cloudauth"
	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/csghub"
	artifactregistry "github.com/opencsgs/csglite/internal/registry"
)

type Source = artifactregistry.Source

const (
	SourceOpenCSG     = artifactregistry.SourceOpenCSG
	SourceHuggingFace = artifactregistry.SourceHuggingFace
	SourceModelScope  = artifactregistry.SourceModelScope
)

type ListOptions struct {
	Search         string
	Sort           string
	Page           int
	PerPage        int
	Framework      string
	Task           string
	UpstreamSource string
	ModelParamsMin string
	ModelParamsMax string
}

// Registry is the provider-neutral model artifact contract. csghub.Model and
// csghub.RepoFile remain the canonical wire DTOs for compatibility with the
// existing Marketplace API; adapters must normalize their provider payloads.
type Registry interface {
	Source() Source
	DefaultRevision() string
	ListModels(context.Context, ListOptions) ([]csghub.Model, int, error)
	GetModel(context.Context, string, string) (*csghub.Model, error)
	ListFiles(context.Context, string, string) ([]csghub.RepoFile, string, error)
	ReadFile(context.Context, string, string, string) (string, error)
	DownloadSnapshot(context.Context, string, string, string, []string, csghub.SnapshotProgressFunc) ([]csghub.RepoFile, string, error)
}

// RepoSizeFiller is implemented by registries that can fill csghub.Model.RepoSize
// in a batch. OpenCSG answers a whole batch in one call. It is optional so test
// doubles do not have to implement it.
type RepoSizeFiller interface {
	FillRepoSizes(context.Context, []csghub.Model) error
}

// FileSizeFiller is implemented by registries whose metadata can leave the
// repository size unknown. It sums the file tree instead, which costs one
// request per directory, so callers bound how many models they pass and give
// the smallest size they would reject. It is optional so test doubles do not
// have to implement it.
type FileSizeFiller interface {
	FillFileSizes(context.Context, []csghub.Model, int64) error
}

// LocalModelFilterLister is implemented by registries backed by the hub
// local-model-filter endpoint. It is optional: HuggingFace and ModelScope do not
// implement it, so the caller falls back to the local scan filter.
type LocalModelFilterLister interface {
	ListLocalModelFilter(context.Context, csghub.LocalModelFilterRequest) (*csghub.LocalModelFilterResponse, error)
	// ListLocalModelFilterAnonymous retries without credentials after the hub
	// rejects the token. It must not clear or rewrite the configured token.
	ListLocalModelFilterAnonymous(context.Context, csghub.LocalModelFilterRequest) (*csghub.LocalModelFilterResponse, error)
}

func NormalizeSource(value string) (Source, error) {
	return artifactregistry.NormalizeSource(value)
}

func New(cfg *config.Config, source Source) (Registry, error) {
	if cfg == nil {
		return nil, errors.New("config is required")
	}
	switch source {
	case SourceOpenCSG:
		return NewOpenCSGWithClient(cloudauth.NewCSGHubClient(cfg)), nil
	case SourceHuggingFace:
		return NewHuggingFace(
			config.ResolveHuggingFaceEndpoint(cfg.HuggingFaceEndpoint),
			firstNonEmpty(firstEnvironmentValue(config.EnvHuggingFaceToken, config.EnvHuggingFaceHubToken), cfg.HuggingFaceToken),
		), nil
	case SourceModelScope:
		return NewModelScope(
			firstNonEmpty(firstEnvironmentValue(config.EnvModelScopeEndpoint), cfg.ModelScopeEndpoint, config.DefaultModelScopeEndpoint),
			firstNonEmpty(firstEnvironmentValue(config.EnvModelScopeToken, config.EnvModelScopeAPIKey), cfg.ModelScopeToken),
		), nil
	default:
		return nil, fmt.Errorf("unsupported artifact source %q", source)
	}
}

func firstEnvironmentValue(names ...string) string {
	for _, name := range names {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			return value
		}
	}
	return ""
}

func ResolveRevision(requested, fallback string) string {
	return artifactregistry.ResolveRevision(requested, fallback)
}

func ParseRepoID(repoID string) (string, string, error) {
	return artifactregistry.ParseRepoID(repoID)
}
