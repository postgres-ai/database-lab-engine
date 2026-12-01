/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"fmt"
	"slices"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// droppedColumnPrefix marks the value of a dropped column whose name a renamed column now has. No
// column has a name with a zero byte, so the value is left out of the row.
const droppedColumnPrefix = "\x00dropped "

// columnSlots are the attnum positions of a table: the live ones by lowercase name, and what the
// dropped and renamed ones were called before.
type columnSlots struct {
	live   map[int]string
	byName map[string]int
	former map[string][]int
	seen   map[int]bool // attnums former names
	last   int
}

func newColumnSlots(columns []models.ColumnSchema, former map[string][]int) columnSlots {
	s := columnSlots{live: make(map[int]string, len(columns)), byName: make(map[string]int, len(columns)),
		former: former, seen: make(map[int]bool)}

	for _, col := range columns {
		// pgoutput sends no generated column.
		if col.Generated {
			continue
		}

		name := strings.ToLower(col.Name)
		s.live[col.AttNum], s.byName[name] = name, col.AttNum
		s.last = max(s.last, col.AttNum)
	}

	for _, attNums := range former {
		for _, at := range attNums {
			s.seen[at] = true
			s.last = max(s.last, at)
		}
	}

	return s
}

// fits reports whether the column at attnum at can have been called name.
func (s columnSlots) fits(name string, at int) bool {
	_, current := s.byName[name]
	unknown := !current && len(s.former[name]) == 0
	was := slices.Contains(s.former[name], at)

	if live, ok := s.live[at]; ok {
		return live == name || was || unknown
	}

	if s.seen[at] {
		return was
	}

	return unknown
}

// follows reports whether the column after one at attnum prev can be at attnum at: the columns of a
// row are in attnum order and no live column between two of them is left out.
func (s columnSlots) follows(prev, at int) bool {
	if at <= prev {
		return false
	}

	for between := prev + 1; between < at; between++ {
		if _, ok := s.live[between]; ok {
			return false
		}
	}

	return true
}

// unchanged reports whether names are columns of the table as it is, in order, none of which another
// column was called before.
func (s columnSlots) unchanged(names []string) bool {
	prev := 0

	for _, name := range names {
		at, ok := s.byName[name]
		renamed := slices.ContainsFunc(s.former[name], func(other int) bool { _, live := s.live[other]; return live && other != at })

		if !ok || at <= prev || renamed {
			return false
		}

		prev = at
	}

	return true
}

func (s columnSlots) hasRenamed() bool {
	for _, attNums := range s.former {
		if slices.ContainsFunc(attNums, func(at int) bool { _, live := s.live[at]; return live }) {
			return true
		}
	}

	return false
}

// positions returns, per name, the attnums it can have in a valid assignment of all names. It
// returns nil when no assignment is valid.
func (s columnSlots) positions(names []string) [][]int {
	if len(names) == 0 {
		return nil
	}

	last := s.last + len(names)
	out := make([][]int, len(names))

	for i, name := range names {
		for at := 1; at <= last; at++ {
			reachable := (i == 0 && s.follows(0, at)) ||
				(i > 0 && slices.ContainsFunc(out[i-1], func(prev int) bool { return s.follows(prev, at) }))

			if reachable && s.fits(name, at) {
				out[i] = append(out[i], at)
			}
		}
	}

	// a position stays only when a position of the name after it can follow it.
	for i := len(names) - 1; i > 0; i-- {
		out[i-1] = slices.DeleteFunc(out[i-1], func(at int) bool {
			return !slices.ContainsFunc(out[i], func(next int) bool { return s.follows(at, next) })
		})
	}

	if slices.ContainsFunc(out, func(at []int) bool { return len(at) == 0 }) {
		return nil
	}

	return out
}

// mapColumnNames returns the name each value of a row with the columns names is written under, given
// the live columns of the table and the earlier names of its columns. A change written before a
// rename carries the old name: it is matched to the renamed column by the attnums a name can have and
// the order of the columns. A dropped column keeps its name, unless a renamed column of the row has
// it now. It fails when the names can mean different columns.
func mapColumnNames(names []string, columns []models.ColumnSchema, former map[string][]int) ([]string, error) {
	if len(columns) == 0 || slices.ContainsFunc(columns, func(c models.ColumnSchema) bool { return c.AttNum == 0 }) {
		return names, nil
	}

	slots := newColumnSlots(columns, former)
	lower := make([]string, len(names))

	for i, name := range names {
		lower[i] = strings.ToLower(name)
	}

	if slots.unchanged(lower) {
		return names, nil
	}

	positions := slots.positions(lower)

	switch {
	// without a rename on record the names stand for themselves, as with a publication column list.
	case positions == nil && !slots.hasRenamed():
		return names, nil
	case positions == nil:
		return nil, fmt.Errorf("columns (%s) do not match the table", strings.Join(names, ", "))
	}

	targets := make([]string, len(names))
	taken := make(map[string]bool, len(names))

	for i, candidates := range positions {
		targets[i] = slots.live[candidates[0]]

		if slices.ContainsFunc(candidates, func(at int) bool { return slots.live[at] != targets[i] }) {
			return nil, fmt.Errorf("column %s can be more than one column of the table", names[i])
		}

		if targets[i] != "" {
			taken[targets[i]] = true
		}
	}

	return writtenNames(names, targets, taken, columns), nil
}

// writtenNames spells the target of every name as the table does; an empty target is a dropped column.
func writtenNames(names, targets []string, taken map[string]bool, columns []models.ColumnSchema) []string {
	spelled := make(map[string]string, len(columns))
	for _, col := range columns {
		spelled[strings.ToLower(col.Name)] = col.Name
	}

	out := make([]string, len(names))

	for i, name := range names {
		switch {
		case targets[i] != "":
			out[i] = spelled[targets[i]]
		case taken[strings.ToLower(name)]:
			out[i] = droppedColumnPrefix + name
		default:
			out[i] = name
		}
	}

	return out
}
