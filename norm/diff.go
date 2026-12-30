package norm

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// ChangeKind classifies a single deterministic schema change.
type ChangeKind string

const (
	ChangeAddTable    ChangeKind = "add_table"
	ChangeDropTable   ChangeKind = "drop_table"
	ChangeAddColumn   ChangeKind = "add_column"
	ChangeDropColumn  ChangeKind = "drop_column"
	ChangeAlterColumn ChangeKind = "alter_column"
)

// DiffChange describes one deterministic difference between a previous
// SchemaLock and the current Spec.
type DiffChange struct {
	Kind        ChangeKind `json:"kind"`
	Table       string     `json:"table"`
	Column      string     `json:"column,omitempty"`
	OldColumn   *Column    `json:"old_column,omitempty"`
	NewColumn   *Column    `json:"new_column,omitempty"`
	Detail      string     `json:"detail,omitempty"`
	Destructive bool       `json:"destructive"`
}

// SchemaDiff holds the complete deterministic diff between two schema states.
type SchemaDiff struct {
	Changes    []DiffChange `json:"changes"`
	TableOrder []string     `json:"table_order,omitempty"`
	IsInitial  bool         `json:"is_initial,omitempty"`
}

// Empty reports whether there are no schema changes.
func (d SchemaDiff) Empty() bool {
	return len(d.Changes) == 0
}

// HasDestructive reports whether any change is classified as destructive.
func (d SchemaDiff) HasDestructive() bool {
	for _, ch := range d.Changes {
		if ch.Destructive {
			return true
		}
	}
	return false
}

// DestructiveChanges returns only the destructive changes in the diff.
func (d SchemaDiff) DestructiveChanges() []DiffChange {
	var out []DiffChange
	for _, ch := range d.Changes {
		if ch.Destructive {
			out = append(out, ch)
		}
	}
	return out
}

// String renders a concise human-readable summary of the schema diff.
func (d SchemaDiff) String() string {
	if d.Empty() {
		return "no schema changes"
	}
	var b strings.Builder
	for i, ch := range d.Changes {
		if i > 0 {
			b.WriteByte('\n')
		}
		prefix := "  "
		if ch.Destructive {
			prefix = "! "
		}
		switch ch.Kind {
		case ChangeAddTable:
			fmt.Fprintf(&b, "%sadd_table %s", prefix, ch.Table)
		case ChangeDropTable:
			fmt.Fprintf(&b, "%sdrop_table %s (destructive)", prefix, ch.Table)
		case ChangeAddColumn:
			fmt.Fprintf(&b, "%sadd_column %s.%s", prefix, ch.Table, ch.Column)
		case ChangeDropColumn:
			fmt.Fprintf(&b, "%sdrop_column %s.%s (destructive)", prefix, ch.Table, ch.Column)
		case ChangeAlterColumn:
			if ch.Destructive {
				fmt.Fprintf(&b, "%salter_column %s.%s (destructive: %s)", prefix, ch.Table, ch.Column, ch.Detail)
			} else {
				fmt.Fprintf(&b, "%salter_column %s.%s (%s)", prefix, ch.Table, ch.Column, ch.Detail)
			}
		default:
			fmt.Fprintf(&b, "%s%s %s", prefix, ch.Kind, ch.Table)
		}
	}
	return b.String()
}

