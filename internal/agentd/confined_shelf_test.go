package agentd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

func putConfinedRescue(t *testing.T, s Settings, session, stamp string) string {
	t.Helper()
	bundle := []byte("fixture Git bundle contents")
	digest := sha256.Sum256(bundle)
	rel := protocol.RescueDir(session, stamp)
	dir := filepath.Join(s.SharedDir, rel)
	m := protocol.RescueManifest{
		Version: protocol.ManifestVersion, Session: session, Stamp: stamp, Dir: rel, Complete: true,
		CreatedAt: shelfNow.Add(-40 * 24 * time.Hour),
		Repos: []protocol.ManifestRepo{{Path: "/home/dev/repos/demo", Bundle: protocol.RepoBundle{
			File: rel + "/demo.bundle", Size: int64(len(bundle)), SHA256: hex.EncodeToString(digest[:]), Verified: true,
		}}},
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "demo.bundle"), string(bundle))
	writeFile(t, filepath.Join(dir, protocol.ManifestFile), string(raw))
	return dir
}

func TestHoldConfinedRescueShowsIncompleteManifest(t *testing.T) {
	const session, stamp = "duet-00000000000040008000000000000001", "20261012-0102"
	s := shelfDir(t)
	fakeConfinedClaim(t, &s)
	claim := s
	claim.SharedDir = s.ConfinedRescueDir
	dir := putConfinedRescue(t, claim, session, stamp)
	manifest, _, err := readConfinedManifest(claim.SharedDir, session, stamp)
	if err != nil {
		t.Fatal(err)
	}
	manifest.Complete = false
	manifest.Refused = []string{"/home/dev/repos/extra: rescue time expired"}
	manifest.Repos = append(manifest.Repos, protocol.ManifestRepo{Path: "/home/dev/repos/legacy", Bundle: protocol.RepoBundle{Error: "write failed"}})
	if err := writeManifest(filepath.Join(dir, protocol.ManifestFile), manifest); err != nil {
		t.Fatal(err)
	}
	id := protocol.RescueID(session, stamp)
	hold, err := HoldConfinedRescue(s, id)
	if err != nil || !hold.Found || hold.Rescue == nil || !hold.Rescue.Confined || hold.Rescue.Manifest == nil {
		t.Fatalf("hold did not show the incomplete manifest: %+v, %v", hold, err)
	}
	got := hold.Rescue.Manifest
	if got.Complete || len(got.Refused) != 2 || got.Refused[0] != manifest.Refused[0] || !strings.Contains(got.Refused[1], "legacy: write failed") ||
		len(got.Repos) != 1 || got.Repos[0].Bundle.File != manifest.Repos[0].Bundle.File {
		t.Fatalf("hold misreported the saved and missing work: %+v", got)
	}
	if verify, err := VerifyConfinedRescue(t.Context(), s, id); err != nil || verify.OK {
		t.Fatalf("verification accepted a partial rescue: %+v, %v", verify, err)
	}
	if err := os.Remove(filepath.Join(dir, "demo.bundle")); err != nil {
		t.Fatal(err)
	}
	hold, err = HoldConfinedRescue(s, id)
	if err != nil || !hold.Found || hold.Rescue.Manifest.Complete || len(hold.Rescue.Manifest.Repos) != 0 ||
		!strings.Contains(strings.Join(hold.Rescue.Manifest.Refused, " "), "demo: saved bundle is missing") {
		t.Fatalf("hold listed a bundle that no longer exists: %+v, %v", hold, err)
	}
}

