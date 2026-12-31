package version

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
)

func TestVersionDefaults(t *testing.T) {
	t.Parallel()

	if Default != "0.1.0-alpha" {
		t.Fatalf("expected Default %q, got %q", "0.1.0-alpha", Default)
	}
	if Module != "github.com/smashweaver/norm" {
		t.Fatalf("expected Module %q, got %q", "github.com/smashweaver/norm", Module)
	}
	// The build-time override target must default to Default so untagged
	// builds report the alpha default.
	if Version != Default {
		t.Fatalf("expected Version variable to default to %q, got %q", Default, Version)
	}
}

func TestString(t *testing.T) {
	t.Parallel()

	// In the test binary Version is at Default and the embedded build info
	// either says "(devel)" or is absent, so String() must report Default.
	if got := String(); got != Default {
		t.Fatalf("expected String() %q, got %q", Default, got)
	}
}

func buildInfo(version string) func() (*debug.BuildInfo, bool) {
	return func() (*debug.BuildInfo, bool) {
		info := &debug.BuildInfo{}
		info.Main.Version = version
		return info, true
	}
}

func TestResolve(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		configured    string
		readBuildInfo func() (*debug.BuildInfo, bool)
		want          string
	}{
		{
			name:          "default with devel build info",
			configured:    Default,
			readBuildInfo: buildInfo("(devel)"),
			want:          Default,
		},
		{
			name:          "default with empty build info version",
			configured:    Default,
			readBuildInfo: buildInfo(""),
			want:          Default,
		},
		{
			name:          "default with ok false",
			configured:    Default,
			readBuildInfo: func() (*debug.BuildInfo, bool) { return nil, false },
			want:          Default,
		},
		{
			name:          "default with nil info ok true",
			configured:    Default,
			readBuildInfo: func() (*debug.BuildInfo, bool) { return nil, true },
			want:          Default,
		},
		{
			name:          "default with nil reader function",
			configured:    Default,
			readBuildInfo: nil,
			want:          Default,
		},
		{
			name:          "empty configured with nil reader function",
			configured:    "",
			readBuildInfo: nil,
			want:          Default,
		},
		{
			name:          "whitespace-only override falls back to build info",
			configured:    "   ",
			readBuildInfo: buildInfo("v0.1.0-alpha.5"),
			want:          "0.1.0-alpha.5",
		},
		{
			name:          "whitespace-only override falls back to default",
			configured:    "\t\n ",
			readBuildInfo: buildInfo("(devel)"),
			want:          Default,
		},
		{
			name:          "tagged module version",
			configured:    Default,
			readBuildInfo: buildInfo("v0.1.0-alpha.1"),
			want:          "0.1.0-alpha.1",
		},
		{
			name:          "tagged module version trims whitespace",
			configured:    Default,
			readBuildInfo: buildInfo("  v0.1.0-alpha.1  "),
			want:          "0.1.0-alpha.1",
		},
		{
			name:          "pseudo-version",
			configured:    Default,
			readBuildInfo: buildInfo("v0.0.0-20261231000000-abcdef123456"),
			want:          "0.0.0-20261231000000-abcdef123456",
		},
		{
			name:          "explicit override beats build info",
			configured:    "0.2.0",
			readBuildInfo: buildInfo("v0.1.0-alpha.1"),
			want:          "0.2.0",
		},
		{
			name:          "explicit override trims surrounding whitespace",
			configured:    "  0.2.0  ",
			readBuildInfo: buildInfo("(devel)"),
			want:          "0.2.0",
		},
		{
			name:          "v-prefixed semver override",
			configured:    "v0.1.0-alpha.2",
			readBuildInfo: buildInfo("(devel)"),
			want:          "0.1.0-alpha.2",
		},
		{
			name:          "non-semver v label preserved",
			configured:    "verify-local",
			readBuildInfo: buildInfo("(devel)"),
			want:          "verify-local",
		},
		{
			name:          "v prefix followed by non-digit preserved",
			configured:    "vnext",
			readBuildInfo: buildInfo("(devel)"),
			want:          "vnext",
		},
		{
			name:          "single v preserved",
			configured:    "v",
			readBuildInfo: buildInfo("(devel)"),
			want:          "v",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := resolve(tc.configured, tc.readBuildInfo); got != tc.want {
				t.Fatalf("resolve(%q, ...) = %q, want %q", tc.configured, got, tc.want)
			}
		})
	}
}

func TestTrimLeadingV(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   string
		want string
	}{
		{"v0.1.0-alpha.1", "0.1.0-alpha.1"},
		{"v1", "1"},
		{"verify-local", "verify-local"},
		{"vnext", "vnext"},
		{"v", "v"},
		{"", ""},
		{"0.1.0", "0.1.0"},
		{"V0.1.0", "V0.1.0"},
	}

	for _, tc := range tests {
		if got := trimLeadingV(tc.in); got != tc.want {
			t.Errorf("trimLeadingV(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestVersionZeroExternalImports(t *testing.T) {
	t.Parallel()

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read version dir: %v", err)
	}

	fset := token.NewFileSet()
	checked := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		checked++
		filePath := filepath.Join(".", name)
		parsed, err := parser.ParseFile(fset, filePath, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", filePath, err)
		}
		for _, imp := range parsed.Imports {
			importPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatalf("unquote import %s in %s: %v", imp.Path.Value, filePath, err)
			}
			if strings.Contains(importPath, ".") {
				t.Errorf("%s imports non-stdlib package %q", filePath, importPath)
			}
			if importPath == "database/sql" || strings.HasPrefix(importPath, "database/sql/") {
				t.Errorf("%s must not import %q", filePath, importPath)
			}
		}
	}

	if checked == 0 {
		t.Fatal("expected at least one non-test .go file in version/")
	}
}
