// Package norm implements the standalone build-time declarative data compiler core.
// Non-test files in this package import only the Go standard library.
package norm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
)

// Supported logical column types in a norm.jsonc contract.
const (
	TypeText      = "text"
	TypeInt       = "int"
	TypeBool      = "bool"
	TypeJSON      = "json"
	TypeTimestamp = "timestamp"
	TypeBlob      = "blob"
)

// Supported operation kinds in a norm.jsonc contract.
const (
	OpRead  = "read"
	OpWrite = "write"
)

var (
	identRe    = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	validTypes = map[string]struct{}{
		TypeText:      {},
		TypeInt:       {},
		TypeBool:      {},
		TypeJSON:      {},
		TypeTimestamp: {},
		TypeBlob:      {},
	}
	validOpKinds = map[string]struct{}{
		OpRead:  {},
		OpWrite: {},
	}
)

// Reference declares a foreign-key relationship to another table's column.
type Reference struct {
	Table  string `json:"table"`
	Column string `json:"column"`
}

// Equal reports whether two references are identical.
func (r *Reference) Equal(other *Reference) bool {
	if r == nil && other == nil {
		return true
	}
	if r == nil || other == nil {
		return false
	}
	return r.Table == other.Table && r.Column == other.Column
}

// Column describes a single column definition within a Table.
type Column struct {
	Type       string     `json:"type"`
	PrimaryKey bool       `json:"primary_key,omitempty"`
	NotNull    bool       `json:"not_null,omitempty"`
	Unique     bool       `json:"unique,omitempty"`
	Default    string     `json:"default,omitempty"`
	Check      string     `json:"check,omitempty"`
	References *Reference `json:"references,omitempty"`
}

// Equal reports whether two column definitions are identical.
func (c Column) Equal(other Column) bool {
	return c.Type == other.Type &&
		c.PrimaryKey == other.PrimaryKey &&
		c.NotNull == other.NotNull &&
		c.Unique == other.Unique &&
		c.Default == other.Default &&
		c.Check == other.Check &&
		c.References.Equal(other.References)
}

// Table describes a database table and its columns.
type Table struct {
	Columns map[string]Column `json:"columns"`
}

// Param describes a typed input parameter or return field for an Operation.
type Param struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	NotNull bool   `json:"not_null,omitempty"`
}

// Operation describes a read or write operation exposed by a module's store.
// When Custom is false, engines emit deterministic code without calling a lowerer.
type Operation struct {
	Kind        string   `json:"kind"`
	Description string   `json:"description,omitempty"`
	Table       string   `json:"table,omitempty"`
	Tables      []string `json:"tables,omitempty"`
	Params      []Param  `json:"params,omitempty"`
	Returns     []Param  `json:"returns,omitempty"`
	Targets     []string `json:"targets,omitempty"`
	Custom      bool     `json:"custom,omitempty"`
	Errors      []string `json:"errors,omitempty"`
}

// AppliesToTarget reports whether the operation targets the given engine name.
// An empty Targets slice means the operation applies to all targets.
func (o Operation) AppliesToTarget(target string) bool {
	if len(o.Targets) == 0 {
		return true
	}
	return slices.Contains(o.Targets, target)
}

// Spec represents a parsed and validated norm.jsonc data contract.
type Spec struct {
	Module     string               `json:"module"`
	Targets    []string             `json:"targets,omitempty"`
	Tables     map[string]Table     `json:"tables"`
	Operations map[string]Operation `json:"operations,omitempty"`
}

// IsValidIdentifier reports whether name is a safe SQL/Go identifier.
func IsValidIdentifier(name string) bool {
	return identRe.MatchString(name)
}

// SortedTableNames returns the table names of spec in lexicographical order.
func SortedTableNames(spec Spec) []string {
	return slices.Sorted(maps.Keys(spec.Tables))
}

// SortedColumnNames returns the column names of t in lexicographical order.
func SortedColumnNames(t Table) []string {
	return slices.Sorted(maps.Keys(t.Columns))
}

// SortedOperationNames returns the operation names of spec in lexicographical order.
func SortedOperationNames(spec Spec) []string {
	return slices.Sorted(maps.Keys(spec.Operations))
}

// StripJSONC removes // line comments, /* ... */ block comments, and trailing
// commas before } or ] while preserving string literals verbatim.
func StripJSONC(src []byte) ([]byte, error) {
	noComments, err := stripComments(src)
	if err != nil {
		return nil, err
	}
	return stripTrailingCommas(noComments), nil
}

func stripComments(src []byte) ([]byte, error) {
	out := make([]byte, 0, len(src))
	inString := false
	escaped := false

	for i := 0; i < len(src); i++ {
		ch := src[i]

		if inString {
			out = append(out, ch)
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inString = false
			}
			continue
		}

		if ch == '"' {
			inString = true
			out = append(out, ch)
			continue
		}

		if ch == '/' && i+1 < len(src) {
			next := src[i+1]
			if next == '/' {
				i += 2
				for i < len(src) && src[i] != '\n' {
					i++
				}
				if i < len(src) {
					out = append(out, '\n')
				}
				continue
			}
			if next == '*' {
				i += 2
				closed := false
				for i+1 < len(src) {
					if src[i] == '*' && src[i+1] == '/' {
						i++
						closed = true
						break
					}
					if src[i] == '\n' {
						out = append(out, '\n')
					}
					i++
				}
				if !closed {
					return nil, fmt.Errorf("unterminated block comment in JSONC input")
				}
				continue
			}
		}

		out = append(out, ch)
	}

	return out, nil
}

