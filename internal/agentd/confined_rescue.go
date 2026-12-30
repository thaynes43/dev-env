package agentd

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"golang.org/x/sys/unix"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

// A new hold, or a new exec after an earlier exec ended, uses a fresh stamp.
func confinedRescueStamp(now time.Time, podUID string) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s/%d", podUID, now.UnixNano()))
	return fmt.Sprintf("%s-%d", now.UTC().Format("20060102-1504"), binary.BigEndian.Uint64(sum[:]))
}

// The operator gives exec two minutes. Leave time for exec startup and its
// reply, and reserve time inside this limit to write the final manifest.
const (
	confinedRescueBudget = 105 * time.Second
	confinedRescueFinish = 10 * time.Second
)

func rescueConfinedHome(ctx context.Context, r Runner, s Settings, rep *protocol.RescueReport, now time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, confinedRescueBudget)
	defer cancel()
	deadline, _ := ctx.Deadline()
	reserve := min(confinedRescueFinish, time.Until(deadline)/5)
	workDeadline := deadline.Add(-reserve)
	workCtx, stopWork := context.WithDeadline(ctx, workDeadline)
	defer stopWork()

	candidates, err := cloneCandidates(s.ReposDir())
	if err != nil {
		return err
	}
	g, err := newConfinedRescueGit(r, s)
	if err != nil {
		return err
	}
	defer g.close()
	g.s.StateDir, s.StateDir = g.root, g.root

	var sess protocol.Session
	if s.Getenv != nil {
		sess, _ = LoadSession(s.Getenv)
	}
	primary := s.ClonePath(sess.Repo)
	if sess.Repo == "" && len(candidates) == 1 {
		primary = candidates[0]
	}
	var repos []string
	primaryExists := slices.Contains(candidates, primary) && isCloneDir(primary)
	extras := slices.DeleteFunc(candidates, func(repo string) bool { return repo == primary })
	bundles := confinedBundles{s: s, report: rep}
	if primaryExists {
		repos = append(repos, primary)
		rr := g.rescueRepo(workCtx, s, primary, true, sess, rep.Stamp)
		if len(extras) == 0 {
			checkConfinedHome(workCtx, g, s, repos, rep)
		}
		// With extras pending, save the primary even if all its refs were
		// pushed. An extra may still time out or be refused.
		if rr.Error == "" && len(rr.UnpushedRefs) == 0 && (len(extras) > 0 || !rep.OK || !rr.Fetched ||
			slices.ContainsFunc(rr.Worktrees, func(w protocol.WorktreeRescue) bool { return w.Refused != "" })) {
			rr.UnpushedRefs, err = rescueRefs(workCtx, g, s, primary, true)
			rr.FullBundle = true
			if err != nil || len(rr.UnpushedRefs) == 0 {
				rr.Error = "the session clone has no verified refs for a full bundle"
			}
		}
		bundles.save(workCtx, g, &rr)
		appendConfinedRescueRepo(rep, rr)
	} else if sess.Repo != "" {
		appendConfinedRescueRepo(rep, protocol.RepoRescue{Path: primary, Error: "the session clone could not be found"})
	}

	extras = slices.DeleteFunc(extras, func(repo string) bool { return !isCloneDir(repo) })
	repos = append(repos, extras...)
	primarySaved := len(rep.Repos) > 0 && rep.Repos[0].Bundle != nil && rep.Repos[0].Bundle.Verified
	for i, repo := range extras {
		rr := protocol.RepoRescue{Path: repo}
		switch {
		case i >= confinedExtraClones:
			rr.Error = "confined rescue allows four extra clones"
		case !primarySaved:
			rr.Error = "the session clone could not be bundled first"
		default:
			remaining := min(len(extras), confinedExtraClones) - i
			share := time.Until(workDeadline) / time.Duration(remaining)
			extraCtx, cancelExtra := context.WithTimeout(workCtx, share)
			if extraCtx.Err() == nil {
				rr = g.rescueRepo(extraCtx, s, repo, false, sess, rep.Stamp)
				bundles.save(extraCtx, g, &rr)
			}
			if errors.Is(extraCtx.Err(), context.DeadlineExceeded) {
				rr.Error = "extra clone exceeded its share of the rescue time"
			}
			cancelExtra()
		}
		appendConfinedRescueRepo(rep, rr)
	}
	if rep.StrictHome == nil {
		checkCtx, cancelCheck := context.WithDeadline(ctx, deadline.Add(-reserve/2))
		checkConfinedHome(checkCtx, g, s, repos, rep)
		cancelCheck()
	}
	if len(repos) == 0 {
		rep.NoClone = noCloneProof(s)
	}
	bundles.finish(ctx, now)
	return nil
}

func (g *confinedRescueGit) rescueRepo(ctx context.Context, s Settings, repo string, primary bool, sess protocol.Session, stamp string) protocol.RepoRescue {
	g.prepareRepo(ctx, repo, primary, sess, stamp)
	plan := g.repos[repo]
	if plan.err != nil {
		return protocol.RepoRescue{Path: repo, Error: plan.err.Error()}
	}
	rr := rescueRepoWithPolicy(ctx, g, s, repo, stamp, plan.offline)
	rr.Worktrees = append(rr.Worktrees, plan.refused...)
	return rr
}

