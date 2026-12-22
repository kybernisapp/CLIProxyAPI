package registry

import (
	"bytes"
	_ "embed"
	"fmt"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog"
	log "github.com/sirupsen/logrus"
)

//go:embed models/codex_client_models.json
var embeddedCodexClientModelsJSON []byte

func init() {
	if _, err := loadCodexClientModelsFromBytes(embeddedCodexClientModelsJSON, "embed"); err != nil {
		log.Warnf("registry: failed to parse embedded codex_client_models.json (Codex client catalog will remain unavailable until a valid remote refresh): %v", err)
	}
}

// GetCodexClientModelsJSON returns the current Codex client model catalog.
func GetCodexClientModelsJSON() []byte {
	data, _ := GetCodexClientModelsSnapshot()
	return data
}

// GetCodexClientModelsRevision returns the current revision of the Codex client model catalog.
func GetCodexClientModelsRevision() uint64 {
	modelsCatalogStore.mu.RLock()
	defer modelsCatalogStore.mu.RUnlock()
	return modelsCatalogStore.codexRevision
}

// GetCodexClientModelsSnapshot returns a consistent catalog copy and revision.
// The revision changes only when validated catalog content changes.
func GetCodexClientModelsSnapshot() ([]byte, uint64) {
	modelsCatalogStore.mu.RLock()
	defer modelsCatalogStore.mu.RUnlock()
	return bytes.Clone(modelsCatalogStore.codexData), modelsCatalogStore.codexRevision
}

// CodexClientModelSupportsServiceTier reports whether the Codex client catalog
// lists serviceTier in the service_tiers of the model with the given slug.
func CodexClientModelSupportsServiceTier(slug, serviceTier string) bool {
	slug = strings.TrimSpace(slug)
	serviceTier = strings.TrimSpace(serviceTier)
	if slug == "" || serviceTier == "" {
		return false
	}
	modelsCatalogStore.mu.RLock()
	defer modelsCatalogStore.mu.RUnlock()
	for _, model := range ojson.GetBytes(modelsCatalogStore.codexData, "models").Array() {
		if model.Get("slug").String() != slug {
			continue
		}
		for _, tier := range model.Get("service_tiers").Array() {
			if tier.Get("id").String() == serviceTier {
				return true
			}
		}
		return false
	}
	return false
}

// CodexClientModelUsesResponsesLite reports whether slug is marked
// use_responses_lite in the active Codex client model catalog.
func CodexClientModelUsesResponsesLite(slug string) bool {
	modelsCatalogStore.mu.RLock()
	defer modelsCatalogStore.mu.RUnlock()
	return modelsCatalogStore.codex.UsesResponsesLite(slug)
}

// CodexClientModelThinkingLevels returns a copy of the template's supported reasoning levels.
func CodexClientModelThinkingLevels(slug string) []string {
	modelsCatalogStore.mu.RLock()
	defer modelsCatalogStore.mu.RUnlock()
	return modelsCatalogStore.codex.ThinkingLevels(slug)
}

type CodexPersistentTemplate = modelcatalog.CodexPersistentTemplate

// CodexClientPersistentTemplate returns the template from the current catalog.
// The selected route must independently advertise persistent mode.
func CodexClientPersistentTemplate(slug string) (CodexPersistentTemplate, bool) {
	modelsCatalogStore.mu.RLock()
	defer modelsCatalogStore.mu.RUnlock()
	return modelsCatalogStore.codex.PersistentTemplate(slug)
}

// loadCodexClientModelsFromBytes reports whether registered Codex models need refreshing.
func loadCodexClientModelsFromBytes(data []byte, source string) (bool, error) {
	client, err := modelcatalog.ParseCodexClientModels(data)
	if err != nil {
		return false, fmt.Errorf("%s: %w", source, err)
	}

	store := modelsCatalogStore
	store.mu.Lock()
	defer store.mu.Unlock()
	if bytes.Equal(store.codexData, data) {
		return false, nil
	}
	store.codexData = bytes.Clone(data)
	store.codex = client
	store.codexRevision++
	if store.data == nil {
		return false, nil
	}
	next := *store.data
	if !next.ApplyCodexEffortUpdates(client) {
		return false, nil
	}
	store.data = &next
	return true, nil
}

// ValidateCodexClientModelsJSON checks a candidate before the fetcher selects its source.
func ValidateCodexClientModelsJSON(data []byte) error {
	_, err := modelcatalog.ParseCodexClientModels(data)
	return err
}
