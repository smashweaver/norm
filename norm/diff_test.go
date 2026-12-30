package norm_test

import (
	"testing"

	"github.com/smashweaver/norm/norm"
)

func TestDiffSchemaInitial(t *testing.T) {
	spec := norm.Spec{
		Module: "ledger",
		Tables: map[string]norm.Table{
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
		},
	}

	diff, err := norm.DiffSchema(nil, spec)
	if err != nil {
		t.Fatalf("DiffSchema returned error: %v", err)
	}
	if !diff.IsInitial {
		t.Error("expected IsInitial to be true")
	}
	if diff.HasDestructive() {
		t.Error("initial diff must not be destructive")
	}
	if len(diff.Changes) != 2 {
		t.Fatalf("changes len = %d, want 2", len(diff.Changes))
	}
	if diff.Changes[0].Kind != norm.ChangeAddTable || diff.Changes[0].Table != "clients" {
		t.Errorf("first change = %+v, want AddTable clients", diff.Changes[0])
	}
	if diff.Changes[1].Kind != norm.ChangeAddTable || diff.Changes[1].Table != "accounts" {
		t.Errorf("second change = %+v, want AddTable accounts", diff.Changes[1])
	}
}

func TestDiffSchemaNoOpUnchanged(t *testing.T) {
	spec := norm.Spec{
		Module: "ledger",
		Tables: map[string]norm.Table{
			"clients": {
				Columns: map[string]norm.Column{
					"id":   {Type: norm.TypeText, PrimaryKey: true, NotNull: true},
					"name": {Type: norm.TypeText, NotNull: true},
				},
			},
		},
	}
	lock := norm.BuildSchemaLock(spec, "sha256:abc")

	diff, err := norm.DiffSchema(&lock, spec)
	if err != nil {
		t.Fatalf("DiffSchema returned error: %v", err)
	}
	if !diff.Empty() {
		t.Errorf("expected empty diff, got %+v", diff.Changes)
	}
}

func TestDiffSchemaAdditiveNullableColumn(t *testing.T) {
	prevSpec := norm.Spec{
		Module: "ledger",
		Tables: map[string]norm.Table{
			"clients": {
				Columns: map[string]norm.Column{
					"id": {Type: norm.TypeText, PrimaryKey: true, NotNull: true},
				},
			},
		},
	}
	lock := norm.BuildSchemaLock(prevSpec, "sha256:v1")

	currSpec := norm.Spec{
		Module: "ledger",
		Tables: map[string]norm.Table{
			"clients": {
				Columns: map[string]norm.Column{
					"id":    {Type: norm.TypeText, PrimaryKey: true, NotNull: true},
					"notes": {Type: norm.TypeText},
				},
			},
		},
	}

	diff, err := norm.DiffSchema(&lock, currSpec)
	if err != nil {
		t.Fatalf("DiffSchema returned error: %v", err)
	}
	if diff.HasDestructive() {
		t.Error("additive column must not be destructive")
	}
	if len(diff.Changes) != 1 {
		t.Fatalf("changes len = %d, want 1", len(diff.Changes))
	}
	ch := diff.Changes[0]
	if ch.Kind != norm.ChangeAddColumn || ch.Table != "clients" || ch.Column != "notes" {
		t.Errorf("unexpected change: %+v", ch)
	}
}

func TestDiffSchemaRefusesDestructiveDropsWithoutOptIn(t *testing.T) {
	prevSpec := norm.Spec{
		Module: "ledger",
		Tables: map[string]norm.Table{
			"clients": {
				Columns: map[string]norm.Column{
					"id":    {Type: norm.TypeText, PrimaryKey: true},
					"email": {Type: norm.TypeText},
				},
			},
			"legacy": {
				Columns: map[string]norm.Column{
					"id": {Type: norm.TypeText, PrimaryKey: true},
				},
			},
		},
	}
	lock := norm.BuildSchemaLock(prevSpec, "sha256:v1")

	currSpec := norm.Spec{
		Module: "ledger",
		Tables: map[string]norm.Table{
			"clients": {
				Columns: map[string]norm.Column{
					"id": {Type: norm.TypeText, PrimaryKey: true},
				},
			},
		},
	}

	diff, err := norm.DiffSchema(&lock, currSpec)
	if err != nil {
		t.Fatalf("DiffSchema returned error: %v", err)
	}
	if !diff.HasDestructive() {
		t.Fatal("expected destructive diff")
	}
	if err := norm.CheckDestructive(diff, false); err == nil {
		t.Fatal("expected CheckDestructive to refuse destructive changes when allowDestructive=false")
	}
	if err := norm.CheckDestructive(diff, true); err != nil {
		t.Fatalf("expected CheckDestructive to allow destructive changes when allowDestructive=true, got: %v", err)
	}
}
