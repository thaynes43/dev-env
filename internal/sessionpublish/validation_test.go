package sessionpublish

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func TestPublisherNeedsBothFlags(t *testing.T) {
	for _, args := range [][2]string{{"", ""}, {"token-file", ""}, {"", testRepo}} {
		publisher, err := New(args[0], args[1], "")
		if err != nil || publisher != nil {
			t.Fatalf("publish must stay off with an incomplete configuration: %v", err)
		}
	}
	validConfig := filepath.Join(t.TempDir(), "codex.toml")
	if err := os.WriteFile(validConfig, []byte("project_doc_fallback_filenames = ['CLAUDE.md']"), 0o600); err != nil {
		t.Fatal(err)
	}
	if publisher, err := New("token-file", testRepo, ""); err == nil || publisher != nil {
		t.Fatal("publish did not require the agentd Codex configuration")
	}
	if publisher, err := New("token-file", "example/*", validConfig); err == nil || publisher != nil {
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
			_, err := publisher.Publish(t.Context(), testRepo, testSession, "session-uid", intent(testMain, "Symlink example", fixture.change), allow, allow, allow)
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
	_, err := publisher.Publish(t.Context(), testRepo, testSession, "session-uid", intent(testMain, "Update", content("old.txt", modeFile, "new content")), allow, allow, allow)
	if !errors.Is(err, ErrInput) || len(f.mutations()) != 0 {
		t.Fatalf("protected link target change: %v, %v", err, f.mutations())
	}
}

func TestPublishChecksNamesThroughInheritedAndSubmittedSymlinks(t *testing.T) {
	names := append(protocol.RepositoryInstructionNames(),
		".git", ".github", ".claude", ".codex", ".cursor", ".cursorrules",
		".mcp.json", ".gitmodules", ".gitattributes", ".lfsconfig", ".agents/skills")
	for _, name := range names {
		for _, dir := range []string{"", "nested/"} {
			for _, inherited := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s%s/inherited=%t", dir, name, inherited), func(t *testing.T) {
					f, publisher := newFakeGitHub(t)
					alias, file := dir+name, dir+"notes/regular.txt"
					if name == ".agents/skills" {
						alias, file = dir+".agents", dir+"notes/skills/regular.txt"
					}
					files := []apiv1.PublishFile{content("ordinary.txt", modeFile, "unrelated change")}
					if inherited {
						if alias == ".github" {
							// The workflow parity check itself rejects this form.
							f.trees[testMainTree] = slices.DeleteFunc(f.trees[testMainTree], func(e treeEntry) bool { return e.Path == ".github" })
						}
						addTreeFixture(f, file, modeFile, testBlob)
						addTreeFixture(f, alias, modeLink, testMoved)
						f.blobs[testMoved] = []byte("notes")
					} else {
						files = append(files, content(file, modeFile, "sample"),
							content(alias, modeLink, "notes"))
					}
					req := intent(testMain, "Review fixture", files...)
					if _, err := publisher.Publish(t.Context(), testRepo, testSession, "session-uid", req, allow, allow, allow); err == nil {
						t.Fatalf("publish accepted a protected alias %q", alias)
					}
					if len(f.mutations()) != 0 {
						t.Fatal("protected alias reached a GitHub write")
					}
				})
			}
		}
	}
}

func TestPublishChecksNestedAliasesAndAllowsOtherAgentFiles(t *testing.T) {
	for _, directory := range []string{"skills", "designs"} {
		t.Run(directory, func(t *testing.T) {
			_, publisher := newFakeGitHub(t)
			req := intent(testMain, "Nested aliases",
				content("nested/.agents", modeLink, "first-hop"),
				content("nested/first-hop", modeLink, "notes"),
				content("nested/notes/"+directory, modeLink, "../target"),
				content("nested/target/work.txt", modeFile, "fixture"))
			_, err := publisher.Publish(t.Context(), testRepo, testSession, "session-uid", req, allow, allow, allow)
			if directory == "skills" && !errors.Is(err, ErrInput) || directory == "designs" && err != nil {
				t.Fatalf("nested alias policy for %s: %v", directory, err)
			}
		})
	}
}

