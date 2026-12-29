package protocol

import (
	"embed"
	"encoding/json"
	"slices"
	"strings"
)

//go:embed codex-catalogs/*.json
var codexCatalogs embed.FS

// CodexCatalog records the exact slugs from a pinned upstream release. It
// describes the bundled CLI catalog, independently of provider availability.
type CodexCatalog struct {
	Version           string   `json:"version"`
	Commit            string   `json:"commit"`
	SHA256            string   `json:"sha256"`
	AgentImageDigests []string `json:"agentImageDigests,omitempty"`
	Models            []string `json:"models"`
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

// CodexCatalogForAgentDigest uses only recorded immutable image evidence.
func CodexCatalogForAgentDigest(digest string) CodexCatalog {
	files, _ := codexCatalogs.ReadDir("codex-catalogs")
	for _, file := range files {
		name := file.Name()
		if name != "agent.json" && !strings.HasPrefix(name, "agent-") {
			continue
		}
		catalog := readCodexCatalog(name)
		if slices.Contains(catalog.AgentImageDigests, digest) {
			return catalog
		}
	}
	return CodexCatalog{}
}
