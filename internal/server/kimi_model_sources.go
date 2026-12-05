package server

import (
	"context"
	"fmt"
	"strings"

	"github.com/opencsgs/csglite/internal/kimiagent"
	"github.com/opencsgs/csglite/pkg/api"
)

// kimiModelSources groups every available model by source so Kimi Code can
// switch between local, cloud, third-party provider, and pool models. Each
// group keeps the scoped base URL of its source, so widening the list does not
// change where a request is routed.
func (s *Server) kimiModelSources(ctx context.Context) ([]kimiagent.ModelSource, error) {
	models, err := s.listAvailableModelsWithRefresh(ctx, true)
	if err != nil {
		return nil, fmt.Errorf("listing available models: %w", err)
	}
	return groupKimiModelSources(models, s.localBaseURL()), nil
}

func groupKimiModelSources(models []api.ModelInfo, baseURL string) []kimiagent.ModelSource {
	groups := make([]kimiagent.ModelSource, 0, 4)
	index := make(map[string]int, 4)
	for _, item := range models {
		modelID := strings.TrimSpace(item.Model)
		if modelID == "" {
			continue
		}
		source := strings.TrimSpace(item.Source)
		position, ok := index[source]
		if !ok {
			scoped, err := providerScopedBaseURL(baseURL, source)
			if err != nil {
				// A disabled pool or removed provider has no route. Leaving its
				// models out keeps the rest of the list usable.
				continue
			}
			position = len(groups)
			index[source] = position
			groups = append(groups, kimiagent.ModelSource{Source: source, BaseURL: scoped})
		}
		groups[position].Models = append(groups[position].Models, item)
	}
	return groups
}
