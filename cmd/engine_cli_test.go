package cmd

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ghodss/yaml"
)

func TestResolveEngineForced(t *testing.T) {
	old := engine
	defer func() { engine = old }()

	engine = engineLibrary
	if got := resolveEngine("."); got != engineLibrary {
		t.Fatalf("expected library, got %s", got)
	}
	engine = engineCLI
	if got := resolveEngine("."); got != engineCLI {
		t.Fatalf("expected cli, got %s", got)
	}
}

func TestResolveEngineAutoWithoutBinary(t *testing.T) {
	old := engine
	defer func() { engine = old }()
	engine = engineAuto
	t.Setenv("PATH", t.TempDir())

	if got := resolveEngine("."); got != engineLibrary {
		t.Fatalf("expected library fallback without terragrunt binary, got %s", got)
	}
}

func TestFilterComponents(t *testing.T) {
	components := []cliComponent{
		{Type: "unit", Path: "live/prod"},
		{Type: "unit", Path: "live/stage"},
		{Type: "stack", Path: "catalog/mini"},
	}

	old := filterPaths
	defer func() { filterPaths = old }()

	filterPaths = []string{"live/prod"}
	got := filterComponents(components, filterPaths)
	if len(got) != 1 || got[0].Path != "live/prod" {
		t.Fatalf("unexpected filter result: %+v", got)
	}

	filterPaths = []string{"live/*"}
	got = filterComponents(components, filterPaths)
	if len(got) != 2 {
		t.Fatalf("expected glob to match both live dirs, got %+v", got)
	}

	filterPaths = nil
	got = filterComponents(components, filterPaths)
	if len(got) != 3 {
		t.Fatalf("no filters should keep everything, got %+v", got)
	}
}

func TestTransitiveDependencies(t *testing.T) {
	components := []cliComponent{{Path: "a"}, {Path: "b"}, {Path: "c"}, {Path: "loop1"}, {Path: "loop2"}}
	direct := map[string][]string{
		"a":     {"b"},
		"b":     {"c"},
		"c":     {},
		"loop1": {"loop2"},
		"loop2": {"loop1"},
	}

	got := transitiveDependencies(components, direct)

	wantA := []string{"b", "c"}
	if !reflect.DeepEqual(got["a"], wantA) {
		t.Fatalf("transitive deps of a: want %v, got %v", wantA, got["a"])
	}
	// cycles must terminate and report only the cycle members
	if len(got["loop1"]) == 0 {
		t.Fatalf("cycle produced empty deps")
	}
}

