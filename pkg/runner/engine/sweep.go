package engine

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/owner"
)

// SweepAbandoned removes, before a run builds anything, the containers an
// earlier run on this host left behind when its process died without tearing
// down — a SIGKILL, an OOM kill, a power cut: the paths no defer and no
// recover reaches. A container qualifies only when its owner labels prove
// its creator gone (owner.Dead): created from this process's boot, pid
// namespace and uid, by a pid that is no longer the process that started it.
// A sibling run's containers are never touched, however old; nor is anything
// created before the owner labels existed, by another user, from another pid
// namespace, or anywhere off Linux (no labels are written there). For each
// removed run container the rest of its run goes too: the containers that
// carry its run label and no owner, which are the ones the gateway made
// through its docker filter (the relays to its servers' hosts, the servers
// themselves), then its networks and volumes, its session volume by name and
// every volume carrying its run label, the gateway's /misc among them. A run
// that has a container whose owner is not proven gone keeps all of these:
// another process may still use them.
//
// Best effort and bounded: the sweep never fails a run, and it tells the
// person what it removed and what it could not. Run and StartSession call
// it, then sweep the dead runs' files (sweepAbandonedRun); exported so
// `agentry run` can sweep before its MCP server installs, whose fixed
// container names a leftover installer would collide with.
// A run network or volume whose containers were already gone when the
// process died has nothing left here to name it (a labelled volume's owner
// labels are not read), and off Linux no container is judged here at all;
// the run's directory lock does both, and the sweep a run or a session
// starts with (sweepAbandonedRun) removes them by it.
func SweepAbandoned(ctx context.Context, d dockerx.Client, stderr io.Writer) {
	_, _ = sweepAbandoned(ctx, d, stderr)
}

// sweepAbandonedRun is the sweep a run or a session starts with: the
// containers, networks and volumes of runs whose process died
// (SweepAbandoned), then the files they left in the run directories of this
// install and of every other install in the runner home (sweepRunDirs over
// runRoots), which also takes the dead runs' ids for a
// directory that holds no lock file, and the delivery folders of a process
// that died in the middle of a delivery (sweepStaleDeliveryFolders).
//
// A run whose free lock proves it dead loses its containers, networks and
// volumes by the same step, before its directory goes. That reaches the runs
// no owner label judges: one killed before any of its containers existed, or
// whose containers were removed before it died, which left networks with
// nothing else to name them; and one killed with its containers standing off
// Linux, or in another container or pid namespace that is gone since, such as
// a sandbox host's service that was replaced under it. The containers
// carrying its run label go first, the gateway's helpers among them, since
// docker refuses to remove a network a container uses. A run some of whose
// containers would not go keeps its directory and its lock, which are all
// that names it, so the next start tries again. Those of a live run, whose
// lock is held, are never touched.
func sweepAbandonedRun(ctx context.Context, d dockerx.Client, runRoot, runnerHome string, stderr io.Writer) {
	byContainers, left := sweepAbandoned(ctx, d, stderr)
	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var removed, failed, runs []string
	release := func(r string) bool {
		if byContainers[r] && !left[r] {
			return true
		}
		gone, still, err := removeRunContainers(dctx, d, r)
		if len(gone) > 0 {
			runs = append(runs, r)
		}
		removed, failed = append(removed, gone...), append(failed, still...)
		removeRunNetworksAndVolumes(dctx, d, r)
		return err == nil && len(still) == 0
	}
	for _, root := range runRoots(runRoot, runnerHome) {
		sweepRunDirsAnd(root, runnerHome, byContainers, release, stderr)
	}
	sweepStaleDeliveryFolders(runRoot)
	if stderr == nil {
		return
	}
	if len(removed) > 0 {
		_, _ = fmt.Fprintf(stderr, "removed %d container(s) of %d run(s) whose process had died: %s\n", len(removed), len(runs), strings.Join(runs, ", "))
	}
	if len(failed) > 0 {
		sort.Strings(failed)
		_, _ = fmt.Fprintf(stderr, "warning: could not remove %d container(s) a run whose process had died left behind: %s (docker rm -fv <name>)\n", len(failed), strings.Join(failed, ", "))
	}
}

// runRoots are the run roots a start sweeps: its own, then every other
// install's under the runner home (<runnerHome>/agents/<namespace>/<name>/
// <version>), since a new version of a release installs beside the old one
// and a run that died under the old one is named nowhere else. Each run in
// them is still judged by its own lock. Only real directories count: a link
// standing in an install's or its runs' place is not followed.
func runRoots(runRoot, runnerHome string) []string {
	roots := []string{runRoot}
	if runnerHome == "" {
		return roots
	}
	matches, err := filepath.Glob(filepath.Join(runnerHome, "agents", "*", "*", "*", "runs"))
	if err != nil {
		return roots
	}
	for _, runs := range matches {
		root := filepath.Dir(runs)
		if root == filepath.Clean(runRoot) || !realDir(runs) || !realDir(root) || !realDir(filepath.Dir(root)) || !realDir(filepath.Dir(filepath.Dir(root))) {
			continue
		}
		roots = append(roots, root)
	}
	return roots
}

// realDir says p is a directory and not a link to one.
func realDir(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.IsDir()
}

