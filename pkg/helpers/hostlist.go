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
	"sort"
	"strconv"
	"strings"
)

// Longer digit runs do not fit in an int64.
const maxHostDigits = 18

type hostGroup struct {
	prefix string
	// bare is a name with no trailing number to fold.
	bare bool
	// width is the digit count every number shares, or 0 when the numbers are not zero padded.
	width  int
	values []int64
}

type numberRange struct {
	low  int64
	high int64
}

// FoldHostnames writes host names the way pdsh and nodeset do, such as "elcap[1001-1016,1020]".
// After maxRanges ranges it stops and appends " and N more"; maxRanges <= 0 means no limit.
func FoldHostnames(names []string, maxRanges int) string {
	type parsedName struct {
		prefix string
		digits string
	}

	seen := map[string]struct{}{}
	parsed := []parsedName{}
	paddedWidths := map[string]map[int]struct{}{}
	for _, name := range names {
		if _, duplicate := seen[name]; duplicate || name == "" {
			continue
		}
		seen[name] = struct{}{}

		split := len(name)
		for split > 0 && name[split-1] >= '0' && name[split-1] <= '9' {
			split--
		}

		digits := name[split:]
		if digits == "" || len(digits) > maxHostDigits {
			parsed = append(parsed, parsedName{prefix: name})
			continue
		}

		prefix := name[:split]
		parsed = append(parsed, parsedName{prefix: prefix, digits: digits})
		if len(digits) > 1 && digits[0] == '0' {
			if paddedWidths[prefix] == nil {
				paddedWidths[prefix] = map[int]struct{}{}
			}
			paddedWidths[prefix][len(digits)] = struct{}{}
		}
	}

	type groupKey struct {
		prefix string
		bare   bool
		width  int
	}

	groups := map[groupKey]*hostGroup{}
	for _, name := range parsed {
		key := groupKey{prefix: name.prefix, bare: name.digits == ""}

		// A number joins the zero-padded numbers of its own width, so "098" to "101" is one range.
		if _, padded := paddedWidths[name.prefix][len(name.digits)]; padded {
			key.width = len(name.digits)
		}

		group, found := groups[key]
		if !found {
			group = &hostGroup{prefix: key.prefix, bare: key.bare, width: key.width}
			groups[key] = group
		}

		if !key.bare {
			value, _ := strconv.ParseInt(name.digits, 10, 64)
			group.values = append(group.values, value)
		}
	}

	ordered := make([]*hostGroup, 0, len(groups))
	for _, group := range groups {
		ordered = append(ordered, group)
	}
	sort.Slice(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		if a.prefix != b.prefix {
			return a.prefix < b.prefix
		}
		if a.bare != b.bare {
			return a.bare
		}
		return a.width < b.width
	})

	parts := []string{}
	written := 0
	hostsWritten := 0
	for _, group := range ordered {
		if maxRanges > 0 && written >= maxRanges {
			break
		}

		if group.bare {
			parts = append(parts, group.prefix)
			written++
			hostsWritten++
			continue
		}

		ranges := group.ranges()
		if maxRanges > 0 && len(ranges) > maxRanges-written {
			ranges = ranges[:maxRanges-written]
		}

		for _, r := range ranges {
			hostsWritten += int(r.high-r.low) + 1
		}
		written += len(ranges)
		parts = append(parts, group.format(ranges))
	}

	folded := strings.Join(parts, ",")
	if hostsWritten < len(seen) {
		folded += fmt.Sprintf(" and %d more", len(seen)-hostsWritten)
	}

	return folded
}

func (g *hostGroup) ranges() []numberRange {
	sort.Slice(g.values, func(i, j int) bool { return g.values[i] < g.values[j] })

	ranges := []numberRange{}
	for _, value := range g.values {
		if last := len(ranges) - 1; last >= 0 && ranges[last].high+1 == value {
			ranges[last].high = value
			continue
		}
		ranges = append(ranges, numberRange{low: value, high: value})
	}

	return ranges
}

func (g *hostGroup) format(ranges []numberRange) string {
	number := func(value int64) string {
		return fmt.Sprintf("%0*d", g.width, value)
	}

	if len(ranges) == 1 && ranges[0].low == ranges[0].high {
		return g.prefix + number(ranges[0].low)
	}

	items := make([]string, 0, len(ranges))
	for _, r := range ranges {
		if r.low == r.high {
			items = append(items, number(r.low))
		} else {
			items = append(items, number(r.low)+"-"+number(r.high))
		}
	}

	return g.prefix + "[" + strings.Join(items, ",") + "]"
}
