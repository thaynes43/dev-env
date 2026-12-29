package sessionpublish

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func TestPublisherNeedsBothFlags(t *testing.T) {
	for _, args := range [][2]string{{"", ""}, {"token-file", ""}, {"", testRepo}} {
		publisher, err := New(args[0], args[1], "")
		if err != nil || publisher != nil {
			t.Fatalf("publish must stay off with an incomplete configuration: %v", err)
		}
	}
	if publisher, err := New("token-file", "example/*", ""); err == nil || publisher != nil {
		t.Fatal("publish accepted a repository wildcard")
	}
}

func TestPublishRejectsProtectedAndCollidingPaths(t *testing.T) {
	for _, paths := range [][]string{
		{"/absolute"}, {"a/../b"}, {"a//b"}, {"a/./b"}, {"a\\b"},
		{"a/.GiT/config"}, {"a/．ＧＩＴ/config"}, {"a/.gıt/config"}, {"a/.git./config"}, {"a/.g\u200cit/config"},
		{"x/.Github/workflows/demo.yml"}, {"x/.CLAUDE/config"}, {"x/.ＣＯＤＥＸ/config"}, {"x/.agents/SKILLS/a"},
		{"x/Claude.MD"}, {"x/CLAUDE.local.md"}, {"x/AGENTS.md"}, {"x/AGENTS.override.md"},
		{"x/.mCp.JsOn"}, {"x/.GitModules"}, {"internal/agentd/Render.go"}, {"x/REPO_RULES.md"},
		{"A/file", "a/other"}, {"café/a", "cafe\u0301/b"}, {"Straße", "STRASSE"},
		{"x", "x"}, {"x", "x/y"}, {"a/guide", "a/guide. "}, {"x/GITHUB~1/file"},
		{strings.Repeat("x", apiv1.MaxPublishPath+1)},
	} {
		var files []apiv1.PublishFile
		for _, path := range paths {
			files = append(files, content(path, modeFile, "fixture"))
		}
		if err := Validate(intent(testMain, "Example", files...)); err == nil {
			t.Errorf("accepted unsafe paths %q", paths)
		}
	}
	if err := Validate(intent(testMain, "Example", content("Notes/café.txt", modeFile, "ok"), content("Notes/empty", modeFile, ""))); err != nil {
		t.Fatal(err)
	}
}

func TestPublishSizeModesAndTokenShapes(t *testing.T) {
	for _, fixture := range []struct{ kind, text string }{
		{"GitHub token", "ghs_" + strings.Repeat("fixture", 4)},
		{"OpenAI token", "sk-proj-" + strings.Repeat("fixture", 4)},
		{"Anthropic token", "sk-ant-oat-" + strings.Repeat("fixture", 4)},
		{"OpenProject token", "op_" + strings.Repeat("fixture", 4)},
		{"JWT", "eyJheader.eyJpayload." + strings.Repeat("fixture", 4)},
		{"private key", "-----BEGIN OPENSSH PRIVATE KEY-----"},
		{"bearer token", "Authorization: bearer " + strings.Repeat("fixture", 4)},
	} {
		for _, where := range []string{"title", "body", "blob"} {
			t.Run(fixture.kind+"/"+where, func(t *testing.T) {
				req := intent(testMain, "Example", content("normal.txt", modeFile, "fixture"))
				switch where {
				case "title":
					req.Title = fixture.text
				case "body":
					req.Body = fixture.text
				case "blob":
					req.Files[0] = content("normal.txt", modeFile, fixture.text)
				}
				req.Key = IntentKey(req)
				if err := Validate(req); err == nil || !strings.Contains(err.Error(), fixture.kind) || strings.Contains(err.Error(), fixture.text) {
					t.Fatal("publish did not report the token kind alone")
				}
			})
		}
	}
	tooMany := make([]apiv1.PublishFile, apiv1.MaxPublishFiles+1)
	huge := strings.Repeat("x", apiv1.MaxPublishData+1)
	for _, req := range []apiv1.PublishRequest{
		intent(testMain, "Example", tooMany...),
		intent(testMain, "Example", content("big.txt", modeFile, huge)),
		intent(testMain, "Example", content("dependency", modeModule, "stub")),
		intent(testMain, "Example", apiv1.PublishFile{Path: "missing", Mode: modeFile}),
		intent(testMain, "Example", apiv1.PublishFile{Path: "delete", Delete: true, Mode: modeFile}),
	} {
		if Validate(req) == nil {
			t.Error("accepted invalid upload")
		}
	}
	req := intent(testMain, "Example", content("normal.txt", modeFile, "fixture"))
	req.Body += " changed"
	if Validate(req) == nil {
		t.Error("accepted a changed request with the former key")
	}
}

func TestPublishResolvesSymlinksAndBasePaths(t *testing.T) {
	for _, fixture := range []struct {
		name, target string
		change       apiv1.PublishFile
		allow        bool
	}{
		{"ordinary target", "", content("link", modeLink, "old.txt"), true},
		{"ordinary parent traversal", "", content("dir/link", modeLink, "../old.txt"), true},
		{"protected target", "", content("link", modeLink, ".github"), false},
		{"absolute target", "", content("link", modeLink, "/outside"), false},
		{"outside target", "", content("dir/link", modeLink, "../../outside"), false},
		{"unknown target", "", content("link", modeLink, "unknown"), false},
		{"cycle", "", content("link", modeLink, "link"), false},
		{"existing benign link", "old.txt", content("link", modeLink, "existing"), true},
		{"existing protected alias", ".github", content("link", modeLink, "existing"), false},
		{"path through base link", ".github", content("existing/new.yml", modeFile, "payload"), false},
		{"directory case collision", "", content(".GITHUB/new.yml", modeFile, "payload"), false},
		{"base file case collision", "", content("Old.txt", modeFile, "payload"), false},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			f, publisher := newFakeGitHub(t)
			if fixture.target != "" {
				f.mu.Lock()
				f.blobs[testMoved] = []byte(fixture.target)
				f.trees[testMainTree] = append(f.trees[testMainTree], treeEntry{Path: "existing", Mode: modeLink, Type: "blob", SHA: testMoved})
				f.mu.Unlock()
			}
			_, err := publisher.Publish(t.Context(), testRepo, testSession, "session-uid", intent(testMain, "Symlink example", fixture.change), allow)
			writes := f.mutations()
			if fixture.allow {
				if err != nil || !slices.Contains(writes, "POST /git/refs") {
					t.Fatalf("safe change failed: %v", err)
				}
			} else if !errors.Is(err, ErrInput) || len(writes) != 0 {
				t.Fatalf("unsafe change = %v; writes = %v", err, writes)
			}
		})
	}
}

func TestPublishRefusesSymlinkAtProtectedBasePath(t *testing.T) {
	f, publisher := newFakeGitHub(t)
	f.mu.Lock()
	f.blobs[testMoved] = []byte("old.txt")
	f.trees[testMainTree] = append(f.trees[testMainTree], treeEntry{Path: "AGENTS.md", Mode: modeLink, Type: "blob", SHA: testMoved})
	f.mu.Unlock()
	_, err := publisher.Publish(t.Context(), testRepo, testSession, "session-uid", intent(testMain, "Update", content("old.txt", modeFile, "new content")), allow)
	if !errors.Is(err, ErrInput) || len(f.mutations()) != 0 {
		t.Fatalf("protected link target change: %v, %v", err, f.mutations())
	}
}
