package norm

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// TopoSort returns table names ordered so that every referenced parent table
// appears before the tables that reference it. It uses Kahn's algorithm with
// deterministic alphabetical tie-breaking, allows self-references, validates
// that referenced tables and columns exist, and rejects foreign-key cycles.
func TopoSort(tables map[string]Table) ([]string, error) {
	if len(tables) == 0 {
		return nil, nil
	}

	names := slices.Sorted(maps.Keys(tables))
	inDegree := make(map[string]int, len(names))
	dependents := make(map[string][]string, len(names))
	for _, name := range names {
		inDegree[name] = 0
	}

	for _, tableName := range names {
		table := tables[tableName]
		seenDeps := make(map[string]struct{})
		for _, colName := range SortedColumnNames(table) {
			col := table.Columns[colName]
			if col.References == nil {
				continue
			}
			refTableName := col.References.Table
			refTable, ok := tables[refTableName]
			if !ok {
				return nil, fmt.Errorf("table %q column %q references missing table %q",
					tableName, colName, refTableName)
			}
			if _, ok := refTable.Columns[col.References.Column]; !ok {
				return nil, fmt.Errorf("table %q column %q references missing column %q.%q",
					tableName, colName, refTableName, col.References.Column)
			}
			if refTableName == tableName {
				// Self-reference does not introduce a cross-table ordering constraint.
				continue
			}
			if _, dup := seenDeps[refTableName]; dup {
				continue
			}
			seenDeps[refTableName] = struct{}{}
			dependents[refTableName] = append(dependents[refTableName], tableName)
			inDegree[tableName]++
		}
	}

	ready := make([]string, 0, len(names))
	for _, name := range names {
		if inDegree[name] == 0 {
			ready = append(ready, name)
		}
	}

	order := make([]string, 0, len(names))
	for len(ready) > 0 {
		// Keep deterministic alphabetical tie-breaking.
		slices.Sort(ready)
		curr := ready[0]
		ready = ready[1:]
		order = append(order, curr)

		for _, dep := range dependents[curr] {
			inDegree[dep]--
			if inDegree[dep] == 0 {
				ready = append(ready, dep)
			}
		}
	}

	if len(order) != len(names) {
		remaining := make([]string, 0, len(names)-len(order))
		for _, name := range names {
			if inDegree[name] > 0 {
				remaining = append(remaining, name)
			}
		}
		return nil, fmt.Errorf("foreign-key cycle detected involving tables: %s",
			strings.Join(remaining, " -> "))
	}

	return order, nil
}