func TestConfinedShelfWithUntrustedRescueEntries(t *testing.T) {
	const session = "duet-00000000000040008000000000000001"
	const stamp = "20261012-0102"
	id := protocol.RescueID(session, stamp)
	for _, fixture := range []string{"symlink", "hard link", "pipe", "oversize", "foreign manifest", "many files"} {
		t.Run(fixture, func(t *testing.T) {
			r := newHistoryRig(t)
			r.o.Session, r.o.Rescue = session, id
			shelf := shelfDir(t)
			fakeConfinedClaim(t, &shelf)
			// The pod keeps its normal scratch path; the shelf sees the same
			// fixture contents at its dedicated claim mount.
			shelf.ConfinedRescueDir = r.s.SharedDir
			other := putRescue(t, shelf, "ordinary-session", "20260829-1200", shelfNow.Add(-40*24*time.Hour), true)
			r.s.Getenv = envOf(map[string]string{protocol.ConfinedEnv: "true"})
			dir := putConfinedRescue(t, r.s, session, stamp)
			keep := filepath.Join(other, "demo.bundle")
			original, err := os.ReadFile(keep)
			if err != nil {
				t.Fatal(err)
			}

			content := testContent(t, r.plan(t), "fixture-project", testSessionUID)
			content.Session.Name = session
			payload := putInput(t, r, content)
			baseline := newArchiveRig(t, r)
			baseline.a.SharedDir, baseline.a.ConfinedRescueDir, baseline.a.Confined = shelf.SharedDir, shelf.ConfinedRescueDir, true
			if _, err := baseline.a.Put(bytes.NewReader(payload), "fixture-operator"); err != nil {
				t.Fatalf("archive did not accept the valid confined bundle: %v", err)
			}
			ar := newArchiveRig(t, r)
			ar.a.SharedDir, ar.a.ConfinedRescueDir, ar.a.Confined = shelf.SharedDir, shelf.ConfinedRescueDir, true
			if result, err := VerifyConfinedRescue(t.Context(), shelf, id); err != nil || !result.OK {
				t.Fatalf("shelf verifier could not verify the confined fixture: %+v, %v", result, err)
			}

			bundle := filepath.Join(dir, "demo.bundle")
			manifest := filepath.Join(dir, protocol.ManifestFile)
			replaceBundle := func(makeEntry func() error) {
				t.Helper()
				if err := os.Remove(bundle); err != nil {
					t.Fatal(err)
				}
				if err := makeEntry(); err != nil {
					t.Fatal(err)
				}
			}
			switch fixture {
			case "symlink":
				replaceBundle(func() error { return os.Symlink(keep, bundle) })
			case "hard link":
				replaceBundle(func() error { return os.Link(keep, bundle) })
			case "pipe":
				replaceBundle(func() error { return unix.Mkfifo(bundle, 0o600) })
			case "oversize":
				if err := os.Truncate(manifest, maxConfinedManifestSize+1); err != nil {
					t.Fatal(err)
				}
			case "foreign manifest":
				raw, err := os.ReadFile(filepath.Join(other, protocol.ManifestFile))
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, manifest, string(raw))
			case "many files":
				for n := range protocol.MaxHistoryGitFiles + 1 {
					writeFile(t, filepath.Join(dir, fmt.Sprintf("fixture-%d", n)), "")
				}
			}

			list, err := ListRescues(shelf, "")
			if err != nil || len(list.Rescues) != 1 || list.Rescues[0].Session != "ordinary-session" {
				t.Fatalf("a confined entry affected the general shelf list: %+v, %v", list, err)
			}
			list, err = ListConfinedRescues(shelf, session)
			if err != nil || len(list.Rescues) != 1 {
				t.Fatalf("expected the confined entry: %+v, %v", list, err)
			}
			for _, e := range list.Rescues {
				if e.Session == session && (e.Manifest != nil || e.Error == "") {
					t.Fatalf("list trusted the confined entry: %+v", e)
				}
			}
			if hold, err := HoldConfinedRescue(shelf, id); err == nil || hold.Found {
				t.Fatalf("hold accepted the untrusted rescue: %+v, %v", hold, err)
			}
			if _, err := PlanHistoryExport(r.s, r.o); err == nil {
				t.Fatal("history export accepted the untrusted rescue")
			}

			// Verify and restore use only the manifest's named inputs. Extra
			// files are neither read nor part of their result.
			if fixture != "many files" {
				if verified, err := VerifyConfinedRescue(t.Context(), shelf, id); err != nil || verified.OK {
					t.Fatalf("task cleanup accepted the untrusted rescue: %+v, %v", verified, err)
				}
				runner := &fakeRunner{}
				if _, err := restoreRescue(t.Context(), runner, shelf, protocol.Session{Restore: id, Repo: "demo"}, shelf.Home, ""); err == nil || len(runner.lines()) != 0 {
					t.Fatalf("restore gave an untrusted filesystem entry to git: %v, %v", err, runner.lines())
				}
				if _, err := ar.a.Put(bytes.NewReader(payload), "fixture-operator"); err == nil {
					t.Fatal("archive accepted files changed after the plan")
				}
			}
			if after, err := os.ReadFile(keep); err != nil || !bytes.Equal(original, after) {
				t.Fatalf("a confined operation changed another rescue: %v", err)
			}

			age(t, dir, shelfNow.Add(-40*24*time.Hour))
			report, err := Prune(shelf, protocol.PruneRequest{OlderThan: "720h", Keep: []string{"ordinary-session"}}, shelfNow)
			if err != nil || report.Kept != 1 {
				t.Fatalf("a confined directory interrupted prune: %+v, %v", report, err)
			}
			if after, err := os.ReadFile(keep); err != nil || !bytes.Equal(original, after) {
				t.Fatalf("prune touched the other rescue: %v", err)
			}
			report, err = Prune(shelf, protocol.PruneRequest{OlderThan: "720h"}, shelfNow)
			if err != nil {
				t.Fatal(err)
			}
			for _, removed := range report.Removed {
				if removed.Path == protocol.RescueDir("ordinary-session", "20260829-1200") {
					return
				}
			}
			t.Fatalf("the ordinary rescue was skipped after a bad confined entry: %+v", report)
		})
	}
}
