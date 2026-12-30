package agentd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

func fakeConfinedClaim(t *testing.T, s *Settings) {
	t.Helper()
	s.ConfinedRescueDir = t.TempDir()
	old := confinedMountCheck
	confinedMountCheck = func(mount, _ string) error {
		_, err := os.Stat(mount)
		return err
	}
	t.Cleanup(func() { confinedMountCheck = old })
}

func reserveTestConfined(t *testing.T, s Settings, n int) (name, dir string) {
	t.Helper()
	name = fmt.Sprintf("duet-%032x", n)
	result, err := ReserveRescueDirectory(s, name)
	if err != nil || !result.Created {
		t.Fatalf("reserve %s: %+v, %v", name, result, err)
	}
	return name, filepath.Join(s.ConfinedRescueDir, protocol.RescueRoot, name)
}

func confinedPrunePass(t *testing.T, s Settings, now time.Time, keep []string, candidates []protocol.ConfinedPruneCandidate, dry bool) protocol.ConfinedPruneReport {
	t.Helper()
	rep, err := PruneConfined(t.Context(), s, protocol.ConfinedPruneRequest{
		PruneRequest: protocol.PruneRequest{OlderThan: "24h", DryRun: dry, Keep: keep},
		Candidates:   candidates,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func requireAbsent(t *testing.T, file string) {
	t.Helper()
	if _, err := os.Lstat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s to be gone, got %v", file, err)
	}
}

func requirePresent(t *testing.T, file string) {
	t.Helper()
	if _, err := os.Lstat(file); err != nil {
		t.Fatalf("expected %s to remain: %v", file, err)
	}
}

func TestConfinedPruneUsesShelfTimeAndContinuesHostileTrees(t *testing.T) {
	s := shelfDir(t)
	fakeConfinedClaim(t, &s)
	name, dir := reserveTestConfined(t, s, 1)
	live, liveDir := reserveTestConfined(t, s, 2)
	back, backDir := reserveTestConfined(t, s, 3)
	gone, goneDir := reserveTestConfined(t, s, 4)
	ordinary := filepath.Join(s.SharedDir, protocol.RescueRoot, name, "ordinary")
	writeFile(t, ordinary, "outside")
	deep := filepath.Join(dir, strings.Repeat("nested/", confinedWalkDepth+5), "data")
	writeFile(t, deep, "deep")
	for n := range confinedTreeWork + 10 {
		writeFile(t, filepath.Join(dir, fmt.Sprintf("invalid name %d", n)), "fixture")
	}
	if err := os.Symlink(ordinary, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(ordinary, filepath.Join(dir, "hard link")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(dir, "pipe"), 0o000); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(dir, "locked")
	writeFile(t, filepath.Join(locked, "more data"), "fixture")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	// Permit test cleanup if the prune did not get as far as this directory.
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0o700)
		_ = os.Chmod(locked, 0o700)
	})
	age(t, dir, shelfNow.Add(100*24*time.Hour))
	age(t, backDir, shelfNow.Add(-100*24*time.Hour))
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}

	keep := []string{live}
	first := confinedPrunePass(t, s, shelfNow, keep, nil, true)
	if len(first.Candidates) != 0 || len(first.Removed) != 0 {
		t.Fatalf("dry run recorded a new absence: %+v", first)
	}
	requireAbsent(t, filepath.Join(s.SharedDir, confinedPruneState))
	first = confinedPrunePass(t, s, shelfNow, keep, nil, false)
	if len(first.Candidates) != 0 || len(first.Errors) != 0 {
		t.Fatalf("aged data before the shelf recorded its absence: %+v", first)
	}
	for _, session := range []string{name, back, gone} {
		requirePresent(t, filepath.Join(s.SharedDir, confinedPruneState, session))
	}
	requireAbsent(t, filepath.Join(s.SharedDir, confinedPruneState, live))
	if err := os.Remove(goneDir); err != nil {
		t.Fatal(err)
	}
	second := confinedPrunePass(t, s, shelfNow.Add(23*time.Hour), keep, nil, false)
	if len(second.Candidates) != 0 || len(second.Errors) != 0 {
		t.Fatalf("age started before the shelf's record: %+v", second)
	}
	requireAbsent(t, filepath.Join(s.SharedDir, confinedPruneState, gone))

	now := shelfNow.Add(24 * time.Hour)
	dry := confinedPrunePass(t, s, now, keep, nil, true)
	report := confinedPrunePass(t, s, now, append(keep, back), dry.Candidates, true)
	if len(report.Removed) != 1 || report.Removed[0].Session != name {
		t.Fatalf("dry run did not describe exactly the absent old tree: %+v", report)
	}
	requirePresent(t, dir)
	requirePresent(t, filepath.Join(s.SharedDir, confinedPruneState, back))

	// This is the fresh list after the record: the restored Session is kept
	// and stops ageing, even though it was absent on the observation pass.
	keep = append(keep, back)
	report = confinedPrunePass(t, s, now, keep, dry.Candidates, false)
	if len(report.Removed) != 0 || len(report.Errors) != 0 {
		t.Fatalf("first destructive pass exceeded its work budget: %+v", report)
	}
	requireAbsent(t, filepath.Join(s.SharedDir, confinedPruneState, back))
	for i := range 8 {
		check := confinedPrunePass(t, s, now.Add(time.Duration(i)*time.Hour), keep, nil, false)
		if len(check.Candidates) == 0 {
			continue
		}
		report = confinedPrunePass(t, s, now.Add(time.Duration(i)*time.Hour), keep, check.Candidates, false)
		if len(report.Errors) != 0 {
			t.Fatalf("prune failed: %+v", report)
		}
		if len(report.Removed) == 1 {
			break
		}
	}
	requireAbsent(t, dir)
	requireAbsent(t, filepath.Join(s.SharedDir, confinedPruneState, name))
	requirePresent(t, liveDir)
	requirePresent(t, backDir)
	if got, err := os.ReadFile(ordinary); err != nil || string(got) != "outside" {
		t.Fatalf("prune touched the ordinary claim: %q %v", got, err)
	}
}

