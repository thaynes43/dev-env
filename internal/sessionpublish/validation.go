package sessionpublish

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const (
	modeFile   = "100644"
	modeExec   = "100755"
	modeLink   = "120000"
	modeTree   = "040000"
	modeModule = "160000"
)

var (
	intentID    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	commitID    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	repoName    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9_.-]{1,100}$`)
	shortName   = regexp.MustCompile(`~[0-9]+(?:\.|$)`)
	deviceName  = regexp.MustCompile(`^(?:con|prn|aux|nul|com[1-9]|lpt[1-9])(?:\.|$)`)
	sessionName = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
)

func ValidHead(sha string) bool { return commitID.MatchString(sha) }

// Repositories parses the operator's owner/name allowlist. There is no wildcard.
func Repositories(raw string) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	if len(raw) > 64<<10 {
		return nil, errors.New("the publish repository list is too long")
	}
	var repos []string
	for name := range strings.SplitSeq(raw, ",") {
		name = strings.ToLower(strings.TrimSpace(name))
		if !validRepository(name) || slices.Contains(repos, name) || len(repos) >= 500 {
			return nil, errors.New("publish repositories must be a list of distinct GitHub owner/repository names")
		}
		repos = append(repos, name)
	}
	return repos, nil
}

func validRepository(name string) bool {
	_, repo, _ := strings.Cut(name, "/")
	return repoName.MatchString(name) && repo != "." && repo != ".."
}

// IntentKey is stable across replicas and CLI restarts. It also binds the key
// to its content, so a caller cannot reuse it with a changed request.
func IntentKey(req apiv1.PublishRequest) string {
	req.Key = ""
	req.Files = slices.Clone(req.Files)
	slices.SortFunc(req.Files, func(a, b apiv1.PublishFile) int { return strings.Compare(a.Path, b.Path) })
	data, _ := json.Marshal(req)
	return digest(data)
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func Validate(req apiv1.PublishRequest) error {
	return validate(req, nil)
}

func validate(req apiv1.PublishRequest, fallbackNames map[string]bool) error {
	if !ValidHead(req.Base) {
		return errors.New("publish needs a full base commit ID")
	}
	if len(req.Files) == 0 || len(req.Files) > apiv1.MaxPublishFiles {
		return fmt.Errorf("publish needs 1 to %d file changes", apiv1.MaxPublishFiles)
	}
	if !validText(req.Title, apiv1.MaxPublishTitle, false) || strings.TrimSpace(req.Title) == "" ||
		!validText(req.Body, apiv1.MaxPublishBody, true) {
		return errors.New("publish needs a title and bounded, valid title and body text")
	}
	for _, message := range []string{req.Title, req.Body} {
		if err := checkTokens([]byte(message)); err != nil {
			return err
		}
	}
	names := make(pathNames)
	size := 0
	for i, file := range req.Files {
		if err := names.add(file.Path, false); err != nil {
			return fmt.Errorf("publish file %d: %w", i+1, err)
		}
		if forbiddenPath(fold(file.Path), fallbackNames) {
			return fmt.Errorf("publish file %d has a protected path", i+1)
		}
		if err := checkTokens([]byte(file.Path)); err != nil {
			return err
		}
		if file.Delete {
			if file.Mode != "" || file.Content != nil {
				return errors.New("a deletion cannot include a mode or content")
			}
			continue
		}
		if file.Content == nil || (file.Mode != modeFile && file.Mode != modeExec && file.Mode != modeLink) {
			return errors.New("a publish file needs content and a regular, executable or symlink mode")
		}
		size += len(*file.Content)
		if size > apiv1.MaxPublishData {
			return errors.New("publish file content exceeds the total size limit")
		}
		if file.Mode == modeLink && (len(*file.Content) == 0 || len(*file.Content) > apiv1.MaxPublishPath) {
			return errors.New("publish symlink target is empty or too long")
		}
		if err := checkTokens(*file.Content); err != nil {
			return err
		}
	}
	if req.Key != IntentKey(req) {
		return errors.New("publish key does not match the submitted intent")
	}
	return nil
}

func validText(s string, limit int, multiline bool) bool {
	return len(s) <= limit && utf8.ValidString(s) && strings.IndexFunc(s, func(r rune) bool {
		return unicode.IsControl(r) && (!multiline || (r != '\n' && r != '\r' && r != '\t'))
	}) < 0
}

func fold(s string) string {
	// Include the invariant Windows/Git casing of dotless i.
	normalized := norm.NFKC.String(s)
	normalized = strings.ReplaceAll(normalized, "ı", "i")
	return norm.NFKC.String(cases.Fold().String(normalized))
}

func safeComponent(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.HasSuffix(s, ".") && !strings.HasSuffix(s, " ") &&
		!strings.ContainsAny(s, `\/:*?"<>|`) &&
		strings.IndexFunc(s, func(r rune) bool {
			return r == utf8.RuneError || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) ||
				unicode.Is(unicode.Variation_Selector, r) || unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r)
		}) < 0
}

