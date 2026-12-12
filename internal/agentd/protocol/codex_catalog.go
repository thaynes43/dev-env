package protocol

import (
	"embed"
	"encoding/json"
	"slices"
)

//go:embed codex-catalogs/*.json
var codexCatalogs embed.FS

// CodexCatalog records the exact slugs from a pinned upstream release. It
// describes the bundled CLI catalog, independently of provider availability.
type CodexCatalog struct {
	Version            string   `json:"version"`
	Commit             string   `json:"commit"`
	SHA256             string   `json:"sha256"`
	AgentImageReleases []string `json:"agentImageReleases"`
	Models             []string `json:"models"`
}

func readCodexCatalog(name string) CodexCatalog {
	var catalog CodexCatalog
	data, err := codexCatalogs.ReadFile("codex-catalogs/" + name)
	if err != nil || json.Unmarshal(data, &catalog) != nil {
		return CodexCatalog{}
	}
	return catalog
}

func CodexAgentCatalog() CodexCatalog { return readCodexCatalog("agent.json") }

func CodexLoginHelperCatalog() CodexCatalog { return readCodexCatalog("login-helper.json") }

// CodexCatalogForAgentRelease uses only recorded release-to-pin mappings.
func CodexCatalogForAgentRelease(release string) CodexCatalog {
	files, _ := codexCatalogs.ReadDir("codex-catalogs")
	for _, file := range files {
		catalog := readCodexCatalog(file.Name())
		if slices.Contains(catalog.AgentImageReleases, release) {
			return catalog
		}
	}
	return CodexCatalog{}
}
