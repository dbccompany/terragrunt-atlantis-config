package cmd

import (
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// A cyclic module graph (invalid Terraform, but the files can exist before
// init) must not recurse forever: each module directory is walked once.
func TestParseTerraformLocalModuleSourceCycle(t *testing.T) {
	root := t.TempDir()
	for dir, body := range map[string]string{
		"a": `module "b" { source = "../b" }`,
		"b": "module \"a\" { source = \"../a\" }\nmodule \"c\" { source = \"../c\" }",
		"c": `resource "null_resource" "c" {}`,
	} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, dir, "main.tf"), []byte(body+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	got, err := parseTerraformLocalModuleSource(filepath.Join(root, "a"))
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(got)
	want := []string{
		filepath.Join(root, "a", "*.tf*"),
		filepath.Join(root, "b", "*.tf*"),
		filepath.Join(root, "c", "*.tf*"),
	}
	if len(got) != len(want) {
		t.Fatalf("want %v, got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("want %v, got %v", want, got)
		}
	}
}
