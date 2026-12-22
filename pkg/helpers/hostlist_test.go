/*
 * Copyright 2026 Hewlett Packard Enterprise Development LP
 * Other additional copyright holders may be indicated within.
 *
 * The entirety of this work is licensed under the Apache License,
 * Version 2.0 (the "License"); you may not use this file except
 * in compliance with the License.
 *
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package helpers

import (
	"fmt"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
)

// Just touch ginkgo, so it's here to interpret any ginkgo args from
// "make test", so that doesn't fail on this test file.
var _ = BeforeSuite(func() {})

func hostRange(prefix string, first int, count int, step int) []string {
	names := make([]string, 0, count)
	for i := 0; i < count; i++ {
		names = append(names, fmt.Sprintf("%s%d", prefix, first+i*step))
	}
	return names
}

func TestFoldHostnames(t *testing.T) {
	longDigits := "n1234567890123456789012345"
	digits18 := "n1" + strings.Repeat("0", 16)
	digits19 := "n1" + strings.Repeat("0", 17)

	tests := []struct {
		name      string
		names     []string
		maxRanges int
		want      string
	}{
		{name: "no names", names: nil, want: ""},
		{name: "one name", names: []string{"elcap1001"}, want: "elcap1001"},
		{name: "one contiguous range", names: hostRange("elcap", 1001, 16, 1), want: "elcap[1001-1016]"},
		{
			name:  "unsorted with a duplicate",
			names: []string{"elcap1003", "elcap1001", "elcap1010", "elcap1002", "elcap1001"},
			want:  "elcap[1001-1003,1010]",
		},
		{name: "zero padding is kept", names: []string{"elcap0007", "elcap0008"}, want: "elcap[0007-0008]"},
		{
			name:  "a padded range runs into numbers of the same width",
			names: []string{"node098", "node099", "node100", "node101"},
			want:  "node[098-101]",
		},
		{name: "padded and unpadded numbers of different widths stay apart", names: []string{"n08", "n9", "n10"}, want: "n9,n[08,10]"},
		{
			name:  "several prefixes and a name with no number",
			names: []string{"elcap1001", "elcap1002", "elcap201", "elcap202", "rabbit-node-1", "rabbit-node-2", "login"},
			want:  "elcap[201-202,1001-1002],login,rabbit-node-[1-2]",
		},
		{name: "empty names are dropped", names: []string{"", "elcap1", ""}, want: "elcap1"},
		{name: "a digit run too long to parse is left alone", names: []string{longDigits}, want: longDigits},
		{name: "18 digits are folded", names: []string{digits18 + "1", digits18 + "2"}, want: digits18[:1] + "[" + digits18[1:] + "1-" + digits18[1:] + "2]"},
		{name: "19 digits are left alone", names: []string{digits19 + "1", digits19 + "2"}, want: digits19 + "1," + digits19 + "2"},
		{name: "names that are all digits", names: []string{"1001", "1002"}, want: "[1001-1002]"},
		{name: "a name with no number comes before its numbered names", names: []string{"elcap1", "elcap"}, want: "elcap,elcap1"},
		{name: "a negative cap is no cap", names: hostRange("elcap", 1001, 3, 2), maxRanges: -1, want: "elcap[1001,1003,1005]"},
		{name: "a name with no number uses one range of the cap", names: []string{"admin", "b1"}, maxRanges: 1, want: "admin and 1 more"},
		{name: "cap cuts the list", names: hostRange("elcap", 1001, 5, 2), maxRanges: 3, want: "elcap[1001,1003,1005] and 2 more"},
		{name: "cap leaves one bare name", names: hostRange("elcap", 1001, 5, 2), maxRanges: 1, want: "elcap1001 and 4 more"},
		{name: "cap stops before the next prefix", names: []string{"a1", "b1", "login"}, maxRanges: 1, want: "a1 and 2 more"},
		{name: "cap is spent across prefixes", names: []string{"a1", "a3", "b1", "b3", "c1"}, maxRanges: 3, want: "a[1,3],b1 and 2 more"},
		{
			name:      "the count after a cut is hosts, not ranges",
			names:     append(hostRange("elcap", 1001, 4, 1), hostRange("elcap", 2001, 10, 1)...),
			maxRanges: 1,
			want:      "elcap[1001-1004] and 10 more",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := FoldHostnames(tc.names, tc.maxRanges); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFoldHostnamesCapBoundary(t *testing.T) {
	tests := []struct {
		name      string
		hosts     int
		maxRanges int
		suffix    string
	}{
		{name: "exactly at the cap", hosts: 64, maxRanges: 64},
		{name: "one past the cap", hosts: 65, maxRanges: 64, suffix: " and 1 more"},
		{name: "no cap", hosts: 65, maxRanges: 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := FoldHostnames(hostRange("elcap", 1001, tc.hosts, 2), tc.maxRanges)
			if tc.suffix == "" && strings.Contains(got, " and ") {
				t.Errorf("got %q, want no cut", got)
			}
			if tc.suffix != "" && !strings.HasSuffix(got, tc.suffix) {
				t.Errorf("got %q, want it to end %q", got, tc.suffix)
			}
		})
	}
}

// expandHostlist is the inverse of an uncapped FoldHostnames, the way pdsh and nodeset read it:
// a range is zero padded to the width of its low bound when that bound has a leading zero.
func expandHostlist(t *testing.T, folded string) []string {
	t.Helper()
	names := []string{}
	if folded == "" {
		return names
	}

	entries := []string{}
	depth, start := 0, 0
	for i, c := range folded {
		switch c {
		case '[':
			depth++
		case ']':
			depth--
		case ',':
			if depth == 0 {
				entries = append(entries, folded[start:i])
				start = i + 1
			}
		}
	}
	entries = append(entries, folded[start:])

	for _, entry := range entries {
		open := strings.IndexByte(entry, '[')
		if open < 0 {
			names = append(names, entry)
			continue
		}
		if !strings.HasSuffix(entry, "]") {
			t.Fatalf("entry %q has no closing bracket", entry)
		}
		prefix := entry[:open]
		for _, item := range strings.Split(entry[open+1:len(entry)-1], ",") {
			low, high, isRange := strings.Cut(item, "-")
			if !isRange {
				names = append(names, prefix+low)
				continue
			}
			first, err1 := strconv.Atoi(low)
			last, err2 := strconv.Atoi(high)
			if err1 != nil || err2 != nil || last < first {
				t.Fatalf("bad range %q in %q", item, entry)
			}
			width := 0
			if len(low) > 1 && low[0] == '0' {
				width = len(low)
			}
			for n := first; n <= last; n++ {
				names = append(names, fmt.Sprintf("%s%0*d", prefix, width, n))
			}
		}
	}
	return names
}

func TestFoldHostnamesRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	prefixes := []string{"elcap", "rabbit-node-", "n", "x1000c0s", ""}
	formats := []string{"%d", "%d", "%02d", "%03d", "%04d"}
	bare := []string{"login", "admin", "elcap"}

	for round := 0; round < 200; round++ {
		set := map[string]struct{}{}
		for i := rng.Intn(60); i > 0; i-- {
			if rng.Intn(10) == 0 {
				set[bare[rng.Intn(len(bare))]] = struct{}{}
				continue
			}
			prefix := prefixes[rng.Intn(len(prefixes))]
			if prefix == "" {
				prefix = "p" + strconv.Itoa(rng.Intn(3)) + "-"
			}
			format := formats[rng.Intn(len(formats))]
			set[prefix+fmt.Sprintf(format, rng.Intn(130))] = struct{}{}
		}

		want := make([]string, 0, len(set))
		input := make([]string, 0, len(set)+1)
		for name := range set {
			want = append(want, name)
			input = append(input, name)
		}
		if len(input) > 0 {
			input = append(input, input[0])
		}
		sort.Strings(want)

		folded := FoldHostnames(input, 0)
		got := expandHostlist(t, folded)
		sort.Strings(got)

		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Fatalf("round %d: %q expands to %v, want %v", round, folded, got, want)
		}
	}
}
