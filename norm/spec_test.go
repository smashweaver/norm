package norm_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/smashweaver/norm/norm"
)

func TestStripJSONC(t *testing.T) {
	input := []byte(`{
		// line comment
		"module": "ledger",
		"url": "https://example.com/a//b", /* block comment */
		"note": "/* not a comment */",
		"escaped": "\" // not a comment /* still string */ \"",
		"targets": ["sqlite",],
		/*
		   multiline comment
		*/
		"tables": {
			"accounts": {
				"columns": {
					"id": { "type": "text", "primary_key": true, },
				},
			},
		},
	}`)

	stripped, err := norm.StripJSONC(input)
	if err != nil {
		t.Fatalf("StripJSONC returned error: %v", err)
	}

	var got map[string]any
	if err := json.Unmarshal(stripped, &got); err != nil {
		t.Fatalf("unmarshal stripped JSON: %v\nstripped:\n%s", err, string(stripped))
	}

	if got["url"] != "https://example.com/a//b" {
		t.Errorf("url = %q, want %q", got["url"], "https://example.com/a//b")
	}
	if got["note"] != "/* not a comment */" {
		t.Errorf("note = %q, want %q", got["note"], "/* not a comment */")
	}
	if got["escaped"] != `" // not a comment /* still string */ "` {
		t.Errorf("escaped = %q, want %q", got["escaped"], `" // not a comment /* still string */ "`)
	}
}

func TestStripJSONCUnterminatedBlockComment(t *testing.T) {
	_, err := norm.StripJSONC([]byte(`{"a": 1 /* unterminated`))
	if err == nil {
		t.Fatal("expected error for unterminated block comment")
	}
}

func TestParseSpecValid(t *testing.T) {
	input := []byte(`{
		// ledger contract
		"module": "ledger",
		"targets": ["sqlite"],
		"tables": {
			"clients": {
				"columns": {
					"id": { "type": "text", "primary_key": true, "not_null": true },
					"name": { "type": "text", "not_null": true },
				},
			},
			"accounts": {
				"columns": {
					"id": { "type": "text", "primary_key": true, "not_null": true },
					"client_id": {
						"type": "text",
						"not_null": true,
						"references": { "table": "clients", "column": "id" },
					},
					"balance_cents": { "type": "int", "not_null": true, "check": "balance_cents >= 0" },
					"active": { "type": "bool", "not_null": true },
					"meta": { "type": "json" },
					"created_at": { "type": "timestamp", "not_null": true },
					"avatar": { "type": "blob" },
				},
			},
		},
		"operations": {
			"get_account": { "kind": "read", "table": "accounts", "targets": ["sqlite"] },
			"transfer": {
				"kind": "write",
				"custom": true,
				"targets": ["sqlite"],
				"tables": ["accounts"],
				"params": [
					{ "name": "from_id", "type": "text", "not_null": true },
					{ "name": "amount_cents", "type": "int", "not_null": true },
				],
				"returns": [
					{ "name": "new_balance", "type": "int", "not_null": true },
				],
			},
		},
	}`)

	spec, err := norm.ParseSpec(input)
	if err != nil {
		t.Fatalf("ParseSpec returned unexpected error: %v", err)
	}
	if spec.Module != "ledger" {
		t.Errorf("module = %q, want %q", spec.Module, "ledger")
	}
	if len(spec.Tables) != 2 {
		t.Errorf("tables len = %d, want 2", len(spec.Tables))
	}
	if len(spec.Operations) != 2 {
		t.Errorf("operations len = %d, want 2", len(spec.Operations))
	}
}

func TestParseSpecValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		jsonc   string
		wantErr string
	}{
		{
			name: "bad module identifier",
			jsonc: `{
				"module": "bad-module;drop",
				"tables": { "t": { "columns": { "id": { "type": "text", "primary_key": true } } } }
			}`,
			wantErr: "module",
		},
		{
			name: "bad table identifier",
			jsonc: `{
				"module": "m",
				"tables": { "bad table": { "columns": { "id": { "type": "text", "primary_key": true } } } }
			}`,
			wantErr: "identifier",
		},
		{
			name: "bad column identifier",
			jsonc: `{
				"module": "m",
				"tables": { "t": { "columns": { "1bad": { "type": "text", "primary_key": true } } } }
			}`,
			wantErr: "identifier",
		},
		{
			name: "unknown column type",
			jsonc: `{
				"module": "m",
				"tables": { "t": { "columns": { "id": { "type": "varchar2" } } } }
			}`,
			wantErr: "type",
		},
		{
			name: "missing referenced table",
			jsonc: `{
				"module": "m",
				"tables": {
					"accounts": {
						"columns": {
							"id": { "type": "text", "primary_key": true },
							"client_id": { "type": "text", "references": { "table": "missing", "column": "id" } }
						}
					}
				}
			}`,
			wantErr: "missing",
		},
		{
			name: "missing referenced column",
			jsonc: `{
				"module": "m",
				"tables": {
					"clients": {
						"columns": {
							"id": { "type": "text", "primary_key": true }
						}
					},
					"accounts": {
						"columns": {
							"id": { "type": "text", "primary_key": true },
							"client_id": { "type": "text", "references": { "table": "clients", "column": "no_such_col" } }
						}
					}
				}
			}`,
			wantErr: "no_such_col",
		},
		{
			name: "invalid operation kind",
			jsonc: `{
				"module": "m",
				"tables": { "t": { "columns": { "id": { "type": "text", "primary_key": true } } } },
				"operations": { "op": { "kind": "delete_all", "table": "t" } }
			}`,
			wantErr: "kind",
		},
		{
			name: "uppercase operation kind rejected",
			jsonc: `{
				"module": "m",
				"tables": { "t": { "columns": { "id": { "type": "text", "primary_key": true } } } },
				"operations": { "op": { "kind": "WRITE", "table": "t" } }
			}`,
			wantErr: "kind",
		},
		{
			name: "non-custom op requires table",
			jsonc: `{
				"module": "m",
				"tables": { "t": { "columns": { "id": { "type": "text", "primary_key": true } } } },
				"operations": { "op": { "kind": "read" } }
			}`,
			wantErr: "table",
		},
		{
			name: "op target not in spec targets",
			jsonc: `{
				"module": "m",
				"targets": ["sqlite"],
				"tables": { "t": { "columns": { "id": { "type": "text", "primary_key": true } } } },
				"operations": { "op": { "kind": "read", "table": "t", "targets": ["postgres"] } }
			}`,
			wantErr: "postgres",
		},
		{
			name: "op invalid param type",
			jsonc: `{
				"module": "m",
				"tables": { "t": { "columns": { "id": { "type": "text", "primary_key": true } } } },
				"operations": { "op": { "kind": "read", "table": "t", "params": [{ "name": "x", "type": "float" }] } }
			}`,
			wantErr: "type",
		},
		{
			name: "op invalid return name",
			jsonc: `{
				"module": "m",
				"tables": { "t": { "columns": { "id": { "type": "text", "primary_key": true } } } },
				"operations": { "op": { "kind": "read", "table": "t", "returns": [{ "name": "bad-name", "type": "text" }] } }
			}`,
			wantErr: "identifier",
		},
		{
			name: "op missing table in tables list",
			jsonc: `{
				"module": "m",
				"tables": { "t": { "columns": { "id": { "type": "text", "primary_key": true } } } },
				"operations": { "op": { "kind": "write", "custom": true, "tables": ["ghost"] } }
			}`,
			wantErr: "ghost",
		},
		{
			name: "trailing garbage after JSON object",
			jsonc: `{
				"module": "m",
				"tables": { "t": { "columns": { "id": { "type": "text", "primary_key": true } } } }
			} garbage`,
			wantErr: "trailing",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := norm.ParseSpec([]byte(tc.jsonc))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantErr)) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.wantErr)
			}
		})
	}
}