func TestConfinedPruneNeverFollowsSwappedLink(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(outside, "keep"), "outside")
	inside := filepath.Join(root, "switch")
	writeFile(t, filepath.Join(inside, "file"), "inside")
	dir, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	fd := int(dir.Fd())
	swapped := false
	w := confinedTree{ctx: t.Context(), root: fd, left: 10, open: func(parent int, name string) (int, error) {
		if name == "switch" && !swapped {
			swapped = true
			if err := os.Rename(inside, filepath.Join(root, "moved")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, inside); err != nil {
				t.Fatal(err)
			}
		}
		return openPruneDir(parent, name)
	}}
	if done, err := w.empty(fd, 0); !swapped || done || err != nil {
		t.Fatalf("expected a deferred swap, got swapped=%t done=%t err=%v", swapped, done, err)
	}
	w.left = 10
	if done, err := w.empty(fd, 0); !done || err != nil {
		t.Fatalf("did not finish the tree on retry: done=%t err=%v", done, err)
	}
	requireAbsent(t, inside)
	requireAbsent(t, filepath.Join(root, "moved"))
	requirePresent(t, filepath.Join(outside, "keep"))
}

func TestOrdinaryShelfAndRescueIgnoreUnavailableConfinedClaim(t *testing.T) {
	for _, mode := range []string{"full", "unreadable", "absent"} {
		t.Run(mode, func(t *testing.T) {
			rig := newRescueRig(t)
			s := rig.s
			fakeConfinedClaim(t, &s)
			const missing = "duet-0123456789abcdef0123456789abcdef"
			switch mode {
			case "full":
				name, dir := reserveTestConfined(t, s, 1)
				old := writeConfinedRescueFile
				writeConfinedRescueFile = func(path, dst string, reader io.Reader, limit int64) (string, int64, error) {
					if path == s.ConfinedRescueDir {
						return "", 0, syscall.ENOSPC
					}
					return old(path, dst, reader, limit)
				}
				t.Cleanup(func() { writeConfinedRescueFile = old })

				// The confined pod sees its own subPath through its existing
				// settings. This test substitutes the fixture mount at that path.
				pod := confinedRescueFixtureSettings(t, s)
				runner := &confinedGitFixtureRunner{Runner: rig.r, t: t}
				pod.SharedDir = s.ConfinedRescueDir
				writeFile(t, filepath.Join(rig.ws.Worktree, "notes.txt"), "uncommitted fixture")
				report, err := Rescue(t.Context(), runner, pod, name, rescueNow, RescueOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if report.OK || report.Bundle == nil || !strings.Contains(report.Bundle.Error, "no space left") ||
					report.Repos[0].Bundle == nil || !strings.Contains(report.Repos[0].Bundle.Error, "no space left") {
					t.Fatalf("confined rescue did not report its full claim: rescue %+v, bundle %+v", report.Bundle, report.Repos[0].Bundle)
				}
				requirePresent(t, dir)
			case "unreadable":
				confinedMountCheck = func(string, string) error { return os.ErrPermission }
			case "absent":
				s.ConfinedRescueDir = ""
			}
			if mode != "full" {
				res, err := ReserveRescueDirectory(s, missing)
				if res.Created || !errors.Is(err, errConfinedRescueNotMounted) {
					t.Fatalf("reservation should refuse: %+v %v", res, err)
				}
			}
			requireAbsent(t, filepath.Join(s.SharedDir, protocol.RescueRoot, missing))
			writeFile(t, filepath.Join(rig.ws.Worktree, "more.txt"), "ordinary rescue fixture")
			rep := rig.rescue(t)
			if !rep.OK || rep.Bundle == nil || rep.Bundle.Manifest == "" {
				t.Fatalf("ordinary rescue failed: %+v", rep)
			}
			const ordinary = "demo-1006-170000"
			if list, err := ListRescues(s, ""); err != nil || len(list.Rescues) != 1 || list.Rescues[0].Session != ordinary {
				t.Fatalf("ordinary list failed: %+v %v", list, err)
			}
			id := ordinary + "/20261006-1730"
			if hold, err := HoldRescue(s, id, shelfNow); err != nil || !hold.Found {
				t.Fatalf("ordinary hold failed: %+v %v", hold, err)
			}
			if prune, err := Prune(s, protocol.PruneRequest{OlderThan: "24h"}, shelfNow.Add(25*time.Hour)); err != nil || len(prune.Removed) != 1 {
				t.Fatalf("ordinary prune failed: %+v %v", prune, err)
			}
		})
	}
}

func TestConfinedPruneRejectsAnotherMount(t *testing.T) {
	// A live Linux mount, requiring no fixture mount or elevated access.
	parent, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(parent) }()
	if fd, err := openPruneDir(parent, "proc"); !errors.Is(err, unix.EXDEV) {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
		t.Fatalf("claimed the proc mount: %v", err)
	}
}

