//go:build linux

package agentd

import (
	"math/bits"
	"time"
)

const (
	memoryGuardInterval        = 200 * time.Millisecond
	memoryGuardPairAge         = 250 * time.Millisecond
	memoryGuardScanTime        = 50 * time.Millisecond
	memoryGuardConfirmTime     = 100 * time.Millisecond
	memoryGuardConfirmOverruns = 2
	memoryGuardTermWait        = 100 * time.Millisecond
	memoryGuardKillWait        = 150 * time.Millisecond
	memoryGuardQuiet           = 5 * time.Second
	memoryGuardLeaders         = 256
	memoryGuardMiB             = 1 << 20
)

type memoryGuardPressure struct {
	limit, working uint64
}

// ceilRatio returns ceil(n * numerator / denominator). The callers use
// numerator <= denominator, so the quotient fits even for a large live limit.
func memoryGuardCeilRatio(n, numerator, denominator uint64) uint64 {
	hi, lo := bits.Mul64(n, numerator)
	q, r := bits.Div64(hi, lo, denominator)
	if r != 0 {
		q++
	}
	return q
}

func (p memoryGuardPressure) at(percent uint64) bool {
	return p.limit != 0 && p.working >= memoryGuardCeilRatio(p.limit, percent, 100)
}

type memoryGuardProcess struct {
	codexRemoteProcess
	anon      uint64
	sampledAt time.Time
	ref       int // Anchored proc directory; numeric PID alone never pairs samples.
	owned     bool
	protected bool // An image CLI or an executable whose identity could not be read.
}

type memoryGuardReading struct {
	at time.Time
	memoryGuardPressure
	processes map[int]memoryGuardProcess
}

func memoryGuardDescends(procs map[int]memoryGuardProcess, root, pid int) bool {
	for steps := 0; steps < len(procs); steps++ {
		proc, ok := procs[pid]
		if !ok || !proc.owned || pid == root {
			return false
		}
		if proc.parent == root {
			return true
		}
		pid = proc.parent
	}
	return false
}

// chooseMemoryGuardProcess is the cheap, pure selection step. Only this
// finalist gets live lineage, exact-pidfd and proportional-memory checks.
func chooseMemoryGuardProcess(prev, cur memoryGuardReading, root int, slow map[int]memoryGuardSlowConfirmation) (memoryGuardProcess, bool) {
	elapsed := cur.at.Sub(prev.at)
	if !cur.atLeastAction() || cur.limit != prev.limit || elapsed <= 0 || elapsed > memoryGuardPairAge || cur.working <= prev.working {
		return memoryGuardProcess{}, false
	}
	minSize := memoryGuardCeilRatio(cur.limit, 40, 100)
	halfWorkingGrowth := memoryGuardCeilRatio(cur.working-prev.working, 1, 2)
	var best memoryGuardProcess
	var bestGrowth uint64
	tied := false
	for pid, proc := range cur.processes {
		old, ok := prev.processes[pid]
		overruns := slow[pid]
		if !ok || proc.protected || (overruns.start == proc.start && overruns.count >= memoryGuardConfirmOverruns) ||
			old.ref < 0 || old.ref != proc.ref || !sameCodexRemoteProcess(old.codexRemoteProcess, proc.codexRemoteProcess) ||
			proc.anon < minSize || proc.anon <= old.anon || !memoryGuardDescends(cur.processes, root, pid) {
			continue
		}
		processElapsed := proc.sampledAt.Sub(old.sampledAt)
		if processElapsed <= 0 || processElapsed > memoryGuardPairAge {
			continue
		}
		rateFloor := memoryGuardCeilRatio(cur.limit, uint64(processElapsed), uint64(400*memoryGuardInterval))
		growth := proc.anon - old.anon
		if growth < max(halfWorkingGrowth, rateFloor) {
			continue
		}
		switch {
		case proc.anon > best.anon || proc.anon == best.anon && growth > bestGrowth:
			best, bestGrowth, tied = proc, growth, false
		case proc.anon == best.anon && growth == bestGrowth:
			tied = true
		}
	}
	return best, best.pid != 0 && !tied
}

func (p memoryGuardPressure) atLeastAction() bool { return p.at(80) }

func memoryGuardConfirmsAnon(p memoryGuardPressure, rss, pss uint64) bool {
	return pss >= memoryGuardCeilRatio(p.limit, 40, 100) && pss >= memoryGuardCeilRatio(rss, 80, 100)
}

type memoryGuardSlowConfirmation struct {
	start string
	count int
}

// An unusable sample or a missed tick cannot prove continuous quiet.
type memoryGuardEpisode struct {
	spent       bool
	quiet, last time.Time
	limit       uint64
	slow        map[int]memoryGuardSlowConfirmation
}

func (e *memoryGuardEpisode) observe(p memoryGuardPressure, now time.Time) {
	if !e.spent && len(e.slow) == 0 {
		return
	}
	if p.limit == 0 || p.at(65) || e.limit != p.limit || now.Sub(e.last) > memoryGuardPairAge || !now.After(e.last) {
		e.quiet = time.Time{}
	}
	e.limit, e.last = p.limit, now
	if p.limit == 0 || p.at(65) {
		return
	}
	if e.quiet.IsZero() {
		e.quiet = now
	}
	if now.Sub(e.quiet) >= memoryGuardQuiet {
		*e = memoryGuardEpisode{}
	}
}
