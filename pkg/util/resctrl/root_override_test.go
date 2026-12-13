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
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/kubewharf/katalyst-core/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

const rootFixtureSchema = "L3_MAX:1=100;2=100\nMB:1=100;2=100\n"

func rootFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{root, filepath.Join(root, ownerPrefix("p1")+TrainerRole), filepath.Join(root, ownerPrefix("p1")+DataworkerRole)} {
		require.NoError(t, os.MkdirAll(dir, 0700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "schemata"), []byte(rootFixtureSchema), 0600))
		cpus := "\n"
		if dir == root {
			cpus = "0-15\n"
		}
		require.NoError(t, os.WriteFile(filepath.Join(dir, "cpus_list"), []byte(cpus), 0600))
	}
	return root
}

func rootFixtureFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(b)
}

func TestStoreRootOverrideWritesAndCleansOnlyTheFixture(t *testing.T) {
	root, untouched := rootFixture(t), rootFixture(t)
	s := NewStoreWithRoot(root + "/")
	require.Equal(t, root, s.root)
	require.NoError(t, s.EnsurePod("p1"))
	allowed := machine.MustParse("2-15")
	path := filepath.Join(root, ownerPrefix("p1")+DataworkerRole, "schemata")
	_, err := s.SetSchemata("p1", []SchemaGroup{{DataworkerRole, 15, 45}}, allowed)
	require.NoError(t, err)
	require.Equal(t, "L3_MAX:1=15;2=15\nMB:1=45;2=45\n", rootFixtureFile(t, path))
	_, err = s.SetCPUs("p1", []CPUGroup{{TrainerRole, "2-3"}, {DataworkerRole, "4-7"}}, allowed)
	require.NoError(t, err)
	require.Equal(t, "2-3\n", rootFixtureFile(t, filepath.Join(root, ownerPrefix("p1")+TrainerRole, "cpus_list")))
	require.Equal(t, "4-7\n", rootFixtureFile(t, filepath.Join(root, ownerPrefix("p1")+DataworkerRole, "cpus_list")))
	require.Equal(t, "0-15\n", rootFixtureFile(t, filepath.Join(root, "cpus_list")), "no kernel CPU movement is simulated")
	_, err = s.SetSchemata("p1", []SchemaGroup{{DataworkerRole, 1, 5}}, allowed)
	require.NoError(t, err)
	require.Equal(t, "L3_MAX:1=1;2=1\nMB:1=5;2=5\n", rootFixtureFile(t, path), "shorter writes must not leave trailing bytes")
	before, err := s.Get("p1")
	require.NoError(t, err)
	restarted := NewStoreWithRoot(root)
	require.NoError(t, restarted.EnsurePod("p1"))
	after, err := restarted.Get("p1")
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.ErrorIs(t, restarted.EnsurePod("p2"), ErrConflict)
	foreign := filepath.Join(root, "keep")
	require.NoError(t, os.WriteFile(foreign, []byte("untouched"), 0600))
	require.NoError(t, restarted.RemovePod("p1"))
	require.NoError(t, restarted.RemovePod("p1"))
	for _, role := range []string{TrainerRole, DataworkerRole} {
		_, err := os.Stat(filepath.Join(root, ownerPrefix("p1")+role))
		require.True(t, os.IsNotExist(err))
		require.Equal(t, rootFixtureSchema, rootFixtureFile(t, filepath.Join(untouched, ownerPrefix("p1")+role, "schemata")))
	}
	require.Equal(t, "untouched", rootFixtureFile(t, foreign))
	require.Equal(t, rootFixtureSchema, rootFixtureFile(t, filepath.Join(root, "schemata")))
	require.Equal(t, "0-15\n", rootFixtureFile(t, filepath.Join(root, "cpus_list")))
}

func TestStoreRootOverrideDoesNotInitializeFiles(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	_, err := NewStoreWithRoot(missing).Get("p1")
	require.Error(t, err)
	_, err = os.Stat(missing)
	require.True(t, os.IsNotExist(err))
	root := t.TempDir()
	_, err = NewStoreWithRoot(root).Get("p1")
	require.True(t, os.IsNotExist(err))
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Empty(t, entries, "the root override must not fabricate topology or control files")

	require.NoError(t, os.WriteFile(filepath.Join(root, "schemata"), []byte(rootFixtureSchema), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "cpus_list"), []byte("0-15\n"), 0600))
	s := NewStoreWithRoot(root)
	require.NoError(t, s.EnsurePod("p1"))
	for _, role := range []string{TrainerRole, DataworkerRole} {
		entries, err := os.ReadDir(filepath.Join(root, ownerPrefix("p1")+role))
		require.NoError(t, err)
		require.Empty(t, entries, "ordinary mkdir must not synthesize resctrl attributes")
	}
	require.NoError(t, s.RemovePod("p1"))
}

func TestStoreRootOverrideKeepsProductionDefaultsAndMountChecks(t *testing.T) {
	for _, root := range []string{"", consts.DefaultResctrlRootDir} {
		s := NewStoreWithRoot(root)
		require.Equal(t, consts.DefaultResctrlRootDir, s.root)
		require.False(t, s.testRoot)
		s.statfs = func(_ string, fs *unix.Statfs_t) error {
			fs.Type = unix.TMPFS_MAGIC
			return nil
		}
		require.ErrorIs(t, s.checkMount(), ErrUnsupported)
	}
	for _, root := range []string{"relative", "/", consts.DefaultResctrlRootDir + "/test"} {
		require.ErrorIs(t, NewStoreWithRoot(root).checkMount(), ErrInvalid)
	}
	s := NewStoreWithRoot(t.TempDir())
	s.statfs = func(_ string, fs *unix.Statfs_t) error {
		fs.Type = resctrlSuperMagic
		return nil
	}
	require.ErrorIs(t, s.checkMount(), ErrUnsupported)
}

func TestStoreRootOverrideKeepsRollback(t *testing.T) {
	root := rootFixture(t)
	s := NewStoreWithRoot(root)
	before, err := s.Get("p1")
	require.NoError(t, err)
	write := s.write
	s.write = func(path, value string) error {
		if strings.Contains(path, ".trainer/") && strings.Contains(value, "MB:1=55") {
			return errors.New("second write failed")
		}
		return write(path, value)
	}
	_, err = s.SetSchemata("p1", []SchemaGroup{{DataworkerRole, 15, 45}, {TrainerRole, 35, 55}}, machine.MustParse("2-15"))
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrRollback)
	after, err := s.Get("p1")
	require.NoError(t, err)
	require.Equal(t, before, after)
}