// DiffSchema computes a deterministic diff from prev (nil for Day 1) to curr.
func DiffSchema(prev *SchemaLock, curr Spec) (SchemaDiff, error) {
	order, err := TopoSort(curr.Tables)
	if err != nil {
		return SchemaDiff{}, err
	}

	if prev == nil || (prev.SchemaVersion == 0 && len(prev.Tables) == 0) {
		changes := make([]DiffChange, 0, len(order))
		for _, tableName := range order {
			changes = append(changes, DiffChange{
				Kind:  ChangeAddTable,
				Table: tableName,
			})
		}
		return SchemaDiff{
			Changes:    changes,
			TableOrder: order,
			IsInitial:  true,
		}, nil
	}

	var changes []DiffChange

	// Dropped tables (alphabetical order).
	prevNames := slices.Sorted(maps.Keys(prev.Tables))
	for _, tableName := range prevNames {
		if _, exists := curr.Tables[tableName]; !exists {
			changes = append(changes, DiffChange{
				Kind:        ChangeDropTable,
				Table:       tableName,
				Destructive: true,
				Detail:      "table removed from spec",
			})
		}
	}

	// Added tables (topological order).
	for _, tableName := range order {
		if _, exists := prev.Tables[tableName]; !exists {
			changes = append(changes, DiffChange{
				Kind:  ChangeAddTable,
				Table: tableName,
			})
		}
	}

	// Column-level diff on tables present in both prev and curr.
	for _, tableName := range order {
		prevTable, exists := prev.Tables[tableName]
		if !exists {
			continue
		}
		currTable := curr.Tables[tableName]

		for _, colName := range SortedColumnNames(prevTable) {
			if _, ok := currTable.Columns[colName]; !ok {
				oldCol := prevTable.Columns[colName]
				changes = append(changes, DiffChange{
					Kind:        ChangeDropColumn,
					Table:       tableName,
					Column:      colName,
					OldColumn:   &oldCol,
					Destructive: true,
					Detail:      "column removed from table",
				})
			}
		}

		for _, colName := range SortedColumnNames(currTable) {
			currCol := currTable.Columns[colName]
			prevCol, ok := prevTable.Columns[colName]
			if !ok {
				newCol := currCol
				changes = append(changes, DiffChange{
					Kind:      ChangeAddColumn,
					Table:     tableName,
					Column:    colName,
					NewColumn: &newCol,
				})
				continue
			}
			if !prevCol.Equal(currCol) {
				oldCopy := prevCol
				newCopy := currCol
				destructive, detail := classifyAlter(prevCol, currCol)
				changes = append(changes, DiffChange{
					Kind:        ChangeAlterColumn,
					Table:       tableName,
					Column:      colName,
					OldColumn:   &oldCopy,
					NewColumn:   &newCopy,
					Destructive: destructive,
					Detail:      detail,
				})
			}
		}
	}

	return SchemaDiff{
		Changes:    changes,
		TableOrder: order,
	}, nil
}

func classifyAlter(prev, curr Column) (bool, string) {
	var parts []string
	destructive := false

	if prev.Type != curr.Type {
		destructive = true
		parts = append(parts, fmt.Sprintf("type %s -> %s", prev.Type, curr.Type))
	}
	if prev.PrimaryKey != curr.PrimaryKey {
		destructive = true
		parts = append(parts, fmt.Sprintf("primary_key %t -> %t", prev.PrimaryKey, curr.PrimaryKey))
	}
	if prev.NotNull != curr.NotNull {
		if curr.NotNull {
			destructive = true
		}
		parts = append(parts, fmt.Sprintf("not_null %t -> %t", prev.NotNull, curr.NotNull))
	}
	if prev.Unique != curr.Unique {
		if curr.Unique {
			destructive = true
		}
		parts = append(parts, fmt.Sprintf("unique %t -> %t", prev.Unique, curr.Unique))
	}
	if prev.Default != curr.Default {
		parts = append(parts, fmt.Sprintf("default %q -> %q", prev.Default, curr.Default))
	}
	if prev.Check != curr.Check {
		parts = append(parts, fmt.Sprintf("check %q -> %q", prev.Check, curr.Check))
	}
	if !prev.References.Equal(curr.References) {
		destructive = true
		parts = append(parts, "references changed")
	}
	if len(parts) == 0 {
		return false, "metadata changed"
	}
	return destructive, strings.Join(parts, ", ")
}

// CheckDestructive returns an actionable error if diff contains destructive
// changes and allowDestructive is false.
func CheckDestructive(diff SchemaDiff, allowDestructive bool) error {
	if allowDestructive || !diff.HasDestructive() {
		return nil
	}
	dest := diff.DestructiveChanges()
	items := make([]string, 0, len(dest))
	for _, ch := range dest {
		if ch.Column != "" {
			items = append(items, fmt.Sprintf("%s %s.%s", ch.Kind, ch.Table, ch.Column))
		} else {
			items = append(items, fmt.Sprintf("%s %s", ch.Kind, ch.Table))
		}
	}
	return fmt.Errorf("refusing destructive schema change(s) without --allow-destructive: %s",
		strings.Join(items, ", "))
}
