/*
Copyright 2026 The Katalyst Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package resctrl

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sys/unix"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"

	"github.com/kubewharf/katalyst-core/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

// resctrlSuperMagic is RDTGROUP_SUPER_MAGIC from linux/magic.h.
const resctrlSuperMagic = 0x7655821

// Store serializes role API calls; ownership and actual settings live in resctrlfs.
type Store struct {
	root   string
	statfs func(string, *unix.Statfs_t) error
	mkdir  func(string) error
	write  func(string, string) error
	remove func(string) error

	testRoot bool
}

// NewStore targets the node's /sys/fs/resctrl directory. Reads and writes check
// the mount, so constructing a Store does not access the filesystem.
func NewStore() *Store {
	return &Store{root: consts.DefaultResctrlRootDir, statfs: unix.Statfs,
		mkdir: func(p string) error { return os.Mkdir(p, 0755) }, write: writeKnob, remove: os.Remove}
}

// NewStoreWithRoot changes the filesystem root for testing. An empty root
// retains production behavior. The caller prepares ordinary-folder fixtures;
// no topology, control files or kernel CPU movements are synthesized.
func NewStoreWithRoot(root string) *Store {
	s := NewStore()
	if root == "" || filepath.Clean(root) == consts.DefaultResctrlRootDir {
		return s
	}
	s.root, s.testRoot = filepath.Clean(root), true
	s.write = func(path, value string) error {
		return writeKnobWithFlags(path, value, os.O_WRONLY|os.O_TRUNC|unix.O_NOFOLLOW)
	}
	// Unlike resctrlfs attributes, regular fixture files prevent plain rmdir.
	s.remove = os.RemoveAll
	return s
}

// lockRoot coordinates lifecycle and API operations across Store instances,
// including overlapping agents during restart. Closing the fd releases flock.
func (s *Store) lockRoot(mode int) (*os.File, error) {
	if err := s.checkMount(); err != nil {
		return nil, err
	}
	f, err := os.Open(s.root)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), mode); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock resctrl mount: %w", err)
	}
	return f, nil
}

// writeKnob writes a newline-terminated value to an existing resctrl control file.
// A short write or a close error means the caller cannot assume the update succeeded.
func writeKnob(path, value string) error {
	return writeKnobWithFlags(path, value, os.O_WRONLY)
}

func writeKnobWithFlags(path, value string, flags int) error {
	f, err := os.OpenFile(path, flags, 0)
	if err != nil {
		return err
	}
	data := value + "\n"
	n, err := io.WriteString(f, data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return utilerrors.NewAggregate([]error{err, f.Close()})
}

// ownerPrefix builds the directory prefix for one Pod. The trailing dot separates
// the UID from the role, so a lookup for "p1" cannot match groups owned by "p10".
func ownerPrefix(uid string) string { return consts.RoleGroupPrefix + uid + "." }

// read returns one group's current CPU list and per-domain L3_MAX and MB limits.
// An empty role identifies the root group when reading the node's defaults.
func (s *Store) read(dir, role string) (Group, error) {
	g := Group{Role: role}
	b, err := os.ReadFile(filepath.Join(dir, "schemata"))
	if err != nil {
		return g, err
	}
	g.L3Max, g.MB, err = parseSchema(string(b))
	if err != nil {
		general.Warningf("[nares] [core] resctrl read parseSchema failed dir=%s role=%s err=%v schemata=%q", dir, role, err, string(b))
		return g, err
	}
	b, err = os.ReadFile(filepath.Join(dir, "cpus_list"))
	if err != nil {
		return g, err
	}
	cpus, err := kernelCPUs(strings.TrimSpace(string(b)))
	g.CPUs = cpus.String()
	return g, err
}

// snapshot reads this Pod's groups under the mount lock, keyed by role.
// Callers hold the store lock so another API request cannot change groups mid-scan.
func (s *Store) snapshot(uid string) (map[string]Group, error) {
	if !validName.MatchString(uid) {
		return nil, ErrInvalid
	}
	// Check both MPAM resources even when this Pod has no groups yet.
	if _, err := s.read(s.root, ""); err != nil {
		return nil, err
	}
	dirs, err := os.ReadDir(s.root)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Group)
	prefix := ownerPrefix(uid)
	for _, d := range dirs {
		if !strings.HasPrefix(d.Name(), prefix) {
			continue
		}
		role := strings.TrimPrefix(d.Name(), prefix)
		if !d.IsDir() || !validName.MatchString(role) {
			return nil, ErrConflict
		}
		out[role], err = s.read(filepath.Join(s.root, d.Name()), role)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// checkMount verifies the backing filesystem before any role directory is managed.
func (s *Store) checkMount() error {
	if s.testRoot {
		if !filepath.IsAbs(s.root) || s.root == "/" ||
			strings.HasPrefix(s.root, consts.DefaultResctrlRootDir+"/") {
			return fmt.Errorf("%w: test root must be an absolute ordinary directory", ErrInvalid)
		}
	}
	var fs unix.Statfs_t
	if err := s.statfs(s.root, &fs); err != nil {
		general.Warningf("[nares] [core] resctrl checkMount statfs failed root=%s testRoot=%v err=%v", s.root, s.testRoot, err)
		return fmt.Errorf("%w: statfs %s: %v", ErrUnsupported, s.root, err)
	}
	if s.testRoot {
		if fs.Type == resctrlSuperMagic || fs.Type == unix.SYSFS_MAGIC || fs.Type == unix.PROC_SUPER_MAGIC {
			general.Warningf("[nares] [core] resctrl checkMount rejected test root on kernel control filesystem root=%s fsType=0x%x", s.root, fs.Type)
			return fmt.Errorf("%w: test root must not use a kernel control filesystem", ErrUnsupported)
		}
		return nil
	}
	if fs.Type != resctrlSuperMagic {
		general.Warningf("[nares] [core] resctrl checkMount unsupported filesystem root=%s fsType=0x%x expected=0x%x (resctrl not mounted?)", s.root, fs.Type, resctrlSuperMagic)
		return fmt.Errorf("%w: root %s has filesystem type 0x%x, expected resctrl 0x%x", ErrUnsupported, s.root, fs.Type, resctrlSuperMagic)
	}
	return nil
}

// ordered sorts groups by role so API responses and batch writes have a stable order.
func ordered(m map[string]Group) []Group {
	g := make([]Group, 0, len(m))
	for _, v := range m {
		g = append(g, v)
	}
	sort.Slice(g, func(i, j int) bool { return g[i].Role < g[j].Role })
	return g
}

// Get reads all groups owned by the Pod from the kernel, in role order.
// It returns an empty slice if the Pod has not created any groups.
func (s *Store) Get(uid string) ([]Group, error) {
	lock, err := s.lockRoot(unix.LOCK_SH)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	g, err := s.snapshot(uid)
	if err != nil {
		return nil, err
	}
	return ordered(g), nil
}

// SetCPUs replaces cpus_list for the named roles without changing their schemata.
// CPU lists must be disjoint and within allowed. To move a CPU between two roles,
// include both in the request; roles outside the batch retain their CPUs.
func (s *Store) SetCPUs(uid string, groups []CPUGroup, allowed machine.CPUSet) ([]Group, error) {
	want := make(map[string]Group, len(groups))
	used := machine.NewCPUSet()
	for _, g := range groups {
		cpus, err := ParseCPUList(g.CPUs)
		if _, dup := want[g.Role]; dup || !fixedRole(g.Role) || err != nil || !used.Intersection(cpus).IsEmpty() {
			return nil, ErrInvalid
		}
		if !cpus.IsSubsetOf(allowed) {
			return nil, ErrDenied
		}
		used = used.Union(cpus)
		want[g.Role] = Group{Role: g.Role, CPUs: cpus.String()}
	}
	return s.apply(uid, want, allowed, nil)
}

// SetSchemata sets each role's L3_MAX and MB percentages across the domains
// reported for each resource. It leaves cpus_list unchanged and rejects an
// update if an existing target group contains CPUs outside allowed.
func (s *Store) SetSchemata(uid string, groups []SchemaGroup, allowed machine.CPUSet) ([]Group, error) {
	want := make(map[string]Group, len(groups))
	limits := make(map[string]SchemaGroup, len(groups))
	for _, g := range groups {
		if _, dup := want[g.Role]; dup || !fixedRole(g.Role) || g.L3MaxPercent < 1 || g.L3MaxPercent > 100 || g.MBPercent < 1 || g.MBPercent > 100 {
			return nil, ErrInvalid
		}
		want[g.Role] = Group{Role: g.Role}
		limits[g.Role] = g
	}
	return s.apply(uid, want, allowed, limits)
}

// apply updates existing groups only. The owner check, writes and readback
// share the same mount lock as provisioning and removal.
func (s *Store) apply(uid string, want map[string]Group, allowed machine.CPUSet, limits map[string]SchemaGroup) ([]Group, error) {
	if len(want) == 0 || len(want) > 2 {
		return nil, ErrInvalid
	}
	lock, err := s.lockRoot(unix.LOCK_EX)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	before, err := s.snapshot(uid)
	if err != nil {
		return nil, err
	}
	if len(before) == 0 {
		return nil, ErrPodNotReady
	}
	if err := s.checkOwner(uid); err != nil {
		return nil, err
	}
	if len(before) != 2 {
		return nil, ErrPodNotReady
	}
	root, err := s.read(s.root, "")
	if err != nil {
		return nil, err
	}
	// The kernel moves a CPU out of its old group when it is assigned to a new one.
	// Only the root group and roles named in this batch may supply CPUs.
	available, _ := kernelCPUs(root.CPUs)
	for role, g := range want {
		cpus, _ := kernelCPUs(before[role].CPUs)
		if !cpus.IsSubsetOf(allowed) {
			return nil, ErrDenied
		}
		available = available.Union(cpus)
		if limit, ok := limits[role]; ok {
			g.L3Max = percentFor(root.L3Max, limit.L3MaxPercent)
			g.MB = percentFor(root.MB, limit.MBPercent)
			want[role] = g
		}
	}
	if limits == nil {
		for _, g := range want {
			cpus, _ := kernelCPUs(g.CPUs)
			if !cpus.IsSubsetOf(available) {
				return nil, ErrConflict
			}
		}
	}
	field := "schemata"
	value := schemaText
	if limits == nil {
		field = "cpus_list"
		value = func(g Group) string { return g.CPUs }
	}
	targets := ordered(want)
	dir := func(role string) string { return filepath.Join(s.root, ownerPrefix(uid)+role) }
	// A CPU write can move CPUs out of a sibling before that sibling is written.
	dirty := false
	fail := func(cause error) ([]Group, error) {
		if !dirty {
			return nil, cause
		}
		var restoreErrors []error
		for _, g := range targets {
			restoreErrors = append(restoreErrors, s.write(filepath.Join(dir(g.Role), field), value(before[g.Role])))
		}
		for _, g := range targets {
			got, err := s.read(dir(g.Role), g.Role)
			if err != nil || value(got) != value(before[g.Role]) {
				restoreErrors = append(restoreErrors, fmt.Errorf("readback after rollback failed for %s: %v", g.Role, err))
			}
		}
		if rollback := utilerrors.NewAggregate(restoreErrors); rollback != nil {
			return nil, fmt.Errorf("%w: original: %v; restore: %v", ErrRollback, cause, rollback)
		}
		return nil, cause
	}
	for _, g := range targets {
		if value(before[g.Role]) == value(g) {
			continue
		}
		dirty = true
		if err := s.write(filepath.Join(dir(g.Role), field), value(g)); err != nil {
			return fail(err)
		}
	}
	after, err := s.snapshot(uid)
	if err != nil {
		return fail(err)
	}
	for _, g := range targets {
		if got, ok := after[g.Role]; !ok || value(got) != value(g) {
			return fail(fmt.Errorf("%s readback mismatch for %s", field, g.Role))
		}
	}
	return ordered(after), nil
}