func appendConfinedRescueRepo(rep *protocol.RescueReport, rr protocol.RepoRescue) {
	if !rr.Fetched && (!rr.FullBundle || rr.FetchError != "") {
		rep.OK = false
	}
	appendRescueRepo(rep, rr)
}

func checkConfinedHome(ctx context.Context, r Runner, s Settings, repos []string, rep *protocol.RescueReport) {
	rep.StrictHome = strictHome(ctx, r, s, repos)
	if rep.StrictHome.Refused != "" {
		rep.OK, rep.CleanAndPushed = false, false
	}
}

type confinedBundles struct {
	s      Settings
	report *protocol.RescueReport
	abs    string
	saved  []protocol.ManifestRepo
}

func (b *confinedBundles) begin() bool {
	if b.report.Bundle != nil {
		return b.abs != ""
	}
	b.report.Bundle = &protocol.BundleReport{}
	if err := sessionRescueMounted(b.s, b.report.Session); err != nil {
		b.fail(err.Error())
		return false
	}
	rel := protocol.RescueDir(b.report.Session, b.report.Stamp)
	abs := filepath.Join(b.s.SharedDir, rel)
	parent, err := openBeneath(b.s.SharedDir, filepath.Dir(abs), historyDirFlags)
	if err != nil {
		b.fail(fmt.Sprintf("rescue directory: %v", err))
		return false
	}
	defer func() { _ = parent.Close() }()
	// Reserve exactly this attempt's stamp. Never accept or skip over an
	// existing entry of any kind, including an empty directory.
	if err := unix.Mkdirat(int(parent.Fd()), b.report.Stamp, 0o700); err != nil {
		b.fail(fmt.Sprintf("rescue directory: cannot create stamp %s: %v", b.report.Stamp, err))
		return false
	}
	if err := parent.Sync(); err != nil {
		b.fail(fmt.Sprintf("rescue directory: cannot sync stamp %s: %v", b.report.Stamp, err))
		return false
	}
	b.report.Bundle.Dir, b.abs = rel, abs
	return true
}

func (b *confinedBundles) fail(message string) {
	b.report.OK = false
	b.report.Bundle.Error = message
}

func (b *confinedBundles) save(ctx context.Context, r Runner, rr *protocol.RepoRescue) {
	if len(rr.UnpushedRefs) == 0 {
		return
	}
	if ctx.Err() != nil {
		rr.Error = "rescue time expired before the bundle could be written"
		return
	}
	if !b.begin() {
		return
	}
	rb := bundleRepo(ctx, r, b.s, *rr, b.abs, b.report.Bundle.Dir)
	rr.Bundle = &rb
	if rb.Error != "" {
		b.fail("a bundle could not be written; see the repos")
	} else {
		b.saved = append(b.saved, protocol.ManifestRepo{Path: rr.Path, Remote: originURL(ctx, r, b.s, rr.Path), Bundle: rb})
	}
}

func (b *confinedBundles) finish(ctx context.Context, now time.Time) {
	rep := b.report
	if rep.Bundle == nil && rep.OK || !b.begin() {
		return
	}
	m := protocol.RescueManifest{
		Version: protocol.ManifestVersion, Session: rep.Session, Stamp: rep.Stamp, Dir: rep.Bundle.Dir,
		CreatedAt: now.UTC(), Complete: rep.OK, Repos: append([]protocol.ManifestRepo{}, b.saved...),
	}
	if rep.StrictHome != nil && rep.StrictHome.Refused != "" {
		m.Refused = append(m.Refused, rep.StrictHome.Refused)
	}
	for _, rr := range rep.Repos {
		switch {
		case rr.Error != "":
			m.Refused = append(m.Refused, rr.Path+": "+rr.Error)
		case !rr.Fetched && (!rr.FullBundle || rr.FetchError != ""):
			m.Refused = append(m.Refused, rr.Path+": origin could not be fetched")
		}
		for _, wt := range rr.Worktrees {
			if wt.Refused != "" {
				m.Refused = append(m.Refused, wt.Path+": "+wt.Refused)
			}
		}
		switch {
		case rr.Bundle != nil && rr.Bundle.Error != "":
			m.Refused = append(m.Refused, rr.Path+": "+rr.Bundle.Error)
		case rr.Bundle == nil && len(rr.UnpushedRefs) > 0:
			m.Refused = append(m.Refused, rr.Path+": no verified bundle was written")
		}
	}
	if len(m.Refused) > 0 && rep.Bundle.Error == "" {
		rep.Bundle.Error = "some Git work could not be rescued; see the repos and manifest"
	}
	if err := writeConfinedManifest(ctx, b.s.SharedDir, filepath.Join(b.abs, protocol.ManifestFile), m); err != nil {
		b.fail("manifest: " + err.Error())
		return
	}
	rep.Bundle.Manifest = rep.Bundle.Dir + "/" + protocol.ManifestFile
}
