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

// Package resctrl manages CPU-based resctrl groups on MPAM hosts.
package resctrl

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

var (
	ErrInvalid     = errors.New("invalid role configuration")
	ErrConflict    = errors.New("CPU or control group unavailable")
	ErrDenied      = errors.New("CPU outside workload allocation")
	ErrUnsupported = errors.New("required resctrl capability unavailable")
	ErrRollback    = errors.New("failed to restore previous configuration")
	ErrPodNotReady = errors.New("resctrl groups not provisioned for pod")
	validName      = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
)

const (
	TrainerRole    = "trainer"
	DataworkerRole = "dataworker"
)

func fixedRole(role string) bool {
	return role == TrainerRole || role == DataworkerRole
}

// CPUGroup specifies the desired CPU list for one role, for example "4-7,12".
type CPUGroup struct {
	Role string `json:"role"`
	CPUs string `json:"cpus"`
}

// SchemaGroup specifies one role's cache and memory bandwidth limits as percentages.
type SchemaGroup struct {
	Role         string `json:"role"`
	L3MaxPercent int    `json:"l3_max_percent"`
	MBPercent    int    `json:"mb_percent"`
}

// Group holds a role's CPU list and limits. Each resource map is keyed by the
// domain IDs reported by resctrl, which need not match NUMA indexes.
type Group struct {
	Role  string      `json:"role"`
	CPUs  string      `json:"cpus"`
	L3Max map[int]int `json:"l3_max_percent"`
	MB    map[int]int `json:"mb_percent"`
}

// ParseCPUList parses a nonempty list of CPU IDs and ranges such as "2-5,8".
// It rejects repeated CPUs and bounds the input length and CPU IDs before expanding ranges.
func ParseCPUList(text string) (machine.CPUSet, error) {
	set := machine.NewCPUSet()
	if text == "" || len(text) > 8192 {
		return set, ErrInvalid
	}
	for _, r := range strings.Split(text, ",") {
		lo, hi, multi := strings.Cut(r, "-")
		if !multi {
			hi = lo
		}
		a, err := strconv.ParseUint(lo, 10, 13)
		b, err2 := strconv.ParseUint(hi, 10, 13)
		if err != nil || err2 != nil || a > b {
			return set, ErrInvalid
		}
		for i := int(a); i <= int(b); i++ {
			if set.Contains(i) {
				return set, ErrInvalid
			}
			set.Add(i)
		}
	}
	return set, nil
}

// kernelCPUs parses a cpus_list read from the kernel. Unlike a requested CPU
// list, a newly created group's list can be empty.
func kernelCPUs(s string) (machine.CPUSet, error) {
	if s == "" {
		return machine.NewCPUSet(), nil
	}
	return ParseCPUList(s)
}

// parseSchema reads L3_MAX and MB percentages from schemata into separate domain
// maps. Both resources must be present and valid; unrelated resources are ignored.
func parseSchema(text string) (l3, mb map[int]int, err error) {
	for _, line := range strings.Split(text, "\n") {
		key, list, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok || (key != "L3_MAX" && key != "MB") {
			continue
		}
		if (key == "MB" && mb != nil) || (key == "L3_MAX" && l3 != nil) {
			return nil, nil, ErrUnsupported
		}
		vals := make(map[int]int)
		for _, pair := range strings.Split(strings.TrimSuffix(list, ";"), ";") {
			id, val, ok := strings.Cut(pair, "=")
			d, e1 := strconv.Atoi(strings.TrimSpace(id))
			v, e2 := strconv.Atoi(strings.TrimSpace(val))
			_, duplicate := vals[d]
			if !ok || e1 != nil || e2 != nil || d < 0 || v < 0 || v > 100 || duplicate {
				return nil, nil, ErrUnsupported
			}
			vals[d] = v
		}
		if key == "MB" {
			mb = vals
		} else {
			l3 = vals
		}
	}
	if len(l3) == 0 || len(mb) == 0 {
		return nil, nil, ErrUnsupported
	}
	return l3, mb, nil
}

// schemaLine formats one kernel resource line in domain ID order, e.g. "MB:1=45;2=45".
func schemaLine(key string, values map[int]int) string {
	ids := make([]int, 0, len(values))
	for id := range values {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	pairs := make([]string, 0, len(ids))
	for _, id := range ids {
		pairs = append(pairs, fmt.Sprintf("%d=%d", id, values[id]))
	}
	return key + ":" + strings.Join(pairs, ";")
}

// schemaText formats the two resource lines used for both writes and readback comparisons.
func schemaText(g Group) string { return schemaLine("L3_MAX", g.L3Max) + "\n" + schemaLine("MB", g.MB) }

// percentFor assigns the same limit to every domain reported for one resource.
func percentFor(domains map[int]int, n int) map[int]int {
	out := make(map[int]int, len(domains))
	for id := range domains {
		out[id] = n
	}
	return out
}