func TestPublishProtectsConfiguredCodexInstructionSource(t *testing.T) {
	f, publisher := newFakeGitHub(t)
	// Updating the mounted agentd configuration also updates the publish
	// gate, including a fallback that is only set for one named profile.
	config := "project_doc_fallback_filenames = ['NEW-FALLBACK.md']\n" +
		"[profiles.worker]\nproject_doc_fallback_filenames = ['WORKER-RULES.md']\n"
	if err := os.WriteFile(publisher.codexConfigFile, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"NEW-FALLBACK.md", "WORKER-RULES.md", ".gitattributes", ".lfsconfig"} {
		for _, dir := range []string{"", "sub/"} {
			for _, mode := range []string{modeFile, modeLink} {
				req := intent(testMain, "New fallback", content(dir+name, mode, "old.txt"))
				if _, err := publisher.Publish(t.Context(), testRepo, testSession, "session-uid", req, allow, allow, allow); !errors.Is(err, ErrInput) {
					t.Fatalf("accepted published instruction input %q, mode %s: %v", dir+name, mode, err)
				}
			}
		}
	}
	if len(f.mutations()) != 0 {
		t.Fatal("protected configuration reached a write")
	}
}

func addTreeFixture(f *fakeGitHub, name, mode, sha string) {
	for p := parent(name); p != ""; p = parent(p) {
		if !slices.ContainsFunc(f.trees[testMainTree], func(e treeEntry) bool { return e.Path == p }) {
			f.trees[testMainTree] = append(f.trees[testMainTree], treeEntry{Path: p, Mode: modeTree, Type: "tree", SHA: testBlob})
		}
	}
	f.trees[testMainTree] = append(f.trees[testMainTree], treeEntry{Path: name, Mode: mode, Type: "blob", SHA: sha})
}

func TestPublishChecksInputsAndBaseBeforeAdmission(t *testing.T) {
	f, publisher := newFakeGitHub(t)
	cases := []apiv1.PublishRequest{
		intent(testMain, "Protected path", content("CLAUDE.md", modeFile, "fixture")),
		intent(testMain, "Unusable path", content("old.txt/child", modeFile, "fixture")),
	}
	for _, req := range cases {
		_, err := publisher.Publish(t.Context(), testRepo, testSession, "session-uid", req, allow,
			func(context.Context) error { t.Fatal("admitted an invalid publish"); return nil }, allow)
		if !errors.Is(err, ErrInput) || len(f.mutations()) != 0 {
			t.Fatalf("invalid publish got %v, GitHub writes %v", err, f.mutations())
		}
	}
}

func TestPublishAttemptIsReservedBeforeTheFirstGitHubRead(t *testing.T) {
	f, publisher := newFakeGitHub(t)
	refused := errors.New("fixture attempt limit")
	attempts := 0
	reserve := func(context.Context) error {
		attempts++
		if len(f.calls) != 0 {
			t.Fatalf("GitHub was called before the attempt was reserved: %v", f.calls)
		}
		return refused
	}
	invalid := intent(testMain, "Protected path", content("CLAUDE.md", modeFile, "fixture"))
	if _, err := publisher.Publish(t.Context(), testRepo, testSession, "session-uid", invalid, reserve, allow, allow); !errors.Is(err, ErrInput) || attempts != 0 {
		t.Fatalf("local refusal spent an attempt: attempts=%d, err=%v", attempts, err)
	}
	valid := intent(testMain, "Allowed path", content("new.txt", modeFile, "fixture"))
	if _, err := publisher.Publish(t.Context(), testRepo, testSession, "session-uid", valid, reserve, allow, allow); !errors.Is(err, refused) || attempts != 1 || len(f.calls) != 0 {
		t.Fatalf("attempt refusal did not stop GitHub reads: attempts=%d, calls=%v, err=%v", attempts, f.calls, err)
	}
}

// A bad file refuses each publish, before GitHub is asked anything. It must not stop
// the operator, and a corrected file works without a restart.
func TestBadCodexConfigRefusesPublishOnly(t *testing.T) {
	f, publisher := newFakeGitHub(t)
	config := publisher.codexConfigFile
	allow := func(context.Context) error { return nil }
	req := apiv1.PublishRequest{Base: testMain}
	missing := filepath.Join(t.TempDir(), "absent.toml")
	started, err := New(publisher.tokenFile, testRepo, missing)
	if err != nil || started == nil || started.ConfigError() == nil {
		t.Fatalf("a missing file must leave a publisher that reports it: %v", err)
	}
	started.root = publisher.root
	_, err = started.Publish(context.Background(), testRepo, "duet-test", "uid", req, allow, allow, allow)
	if err == nil || err.Error() != started.ConfigError().Error() {
		t.Fatalf("publish did not refuse the missing file: %v", err)
	}
	if err := os.WriteFile(missing, []byte("project_doc_fallback_filenames = 7"), 0o600); err != nil {
		t.Fatal(err)
	}
	if started.ConfigError() == nil {
		t.Fatal("an invalid file was accepted")
	}
	if len(f.calls) != 0 {
		t.Fatalf("GitHub was called without the instruction names: %v", f.calls)
	}
	good, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(missing, good, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := started.ConfigError(); err != nil {
		t.Fatalf("a corrected file still refuses: %v", err)
	}
}