// removeRunContainers removes every container carrying run r's label, for a
// run proven dead: its own and the gateway's helpers, which the docker
// filter labels. Best effort: gone names what was removed, left what docker
// would not remove, and err says docker could not list them.
func removeRunContainers(ctx context.Context, d dockerx.Client, r string) (gone, left []string, err error) {
	names, err := d.PSByLabel(ctx, runLabel+"="+r)
	if err != nil {
		return nil, nil, err
	}
	gone, left = removeContainers(ctx, d, names)
	return gone, left, nil
}

func removeContainers(ctx context.Context, d dockerx.Client, names []string) (gone, left []string) {
	for _, n := range names {
		if err := d.RemoveForce(ctx, n); err != nil {
			left = append(left, n)
			continue
		}
		gone = append(gone, n)
	}
	return gone, left
}

// unownedContainers are the containers of run r that name no owner: what the
// gateway made through the run's docker filter, which writes the run's
// labels alone. ok is false when any container of the run has an owner that
// is not proven gone, or docker cannot say: the run is then not known to be
// over, and nothing more of it may go.
func unownedContainers(ctx context.Context, d dockerx.Client, r string) (names []string, ok bool) {
	found, err := d.PSLabels(ctx, runLabel+"="+r, ownerKeys)
	if err != nil {
		return nil, false
	}
	for _, c := range found {
		switch {
		case !hasOwner(c.Labels):
			names = append(names, c.Name)
		case !owner.Dead(c.Labels):
			return nil, false
		}
	}
	return names, true
}

// ownerKeys are the labels the sweep reads of a container.
var ownerKeys = []string{owner.LabelHost, owner.LabelPID, owner.LabelStart, runLabel}

// hasOwner says a container names the process that made it, whole or in part.
func hasOwner(labels map[string]string) bool {
	return labels[owner.LabelHost] != "" || labels[owner.LabelPID] != "" || labels[owner.LabelStart] != ""
}

// sweepAbandoned is SweepAbandoned, returning the ids of the runs its owner
// labels proved dead, and which of them docker left something of.
func sweepAbandoned(ctx context.Context, d dockerx.Client, stderr io.Writer) (dead, left map[string]bool) {
	id, ok := owner.Identity()
	if !ok {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	found, err := d.PSLabels(ctx, owner.LabelHost+"="+id, ownerKeys)
	if err != nil {
		return nil, nil
	}
	var removed, failed []string
	dead, left = map[string]bool{}, map[string]bool{}
	runs := map[string]bool{}
	for _, c := range found {
		if !owner.Dead(c.Labels) {
			continue
		}
		r := c.Labels[runLabel]
		if err := d.RemoveForce(ctx, c.Name); err != nil {
			failed = append(failed, c.Name)
			left[r] = true
			continue
		}
		removed = append(removed, c.Name)
		if r != "" {
			runs[r] = true
		}
	}
	for r := range runs {
		unowned, ok := unownedContainers(ctx, d, r)
		if !ok {
			continue
		}
		dead[r] = true
		gone, still := removeContainers(ctx, d, unowned)
		removed, failed = append(removed, gone...), append(failed, still...)
		if len(still) > 0 {
			left[r] = true
		}
		removeRunNetworksAndVolumes(ctx, d, r)
	}
	if stderr == nil {
		return dead, left
	}
	if len(removed) > 0 {
		sort.Strings(removed)
		_, _ = fmt.Fprintf(stderr, "removed %d container(s) a run whose process had died left behind: %s\n", len(removed), strings.Join(removed, ", "))
	}
	if len(failed) > 0 {
		sort.Strings(failed)
		_, _ = fmt.Fprintf(stderr, "warning: could not remove %d container(s) a run whose process had died left behind: %s (docker rm -fv <name>)\n", len(failed), strings.Join(failed, ", "))
	}
	return dead, left
}

// removeRunNetworksAndVolumes removes the networks and volumes of run r,
// whose containers are gone. Best effort: what docker will not remove
// stays.
func removeRunNetworksAndVolumes(ctx context.Context, d dockerx.Client, r string) {
	for _, n := range runNetworks(ctx, d, r) {
		_ = d.NetworkRemove(ctx, n)
	}
	for _, v := range runVolumes(ctx, d, r) {
		_ = d.VolumeRemove(ctx, v)
	}
}

// runVolumes is every volume of run r: its session volume by name, and
// every volume carrying its run label, which finds the gateway's /misc
// when its container went without -v. The name stands when docker
// cannot list.
func runVolumes(ctx context.Context, d dockerx.Client, r string) []string {
	names := []string{sessionVolumeName(r)}
	labelled, err := d.VolumesByLabel(ctx, runLabel+"="+r)
	if err != nil {
		return names
	}
	for _, v := range labelled {
		if !slices.Contains(names, v) {
			names = append(names, v)
		}
	}
	return names
}

// runNetworks is every network of run r: those its id names (the run's own,
// the llm-proxy's egress under a runtime, the web tools', and the relays'
// pair), and every network carrying its run label, which finds those a step
// names itself, such as an input source's. The names stand when docker
// cannot list.
func runNetworks(ctx context.Context, d dockerx.Client, r string) []string {
	internal, out := relayNetworks(r)
	names := []string{networkName(r), proxyEgressNetwork(r), webNetwork(r), internal, out}
	labelled, err := d.NetworksByLabel(ctx, runLabel+"="+r)
	if err != nil {
		return names
	}
	for _, n := range labelled {
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	return names
}