func validPath(path string) bool {
	if !utf8.ValidString(path) || len(path) > apiv1.MaxPublishPath {
		return false
	}
	for part := range strings.SplitSeq(path, "/") {
		canonical := fold(part)
		if len(part) > 255 || !safeComponent(part) || !safeComponent(canonical) ||
			shortName.MatchString(canonical) || deviceName.MatchString(canonical) {
			return false
		}
	}
	return true
}

// pathNames includes implicit directories so it detects collisions at every
// prefix, even when the two submitted leaves have different names.
type pathNames map[string]pathName

type pathName struct {
	actual string
	dir    bool
}

func (names pathNames) add(path string, dir bool) error {
	if !validPath(path) {
		return errors.New("path cannot be represented safely")
	}
	for i := 0; ; {
		next := strings.IndexByte(path[i:], '/')
		end := len(path)
		if next >= 0 {
			end = i + next
		}
		actual := path[:end]
		key := fold(actual)
		entry := pathName{actual: actual, dir: dir || end < len(path)}
		if old, found := names[key]; found && (old != entry || !entry.dir) {
			return errors.New("path duplicates or collides with another path")
		}
		names[key] = entry
		if end == len(path) {
			return nil
		}
		i = end + 1
	}
}

var defaultInstructionNames = func() map[string]bool {
	names := make(map[string]bool)
	for _, name := range protocol.RepositoryInstructionNames() {
		names[fold(name)] = true
	}
	return names
}()

func forbiddenPath(canonical string, fallbackNames map[string]bool) bool {
	previous := ""
	for part := range strings.SplitSeq(canonical, "/") {
		if defaultInstructionNames[part] || fallbackNames[part] {
			return true
		}
		switch part {
		case ".git", ".github", ".claude", ".codex", ".cursor", ".cursorrules",
			".mcp.json", ".gitmodules", ".gitattributes", ".lfsconfig":
			return true
		case "skills":
			if previous == ".agents" {
				return true
			}
		}
		previous = part
	}
	for _, prefix := range instructionGenerators {
		if canonical == prefix || strings.HasPrefix(canonical, prefix+"/") {
			return true
		}
	}
	return false
}

// These are the dev-env sources that turn repo/project data into agent
// instruction files, launch instructions, or the list of instruction sources.
var instructionGenerators = []string{
	"internal/commonrules", "internal/agentd/common_rules.go", "internal/agentd/render.go",
	"internal/agentd/projects.go", "internal/agentd/private_project_roots.go",
	"internal/agentd/codex_host_config.go", "internal/agentd/codex_host_private.go",
	"internal/agentd/cursor_launch.go", "internal/agentd/launch.go", "internal/agentd/managed_codex.go",
}

var tokenShapes = []struct {
	kind    string
	pattern *regexp.Regexp
}{
	{"GitHub token", regexp.MustCompile(`(?:gh[pousr]_|github_pat_)[A-Za-z0-9_]{16,}`)},
	{"Anthropic token", regexp.MustCompile(`(?:sk-ant-|sk-ant-oat)[A-Za-z0-9_-]{12,}`)},
	{"OpenAI token", regexp.MustCompile(`sk-(?:proj-|svcacct-|admin-)?[A-Za-z0-9_-]{16,}`)},
	{"OpenProject token", regexp.MustCompile(`(?:op_[A-Za-z0-9_-]{16,}|(?i:(?:openproject[^\r\n]{0,40}(?:token|key)|apikey)[\x22' :=]{1,12})[a-fA-F0-9]{40,}|(?i:basic[ \t]+)YXBpa2V5O[A-Za-z0-9+/]{20,}={0,2})`)},
	{"JWT", regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]{12,}`)},
	{"private key", regexp.MustCompile(`-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY-----`)},
	{"bearer token", regexp.MustCompile(`(?i:\bbearer[ \t]+)[A-Za-z0-9._~+/-]{16,}={0,2}`)},
}

func checkTokens(data []byte) error {
	for _, shape := range tokenShapes {
		if shape.pattern.Match(data) {
			return fmt.Errorf("publish contains a %s shape", shape.kind)
		}
	}
	return nil
}

var atEntity = regexp.MustCompile(`(?i)&(?:commat|#0*64|#x0*40);`)

func defuse(text string) string {
	return atEntity.ReplaceAllString(strings.ReplaceAll(text, "@", "＠"), "＠")
}