func TestComponentWatchFiles(t *testing.T) {
	unit := cliComponent{
		Type:    "unit",
		Path:    "live/app",
		Reading: []string{"live/app/terragrunt.hcl", "live/shared.hcl"},
	}
	got := componentWatchFiles(unit, "live/app")
	want := []string{"*.hcl", "*.tf*", "../shared.hcl"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unit watch: want %v, got %v", want, got)
	}

	stack := cliComponent{Type: "stack", Path: "live/prod"}
	got = componentWatchFiles(stack, "live/prod")
	for _, w := range []string{"*.hcl", "*.tf*", "**/*.hcl", "**/*.tf*"} {
		found := false
		for _, g := range got {
			if g == w {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("stack watch missing %s in %v", w, got)
		}
	}
}

// Module files are watched through their directory, so a pull request that
// only deletes or renames a module file still plans the unit.
func TestComponentWatchFilesModuleDirGlob(t *testing.T) {
	unit := cliComponent{
		Type: "unit",
		Path: "live/app",
		Reading: []string{
			"live/app/terragrunt.hcl",
			"live/root.hcl",
			"modules/app/main.tf",
			"modules/app/variables.tf",
			"modules/app/sub/policy.tf.json",
			"modules/tofu/main.tofu",
		},
	}
	got := uniqueStrings(componentWatchFiles(unit, "live/app"))
	want := []string{"*.hcl", "*.tf*", "../root.hcl", "../../modules/app/*.tf*", "../../modules/app/sub/*.tf*", "../../modules/tofu/*.tofu*"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("want %v, got %v", want, got)
	}
}

func TestStackLocalSourceDirs(t *testing.T) {
	root := "../test_examples/stacks_nested"
	dirs := stackLocalSourceDirs(root+"/live/prod/terragrunt.stack.hcl", root)
	if len(dirs) != 2 {
		t.Fatalf("expected 2 local sources (nested stack + vpc), got %v", dirs)
	}
	joined := strings.Join(dirs, ",")
	if !strings.Contains(joined, "catalog/vpc") || !strings.Contains(joined, "catalog/mini-stack") {
		t.Fatalf("unexpected source dirs: %v", dirs)
	}
}

// Repo-root templated sources must feed when_modified too, and sources that
// don't exist on disk must stay unwatched.
func TestStackLocalSourceDirsRepoRootSources(t *testing.T) {
	root := t.TempDir()
	mustWrite := func(rel string) {
		t.Helper()
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(full, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(full, "terragrunt.hcl"), []byte("# probe\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{"catalog/vpc", "catalog/db", "env/shared"} {
		mustWrite(dir)
	}
	stackFile := filepath.Join(root, "live/prod/terragrunt.stack.hcl")
	if err := os.MkdirAll(filepath.Dir(stackFile), 0755); err != nil {
		t.Fatal(err)
	}
	stack := `unit "vpc" {
  source = "${get_repo_root()}/catalog/vpc"
  path   = "vpc"
}
unit "db" {
  source = "${get_path_to_repo_root()}/catalog/db"
  path   = "db"
}
stack "missing" {
  source = "nonexistent-on-purpose"
  path   = "missing"
}
unit "ghost" {
  source = "${get_repo_root()}/catalog/ghost"
  path   = "ghost"
}
`
	if err := os.WriteFile(stackFile, []byte(stack), 0644); err != nil {
		t.Fatal(err)
	}

	got := stackLocalSourceDirs(stackFile, root)
	want := []string{"catalog/vpc", "catalog/db"}
	if len(got) != len(want) {
		t.Fatalf("expected repo-root catalog sources %v, got %v", want, got)
	}
	for _, dir := range want {
		if !strings.Contains(strings.Join(got, ","), dir) {
			t.Fatalf("expected %v, got %v", want, got)
		}
	}
}

// terragruntCLIOrSkip returns the terragrunt binary path when a v1+ CLI is
// installed, and skips the test otherwise.
func terragruntCLIOrSkip(t *testing.T) string {
	t.Helper()
	bin, err := locateTerragruntCLI()
	if err != nil {
		t.Skipf("terragrunt not on PATH: %v", err)
	}
	major, ok := terragruntCLIMajor(bin)
	if !ok || major < 1 {
		t.Skipf("terragrunt v1+ required for cli engine tests, got major=%d ok=%v", major, ok)
	}
	return bin
}

func TestGenerateCLIEngineBasic(t *testing.T) {
	terragruntCLIOrSkip(t)
	runTest(t, "golden/engine_cli_basic.yaml", []string{"--engine", "cli", "--root", "../test_examples/basic_module"})
}

func TestGenerateCLIEngineChainedDependencies(t *testing.T) {
	terragruntCLIOrSkip(t)
	runTest(t, "golden/engine_cli_chained.yaml", []string{"--engine", "cli", "--root", "../test_examples/chained_dependencies"})
}

func TestGenerateCLIEngineChainedNoCascade(t *testing.T) {
	terragruntCLIOrSkip(t)
	runTest(t, "golden/engine_cli_chained_no_cascade.yaml", []string{"--engine", "cli", "--cascade-dependencies=false", "--root", "../test_examples/chained_dependencies"})
}

func TestGenerateCLIEngineStacksNested(t *testing.T) {
	terragruntCLIOrSkip(t)
	runTest(t, "golden/engine_cli_stacks_nested.yaml", []string{"--engine", "cli", "--root", "../test_examples/stacks_nested"})
}

func TestGenerateCLIEngineIncludesReading(t *testing.T) {
	terragruntCLIOrSkip(t)
	runTest(t, "golden/engine_cli_includes.yaml", []string{"--engine", "cli", "--root", "../test_examples/multiple_includes"})
}

// The cli engine must watch local modules called from a unit's Terraform code,
// like the library engine does: terragrunt find --reading does not report them.
func TestGenerateCLIEngineNestedLocalModules(t *testing.T) {
	terragruntCLIOrSkip(t)
	runTest(t, "golden/engine_cli_local_tf_module.yaml", []string{"--engine", "cli", "--root", "../test_examples/local_tf_module_source"})
}

func TestGenerateCLIEngineNestedLocalModuleSource(t *testing.T) {
	terragruntCLIOrSkip(t)
	runTest(t, "golden/engine_cli_local_module_source_nested.yaml", []string{"--engine", "cli", "--root", "../test_examples/local_module_source_nested"})
}

// Issue #125: a dependency reads files outside its own directory (shared
// includes, local modules) and calls nested local modules. A change to any of
// those changes the dependency, so its dependents must watch them too;
// transitive dependents follow --cascade-dependencies.
func TestGenerateCLIEngineDependencyExternalReads(t *testing.T) {
	terragruntCLIOrSkip(t)
	runTest(t, "golden/engine_cli_dependency_external_reads.yaml", []string{"--engine", "cli", "--root", "../test_examples_issues/dependency_external_reads"})
}

func TestGenerateCLIEngineDependencyExternalReadsNoCascade(t *testing.T) {
	terragruntCLIOrSkip(t)
	runTest(t, "golden/engine_cli_dependency_external_reads_no_cascade.yaml", []string{"--engine", "cli", "--cascade-dependencies=false", "--root", "../test_examples_issues/dependency_external_reads"})
}

// --when-modified-exclude-paths filters the dependency reading/module entries
// too, since it applies to the fully assembled watch list.
func TestGenerateCLIEngineDependencyExternalReadsExcludePaths(t *testing.T) {
	terragruntCLIOrSkip(t)
	runTest(t, "golden/engine_cli_dependency_external_reads_exclude.yaml", []string{
		"--engine", "cli",
		"--root", "../test_examples_issues/dependency_external_reads",
		"--when-modified-exclude-paths", "_envcommon/**,modules/waf/**",
	})
}

// The issue #125 invariant, asserted semantically rather than with goldens:
// changing a file a dependency reads outside its directory plans the
// dependency and its dependents. With --cascade-dependencies=false the
// transitive dependent keeps watching only its direct dependency.
func TestGenerateCLIEngineDependencyExternalReadsInvariant(t *testing.T) {
	terragruntCLIOrSkip(t)

	const fixture = "dependency_external_reads"
	all := map[string]bool{"live/vpc": true, "live/app": true, "live/db": true}
	for name, changed := range map[string]string{
		"shared include the dependency reads": "_envcommon/vpc.hcl",
		"module the dependency sources":       "modules/vpc/main.tf",
		"nested module of that module":        "modules/waf/main.tf",
	} {
		if got := ancestorTouched(t, fixture, nil, changed); !reflect.DeepEqual(got, all) {
			t.Fatalf("%s: want all of %v planned, got %v", name, all, got)
		}
	}

	direct := map[string]bool{"live/vpc": true, "live/app": true}
	if got := ancestorTouched(t, fixture, []string{"--cascade-dependencies=false"}, "_envcommon/vpc.hcl"); !reflect.DeepEqual(got, direct) {
		t.Fatalf("no cascade: want %v planned, got %v", direct, got)
	}
}

func TestGenerateCLIEngineWorkspaceAndName(t *testing.T) {
	terragruntCLIOrSkip(t)
	runTest(t, "golden/engine_cli_workspace_name.yaml", []string{"--engine", "cli", "--create-workspace", "--create-project-name", "--root", "../test_examples/chained_dependencies"})
}

// The cli engine supports execution-order-groups/depends-on since direct
// dependency edges come straight from terragrunt's discovery output. The
// assertions are semantic (not golden): terragrunt's own Windows discovery
// currently loses deep `../../` edges, so shape-parity must not be asserted
// cross-OS while the fix lands upstream.
func TestGenerateCLIEngineOrdering(t *testing.T) {
	terragruntCLIOrSkip(t)

	if err := resetForRun(); err != nil {
		t.Fatal(err)
	}
	filename := "test_artifacts/cli_ordering.yaml"
	defer os.Remove(filename)

	content, err := RunWithFlags(filename, []string{
		"generate", "--engine", "cli",
		"--execution-order-groups", "--depends-on", "--create-project-name",
		"--output", filename, "--root", "../test_examples/chained_dependencies",
	})
	if err != nil {
		t.Fatal(err)
	}

	p := &AtlantisConfig{}
	if err := yaml.Unmarshal(content, p); err != nil {
		t.Fatal(err)
	}
	groups := map[string]int{}
	names := map[string][]string{}
	for _, proj := range p.Projects {
		if proj.ExecutionOrderGroup != nil {
			groups[proj.Dir] = *proj.ExecutionOrderGroup
		}
		names[proj.Dir] = proj.DependsOn
	}

	if groups["depender"] <= groups["dependency"] {
		t.Fatalf("depender must come after dependency: %v", groups)
	}
	if got := names["depender"]; len(got) != 1 || got[0] != "dependency" {
		t.Fatalf("depender must depends_on exactly [dependency], got %v", got)
	}
	if groups["depender_on_depender"] < groups["depender"] {
		t.Fatalf("chain must be monotone: %v", groups)
	}
}

// Simulating Windows-shaped discovery output (backslashes): ordering must use
// identical semantics as on POSIX. Guards the ingest normalization.
func TestCLIOrderingHandlesBackslashEdges(t *testing.T) {
	components := []cliComponent{
		{Type: "unit", Path: `dependency`},
		{Type: "unit", Path: `depender`, Dependencies: []string{`dependency`}},
		{Type: "unit", Path: `depender_on_depender`, Dependencies: []string{`depender`, `depender_on_depender\nested`}},
		{Type: "unit", Path: `depender_on_depender\nested`, Dependencies: []string{`dependency`}},
	}

	// apply ingest normalization as runTerragruntFind does
	norm := func(s string) string { return strings.ReplaceAll(s, "\\", "/") }
	for i := range components {
		components[i].Path = norm(components[i].Path)
		for j, dep := range components[i].Dependencies {
			components[i].Dependencies[j] = norm(dep)
		}
	}

	oldEOG, oldDO, oldPN, oldCascade := executionOrderGroups, dependsOn, createProjectName, cascadeDependencies
	oldIgnoreParent := ignoreParentTerragrunt
	defer func() {
		executionOrderGroups, dependsOn, createProjectName, cascadeDependencies = oldEOG, oldDO, oldPN, oldCascade
		ignoreParentTerragrunt = oldIgnoreParent
	}()
	executionOrderGroups, dependsOn, createProjectName = true, true, true
	// direct-edge depends_on keeps assertions simple; cascaded closure is
	// covered by the contract suite
	cascadeDependencies = false
	// synthetic components have no real terragrunt.hcl on disk: skip the
	// parent-detection probe, it is covered by the contract suite
	ignoreParentTerragrunt = false

	projects, err := cliEngineProjects(components, ".")
	if err != nil {
		t.Fatal(err)
	}

	groupOf := map[string]int{}
	depsOf := map[string][]string{}
	for _, p := range projects {
		if p.ExecutionOrderGroup != nil {
			groupOf[p.Dir] = *p.ExecutionOrderGroup
		}
		depsOf[p.Dir] = p.DependsOn
	}

	if groupOf["dependency"] != 0 || groupOf["depender"] != 1 || groupOf["depender_on_depender"] != 2 || groupOf["depender_on_depender/nested"] != 1 {
		t.Fatalf("wrong groups: %v", groupOf)
	}
	if len(depsOf["depender_on_depender"]) != 2 {
		t.Fatalf("expected two depends_on entries: %v", depsOf["depender_on_depender"])
	}
}

// dir-level semantics: filter patterns select directories; descendants stay.
// Caught first on Windows CI where glob libraries split on '\'.
func TestDirGlobMatches(t *testing.T) {
	cases := []struct {
		pattern, path string
		want          bool
	}{
		{"terraform/*/qa", "terraform/akeyless/qa", true},
		{"terraform/*/qa", "terraform/akeyless/qa/apps/x", true},
		{"terraform/*/qa", "terraform/akeyless/qa2/apps/x", false},
		{"terraform/*/qa", "terraform/akeyless/prod/apps/x", false},
		{"nonprod", "nonprod", true},
		{"nonprod", "nonprod/us-east-1/qa/mysql", true},
		{"nonprod", "nonprod-x", false},
		{"prod/**", "prod/eu-west-1/app", true},
		{"*/*/app", "a/b/app", true},
	}
	for _, c := range cases {
		if got := dirGlobMatches(c.pattern, c.path); got != c.want {
			t.Errorf("dirGlobMatches(%q, %q) = %v, want %v", c.pattern, c.path, got, c.want)
		}
	}
}

func TestGenerateCLIEngineFilterDirGlob(t *testing.T) {
	terragruntCLIOrSkip(t)
	runTest(t, "golden/engine_cli_filter_dirglob.yaml", []string{
		"--engine", "cli",
		"--root", "../test_examples/chained_dependencies",
		"--filter", "depender*",
	})
}

func TestCLIExcludeExcludesPlan(t *testing.T) {
	cases := []struct {
		name string
		ex   *cliExclude
		want bool
	}{
		{"no exclude block", nil, false},
		{"if false", &cliExclude{If: false, Actions: []string{"all"}}, false},
		{"plan", &cliExclude{If: true, Actions: []string{"plan"}}, true},
		{"all", &cliExclude{If: true, Actions: []string{"all"}}, true},
		{"all_except_output", &cliExclude{If: true, Actions: []string{"all_except_output"}}, true},
		{"apply only stays plannable", &cliExclude{If: true, Actions: []string{"apply"}}, false},
		{"unknown action ignored", &cliExclude{If: true, Actions: []string{"nonsense"}}, false},
		{"mixed picks up plan", &cliExclude{If: true, Actions: []string{"apply", "plan"}}, true},
		{"empty actions", &cliExclude{If: true, Actions: nil}, false},
		{"case and spacing tolerated", &cliExclude{If: true, Actions: []string{" ALL "}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.ex.excludesPlan(); got != tc.want {
				t.Fatalf("excludesPlan() = %v, want %v", got, tc.want)
			}
		})
	}
}

// A unit carrying an `exclude` block that covers plan must not become a
// project. This is the CLI engine's counterpart to the library engine's
// `atlantis_skip` local: terragrunt never exposes locals to external tools,
// so opting a unit out of automation has to go through a block terragrunt
// itself evaluates.
func TestGenerateCLIEngineExclude(t *testing.T) {
	terragruntCLIOrSkip(t)
	runTest(t, "golden/engine_cli_exclude.yaml", []string{"--engine", "cli", "--root", "../test_examples/cli_exclude"})
}

func TestDependencyWatchDirs(t *testing.T) {
	deps := []string{
		"live/ws",                   // ancestor: sibling units live beneath it
		"live/net/vpc",              // unrelated directory
		"live/ws/config/job/nested", // descendant
	}
	reading := map[string][]string{
		"live/ws": {
			"live/ws/terragrunt.hcl",     // own-dir hcl: covered by ../../*.hcl
			"live/ws/config/common.hcl",  // read from beneath the ancestor
			"live/ws/config/job/in.json", // read from beneath, next to the dependent
			"live/root.hcl",              // outside the ancestor: propagated
			"modules/ws/main.tf",         // outside: watched through its directory
		},
		"live/net/vpc": {
			"live/net/vpc/terragrunt.hcl", // inside: covered by the dependency globs
			"live/net/vpc/sub/extra.hcl",  // inside subtree: covered too
			"_envcommon/vpc.hcl",          // outside: exact watch
			"modules/vpc/main.tf",         // outside: directory glob
		},
	}
	nested := map[string][]string{
		// Entries are relative to the dependency's own directory.
		"live/ws":      {"../../modules/ws/nested/*.tf*", "shared/mod/*.tf*"},
		"live/net/vpc": {"../../../modules/vpc/waf/*.tf*", "sub/mod/*.tf*"},
	}

	got := dependencyWatchDirs("live/ws/config/job", deps, false, reading, nested)
	want := []string{
		"../../*.hcl", "../../*.tf*",
		"../common.hcl", "in.json", "../../../root.hcl", "../../../../modules/ws/*.tf*",
		// Non-recursive ancestor: nested modules inside its subtree are not
		// covered by the own-dir globs, so they are watched too.
		"../../../../modules/ws/nested/*.tf*", "../../shared/mod/*.tf*",
		"../../../net/vpc/**/*.hcl", "../../../net/vpc/**/*.tf*",
		"../../../../_envcommon/vpc.hcl", "../../../../modules/vpc/*.tf*",
		// Recursive dependency: a nested module inside its subtree is already
		// covered by the ** globs.
		"../../../../modules/vpc/waf/*.tf*",
		"nested/**/*.hcl", "nested/**/*.tf*",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("non-recursive ancestors: want %v, got %v", want, got)
	}

	got = dependencyWatchDirs("live/ws/config/job", deps, true, reading, nested)
	want = []string{
		"../../**/*.hcl", "../../**/*.tf*",
		"../../../root.hcl", "../../../../modules/ws/*.tf*",
		"../../../../modules/ws/nested/*.tf*",
		"../../../net/vpc/**/*.hcl", "../../../net/vpc/**/*.tf*",
		"../../../../_envcommon/vpc.hcl", "../../../../modules/vpc/*.tf*",
		"../../../../modules/vpc/waf/*.tf*",
		"nested/**/*.hcl", "nested/**/*.tf*",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("recursive ancestors: want %v, got %v", want, got)
	}
}

func TestPathWithinDir(t *testing.T) {
	cases := []struct {
		dir, path string
		want      bool
	}{
		{"live/ws", "live/ws", true},
		{"live/ws", "live/ws/terragrunt.hcl", true},
		{"live/ws", "live/ws/config/common.hcl", true},
		{"live/ws", "live/root.hcl", false},
		{"live/ws", "live/ws2/terragrunt.hcl", false},
		{"live/ws", "modules/ws/main.tf", false},
		{".", "live/ws/terragrunt.hcl", true},
		{"live/ws", ".", false},
		{"live/net/vpc", "live/net/vpc/sub/mod/*.tf*", true},
	}
	for _, c := range cases {
		if got := pathWithinDir(c.dir, c.path); got != c.want {
			t.Errorf("pathWithinDir(%q, %q) = %v, want %v", c.dir, c.path, got, c.want)
		}
	}
}

func TestGenerateCLIEngineAncestorDependency(t *testing.T) {
	terragruntCLIOrSkip(t)
	runTest(t, "golden/engine_cli_ancestor_dependency.yaml", []string{"--engine", "cli", "--cascade-dependencies=false", "--root", "../test_examples_issues/ancestor_dependency"})
}

func TestGenerateCLIEngineAncestorDependencyNonRecursive(t *testing.T) {
	terragruntCLIOrSkip(t)
	runTest(t, "golden/engine_cli_ancestor_dependency_non_recursive.yaml", []string{"--engine", "cli", "--cascade-dependencies=false", "--disable-watch-ancestor-dependencies-recursively", "--root", "../test_examples_issues/ancestor_dependency"})
}

func TestIsAncestorDir(t *testing.T) {
	cases := []struct {
		name       string
		ancestor   string
		dir        string
		isAncestor bool
	}{
		{"direct parent", "live/ws", "live/ws/job", true},
		{"deep descendant", "live/ws", "live/ws/config/jobs/a", true},
		{"same directory", "live/ws", "live/ws", false},
		{"dir is the ancestor's parent", "live/ws", "live", false},
		{"sibling branch", "live/ws", "live/net/vpc", false},
		{"shared name prefix is not containment", "live/app", "live/app2/job", false},
		{"child whose name starts with dots", "live/ws", "live/ws/..foo", true},
		{"repo root is ancestor of everything", ".", "live/ws", true},
		{"repo root is not its own ancestor", ".", ".", false},
		{"nothing is an ancestor of the root", "live/ws", ".", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isAncestorDir(c.ancestor, c.dir); got != c.isAncestor {
				t.Fatalf("isAncestorDir(%q, %q) = %v, want %v", c.ancestor, c.dir, got, c.isAncestor)
			}
		})
	}
}

// ancestorTouched generates the cli-engine config for an ancestor-dependency
// fixture (default --cascade-dependencies) and returns the projects whose
// autoplan watch is touched by a change to the given file.
func ancestorTouched(t *testing.T, fixture string, extraArgs []string, changed string) map[string]bool {
	t.Helper()
	if err := resetForRun(); err != nil {
		t.Fatal(err)
	}
	filename := "test_artifacts/ancestor_touched.yaml"
	defer os.Remove(filename)

	args := append([]string{
		"generate", "--engine", "cli", "--output", filename,
		"--root", "../test_examples_issues/" + fixture,
	}, extraArgs...)
	content, err := RunWithFlags(filename, args)
	if err != nil {
		t.Fatal(err)
	}
	p := &AtlantisConfig{}
	if err := yaml.Unmarshal(content, p); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, proj := range p.Projects {
		if projectTouchedBy(proj, []string{changed}, "") {
			got[proj.Dir] = true
		}
	}
	return got
}

// The invariant behind --disable-watch-ancestor-dependencies-recursively: a
// change to the ancestor (including a file it reads from beneath itself) plans
// every dependent, while a change to one dependent does not plan its siblings.
// Without the flag the ancestor's whole subtree is watched, as before.
// Asserted semantically, not with a golden file.
func TestGenerateCLIEngineAncestorDependencyInvariant(t *testing.T) {
	terragruntCLIOrSkip(t)

	const fixture = "ancestor_dependency_reading"
	all := map[string]bool{"ws": true, "ws/job_a": true, "ws/job_b": true}
	bothJobs := map[string]bool{"ws/job_a": true, "ws/job_b": true}
	disable := []string{"--disable-watch-ancestor-dependencies-recursively"}

	// Default: unchanged behaviour, a dependent change plans its siblings too.
	if got := ancestorTouched(t, fixture, nil, "ws/job_a/terragrunt.hcl"); !reflect.DeepEqual(got, bothJobs) {
		t.Fatalf("default: a dependent change plans both dependents: want %v, got %v", bothJobs, got)
	}

	for name, changed := range map[string]string{
		"ancestor unit":                 "ws/terragrunt.hcl",
		"file the ancestor reads below": "ws/shared/common.hcl",
	} {
		if got := ancestorTouched(t, fixture, disable, changed); !reflect.DeepEqual(got, all) {
			t.Fatalf("%s: want all of %v planned, got %v", name, all, got)
		}
	}

	if got, want := ancestorTouched(t, fixture, disable, "ws/job_a/terragrunt.hcl"), map[string]bool{"ws/job_a": true}; !reflect.DeepEqual(got, want) {
		t.Fatalf("a dependent must not plan its siblings: want %v, got %v", want, got)
	}
}

// An ancestor dependency that is not itself a project (no terraform source, so
// ignore-parent drops it; or excluded by its exclude block) still changes when
// a file it reads changes, so its dependents must keep watching that file when
// ancestors are watched non-recursively.
func TestGenerateCLIEngineAncestorDependencyNotAProject(t *testing.T) {
	terragruntCLIOrSkip(t)

	bothDependents := map[string]bool{"ws/a": true, "ws/b": true}
	for _, fixture := range []string{"ancestor_dependency_no_source", "ancestor_dependency_excluded"} {
		for name, args := range map[string][]string{
			"default":  nil,
			"disabled": {"--disable-watch-ancestor-dependencies-recursively"},
		} {
			got := ancestorTouched(t, fixture, args, "ws/shared/common.hcl")
			if !reflect.DeepEqual(got, bothDependents) {
				t.Fatalf("%s (%s): a change to a file the ancestor reads must plan both dependents: want %v, got %v", fixture, name, bothDependents, got)
			}
		}
	}
}

// --when-modified-exclude-paths drops matching repo-relative globs from each
// project's when_modified (cli engine).
func TestGenerateCLIEngineWhenModifiedExcludeFlag(t *testing.T) {
	terragruntCLIOrSkip(t)
	runTest(t, "golden/engine_cli_when_modified_exclude.yaml", []string{
		"--engine", "cli",
		"--root", "../test_examples/when_modified_exclude",
		"--when-modified-exclude-paths", "_modules/**",
	})
}