func TestConfinedPruneKeepsWorkingAfterBadDirectory(t *testing.T) {
	s := shelfDir(t)
	fakeConfinedClaim(t, &s)
	_, badDir := reserveTestConfined(t, s, 1)
	good, goodDir := reserveTestConfined(t, s, 2)
	confinedPrunePass(t, s, shelfNow, nil, nil, false)
	// Replace one reserved directory after the shelf records its absence.
	// The other directory remains eligible, and the replacement stays put.
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "keep"), "outside")
	if err := os.Remove(badDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, badDir); err != nil {
		t.Fatal(err)
	}
	now := shelfNow.Add(24 * time.Hour)
	checked := confinedPrunePass(t, s, now, nil, nil, false)
	if len(checked.Errors) != 1 || len(checked.Candidates) != 1 || checked.Candidates[0].Session != good {
		t.Fatalf("failed to isolate the bad directory: %+v", checked)
	}
	pruned := confinedPrunePass(t, s, now, nil, checked.Candidates, false)
	if len(pruned.Removed) != 1 {
		t.Fatalf("failed to remove the good directory: %+v", pruned)
	}
	requirePresent(t, badDir)
	requirePresent(t, filepath.Join(outside, "keep"))
	requireAbsent(t, goodDir)
}

func TestConfinedPruneContinuesAcrossDirectoryPages(t *testing.T) {
	s := shelfDir(t)
	fakeConfinedClaim(t, &s)
	const sessions = 90
	var names []string
	var dirs []string
	for i := range sessions {
		name, dir := reserveTestConfined(t, s, i+1)
		names = append(names, name)
		dirs = append(dirs, dir)
	}
	for range 8 {
		if rep := confinedPrunePass(t, s, shelfNow, nil, nil, false); len(rep.Errors) != 0 {
			t.Fatalf("recording absences: %+v", rep)
		}
	}
	for i, name := range names {
		requirePresent(t, filepath.Join(s.SharedDir, confinedPruneState, name))
		if err := os.Remove(dirs[i]); err != nil {
			t.Fatal(err)
		}
	}
	for range 8 {
		if rep := confinedPrunePass(t, s, shelfNow, nil, nil, false); len(rep.Errors) != 0 {
			t.Fatalf("dropping absent directories: %+v", rep)
		}
	}
	for _, name := range names {
		requireAbsent(t, filepath.Join(s.SharedDir, confinedPruneState, name))
	}
}
