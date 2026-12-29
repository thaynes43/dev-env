package apiserver

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func writeResourceSizingProof(t *testing.T, dir string, l *live, token, name string, beat *protocol.Status, view *apiv1.ResourceSizing, html []byte) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	run := sizingCLIAt(t, l.base, l.caFile, token, time.Now(), "")
	var proof bytes.Buffer
	fmt.Fprintln(&proof, "Local envtest, real heartbeat and agentd readings from the worker pod")
	fmt.Fprintln(&proof, "Pod spec, kubelet resources, and claim are fixtures. No live component has the change.")
	fmt.Fprintf(&proof, "agentd memory observed at %s. HOME observed at %s.\n",
		beat.SessionMemory.ObservedAt.Format(time.RFC3339Nano), beat.HomeHeadroom.ObservedAt.Format(time.RFC3339Nano))
	show := run("show", name)
	if !strings.Contains(show, view.Actual.Memory.InUseText(true)) {
		t.Fatal("show text omitted the observed working set and limit")
	}
	fmt.Fprintf(&proof, "\nSHOW\n%s", show)
	recordResourceProof(t, &proof, home, beat)
	fleet := run("fleet")
	if !strings.Contains(fleet, view.Actual.Memory.InUseText(false)) || !strings.Contains(fleet, view.Actual.Home.Bytes.FreeBytesText(false)) {
		t.Fatal("fleet text omitted the observed working set and limit")
	}
	fmt.Fprintf(&proof, "\nFLEET\n%s", fleet)
	recordResourceProof(t, &proof, home, beat)
	fmt.Fprintln(&proof, "\nPORTAL")
	for _, row := range view.Rows() {
		fmt.Fprintf(&proof, "%s: %s\n", row.Label, row.Value)
	}
	recordResourceProof(t, &proof, home, beat)
	for name, data := range map[string][]byte{"readings.txt": proof.Bytes(), "session.html": html} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func recordResourceProof(t *testing.T, out *bytes.Buffer, home string, beat *protocol.Status) {
	t.Helper()
	at := time.Now().UTC()
	if at.Sub(beat.SessionMemory.ObservedAt) > 5*time.Second {
		t.Fatal("proof reads drifted more than five seconds from the heartbeat")
	}
	current := readProofInt(t, "/sys/fs/cgroup/memory.current")
	limit := readProofInt(t, "/sys/fs/cgroup/memory.max")
	raw, err := os.ReadFile("/sys/fs/cgroup/memory.stat")
	if err != nil {
		t.Fatal(err)
	}
	var inactive int64
	var found bool
	for line := range strings.Lines(string(raw)) {
		if value, ok := strings.CutPrefix(line, "inactive_file "); ok {
			inactive, err = strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			found = true
			break
		}
	}
	if !found || limit != beat.SessionMemory.LimitBytes {
		t.Fatal("live cgroup limit differs from sampler")
	}
	fmt.Fprintf(out, "Agentd readings behind this view: working set=%d bytes, cgroup limit=%d bytes\n", beat.SessionMemory.CurrentBytes, beat.SessionMemory.LimitBytes)
	fmt.Fprintf(out, "cgroup at %s: memory.max=%d, memory.current=%d, inactive_file=%d, working set=%d bytes\n",
		at.Format(time.RFC3339Nano), limit, current, inactive, max(0, current-inactive))
	for _, df := range []struct {
		label  string
		args   []string
		sample *protocol.HeadroomFigure
	}{
		{"bytes", []string{"-B1", "--output=size,used,avail"}, beat.HomeHeadroom.Bytes},
		{"inodes", []string{"--output=itotal,iused,iavail"}, beat.HomeHeadroom.Inodes},
	} {
		dfAt := time.Now().UTC()
		cmd := exec.CommandContext(t.Context(), "df", append(df.args, home)...)
		cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
			return strings.HasPrefix(entry, "KUBERNETES_") || strings.HasPrefix(entry, "KUBECONFIG=") || strings.HasPrefix(entry, "LC_ALL=")
		})
		cmd.Env = append(cmd.Env, "LC_ALL=C")
		data, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		_, row, _ := strings.Cut(string(data), "\n")
		nums := strings.Fields(row)
		if len(nums) != 3 || nums[0] != strconv.FormatUint(df.sample.Total, 10) {
			t.Fatalf("HOME %s total differs from df", df.label)
		}
		fmt.Fprintf(out, "Agentd HOME %s behind this view: total=%d, available=%d\n", df.label, df.sample.Total, df.sample.Available)
		fmt.Fprintf(out, "df %s at %s: total=%s, used=%s, available=%s\n", df.label, dfAt.Format(time.RFC3339Nano), nums[0], nums[1], nums[2])
	}
}

func readProofInt(t *testing.T, path string) int64 {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	value, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return value
}
