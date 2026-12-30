package norm_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/smashweaver/norm/norm"
)

func TestTopoSortClientsBeforeAccounts(t *testing.T) {
	tables := map[string]norm.Table{
		"accounts": {
			Columns: map[string]norm.Column{
				"id":        {Type: norm.TypeText, PrimaryKey: true},
				"client_id": {Type: norm.TypeText, References: &norm.Reference{Table: "clients", Column: "id"}},
			},
		},
		"clients": {
			Columns: map[string]norm.Column{
				"id": {Type: norm.TypeText, PrimaryKey: true},
			},
		},
		"audit_logs": {
			Columns: map[string]norm.Column{
				"id":         {Type: norm.TypeText, PrimaryKey: true},
				"account_id": {Type: norm.TypeText, References: &norm.Reference{Table: "accounts", Column: "id"}},
			},
		},
	}

	order, err := norm.TopoSort(tables)
	if err != nil {
		t.Fatalf("TopoSort returned error: %v", err)
	}
	want := []string{"clients", "accounts", "audit_logs"}
	if !reflect.DeepEqual(order, want) {
		t.Errorf("TopoSort order = %v, want %v", order, want)
	}
}

func TestTopoSortDeterministicTieBreak(t *testing.T) {
	tables := map[string]norm.Table{
		"zeta":  {Columns: map[string]norm.Column{"id": {Type: norm.TypeText, PrimaryKey: true}}},
		"alpha": {Columns: map[string]norm.Column{"id": {Type: norm.TypeText, PrimaryKey: true}}},
		"mid":   {Columns: map[string]norm.Column{"id": {Type: norm.TypeText, PrimaryKey: true}}},
	}

	order, err := norm.TopoSort(tables)
	if err != nil {
		t.Fatalf("TopoSort returned error: %v", err)
	}
	want := []string{"alpha", "mid", "zeta"}
	if !reflect.DeepEqual(order, want) {
		t.Errorf("TopoSort order = %v, want %v", order, want)
	}
}

func TestTopoSortDetectsCycle(t *testing.T) {
	tables := map[string]norm.Table{
		"a": {
			Columns: map[string]norm.Column{
				"id":   {Type: norm.TypeText, PrimaryKey: true},
				"b_id": {Type: norm.TypeText, References: &norm.Reference{Table: "b", Column: "id"}},
			},
		},
		"b": {
			Columns: map[string]norm.Column{
				"id":   {Type: norm.TypeText, PrimaryKey: true},
				"a_id": {Type: norm.TypeText, References: &norm.Reference{Table: "a", Column: "id"}},
			},
		},
	}

	_, err := norm.TopoSort(tables)
	if err == nil {
		t.Fatal("expected cycle error, got nil")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "cycle") {
		t.Errorf("error %q does not mention cycle", err.Error())
	}
}

func TestTopoSortSelfReferenceAllowed(t *testing.T) {
	tables := map[string]norm.Table{
		"nodes": {
			Columns: map[string]norm.Column{
				"id":        {Type: norm.TypeText, PrimaryKey: true},
				"parent_id": {Type: norm.TypeText, References: &norm.Reference{Table: "nodes", Column: "id"}},
			},
		},
	}

	order, err := norm.TopoSort(tables)
	if err != nil {
		t.Fatalf("TopoSort rejected valid self-reference: %v", err)
	}
	want := []string{"nodes"}
	if !reflect.DeepEqual(order, want) {
		t.Errorf("TopoSort order = %v, want %v", order, want)
	}
}

func TestTopoSortMissingTargetTableAndColumn(t *testing.T) {
	t.Run("missing table", func(t *testing.T) {
		tables := map[string]norm.Table{
			"a": {
				Columns: map[string]norm.Column{
					"id": {Type: norm.TypeText, PrimaryKey: true},
					"x":  {Type: norm.TypeText, References: &norm.Reference{Table: "ghost", Column: "id"}},
				},
			},
		}
		if _, err := norm.TopoSort(tables); err == nil {
			t.Fatal("expected error for missing table")
		}
	})

	t.Run("missing column", func(t *testing.T) {
		tables := map[string]norm.Table{
			"a": {
				Columns: map[string]norm.Column{
					"id": {Type: norm.TypeText, PrimaryKey: true},
					"x":  {Type: norm.TypeText, References: &norm.Reference{Table: "b", Column: "missing"}},
				},
			},
			"b": {
				Columns: map[string]norm.Column{
					"id": {Type: norm.TypeText, PrimaryKey: true},
				},
			},
		}
		if _, err := norm.TopoSort(tables); err == nil {
			t.Fatal("expected error for missing column")
		}
	})
}