func stripTrailingCommas(src []byte) []byte {
	out := make([]byte, 0, len(src))
	inString := false
	escaped := false

	for i := 0; i < len(src); i++ {
		ch := src[i]

		if inString {
			out = append(out, ch)
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inString = false
			}
			continue
		}

		if ch == '"' {
			inString = true
			out = append(out, ch)
			continue
		}

		if ch == ',' {
			j := i + 1
			for j < len(src) && (src[j] == ' ' || src[j] == '\t' || src[j] == '\r' || src[j] == '\n') {
				j++
			}
			if j < len(src) && (src[j] == '}' || src[j] == ']') {
				continue
			}
		}

		out = append(out, ch)
	}

	return out
}

// ParseSpec strips JSONC syntax, strictly decodes the JSON document, and validates it.
func ParseSpec(src []byte) (Spec, error) {
	cleaned, err := StripJSONC(src)
	if err != nil {
		return Spec{}, fmt.Errorf("strip JSONC: %w", err)
	}

	var spec Spec
	dec := json.NewDecoder(bytes.NewReader(cleaned))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		return Spec{}, fmt.Errorf("decode spec: %w", err)
	}
	var trailing struct{}
	if err := dec.Decode(&trailing); err != io.EOF {
		return Spec{}, fmt.Errorf("decode spec: unexpected trailing tokens after root JSON object")
	}

	if err := ValidateSpec(spec); err != nil {
		return Spec{}, err
	}
	return spec, nil
}

// ValidateSpec verifies module/table/column identifiers, types, references,
// operation definitions, and foreign-key acyclicity.
func ValidateSpec(spec Spec) error {
	if !IsValidIdentifier(spec.Module) {
		return fmt.Errorf("invalid module name %q: must match ^[a-zA-Z_][a-zA-Z0-9_]*$", spec.Module)
	}

	for _, target := range spec.Targets {
		if !IsValidIdentifier(target) {
			return fmt.Errorf("invalid target identifier %q", target)
		}
	}

	if len(spec.Tables) == 0 {
		return fmt.Errorf("spec %q must define at least one table", spec.Module)
	}

	for _, tableName := range SortedTableNames(spec) {
		if !IsValidIdentifier(tableName) {
			return fmt.Errorf("invalid table identifier %q", tableName)
		}
		table := spec.Tables[tableName]
		if len(table.Columns) == 0 {
			return fmt.Errorf("table %q must define at least one column", tableName)
		}

		for _, colName := range SortedColumnNames(table) {
			if !IsValidIdentifier(colName) {
				return fmt.Errorf("invalid column identifier %q in table %q", colName, tableName)
			}
			col := table.Columns[colName]
			if _, ok := validTypes[col.Type]; !ok {
				return fmt.Errorf("table %q column %q has unknown type %q", tableName, colName, col.Type)
			}
			if col.References != nil {
				refTable, ok := spec.Tables[col.References.Table]
				if !ok {
					return fmt.Errorf("table %q column %q references missing table %q",
						tableName, colName, col.References.Table)
				}
				if _, ok := refTable.Columns[col.References.Column]; !ok {
					return fmt.Errorf("table %q column %q references missing column %q.%q",
						tableName, colName, col.References.Table, col.References.Column)
				}
			}
		}
	}

	if _, err := TopoSort(spec.Tables); err != nil {
		return err
	}

	for _, opName := range SortedOperationNames(spec) {
		if !IsValidIdentifier(opName) {
			return fmt.Errorf("invalid operation identifier %q", opName)
		}
		op := spec.Operations[opName]
		if _, ok := validOpKinds[op.Kind]; !ok {
			return fmt.Errorf("operation %q has invalid kind %q (must be exact lowercase %q or %q)",
				opName, op.Kind, OpRead, OpWrite)
		}
		if !op.Custom && op.Table == "" {
			return fmt.Errorf("operation %q must specify a table when custom is false", opName)
		}
		if op.Table != "" {
			if _, ok := spec.Tables[op.Table]; !ok {
				return fmt.Errorf("operation %q references missing table %q", opName, op.Table)
			}
		}
		for _, tbl := range op.Tables {
			if _, ok := spec.Tables[tbl]; !ok {
				return fmt.Errorf("operation %q references missing table %q in tables list", opName, tbl)
			}
		}
		for _, p := range op.Params {
			if !IsValidIdentifier(p.Name) {
				return fmt.Errorf("operation %q has invalid param identifier %q", opName, p.Name)
			}
			if _, ok := validTypes[p.Type]; !ok {
				return fmt.Errorf("operation %q param %q has unknown type %q", opName, p.Name, p.Type)
			}
		}
		for _, r := range op.Returns {
			if !IsValidIdentifier(r.Name) {
				return fmt.Errorf("operation %q has invalid return identifier %q", opName, r.Name)
			}
			if _, ok := validTypes[r.Type]; !ok {
				return fmt.Errorf("operation %q return %q has unknown type %q", opName, r.Name, r.Type)
			}
		}
		seenErrors := make(map[string]struct{}, len(op.Errors))
		for _, errName := range op.Errors {
			if !IsValidIdentifier(errName) {
				return fmt.Errorf("operation %q has invalid error identifier %q", opName, errName)
			}
			if _, dup := seenErrors[errName]; dup {
				return fmt.Errorf("operation %q has duplicate error %q", opName, errName)
			}
			seenErrors[errName] = struct{}{}
		}
		for _, target := range op.Targets {
			if !IsValidIdentifier(target) {
				return fmt.Errorf("operation %q has invalid target identifier %q", opName, target)
			}
			if len(spec.Targets) > 0 && !slices.Contains(spec.Targets, target) {
				return fmt.Errorf("operation %q target %q is not declared in spec.targets %v",
					opName, target, spec.Targets)
			}
		}
	}

	return nil
}
