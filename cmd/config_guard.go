package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

// configExecFunctionNames are the terragrunt config functions that execute
// external programs. The library engine stubs them during evaluation; the
// CLI engine cannot (evaluation happens inside the terragrunt binary), so it
// refuses to invoke terragrunt discovery when any config the binary could
// read references them. The --allow-config-command-execution escape hatch
// restores the previous behaviour for repositories that need it.
var configExecFunctionNames = map[string]bool{
	"run_cmd":           true,
	"sops_decrypt_file": true,
}

// maxScannedConfigBytes caps the size of files the guard reads. Terragrunt
// configs are small; skipping larger files keeps the whole-repo walk cheap.
const maxScannedConfigBytes = 1 << 20

var errUnsafeConfigFunction = errors.New("unsafe config function")

// guardConfigTree scans the repository tree around root and fails generation
// when any file in it references a command-executing config function.
//
// The scan starts at the enclosing git root when root is inside a git
// working tree: terragrunt include chains and read_terragrunt_config paths
// are plain file paths and can point anywhere in the checkout — including
// hidden directories, non-.hcl extensions and directories outside --root.
// Unreadable, unparseable or oversized files are left to terragrunt to
// report on.
func guardConfigTree(root string) error {
	scanRoot := root
	if abs, err := filepath.Abs(root); err == nil {
		if gitRoot := findGitRoot(abs); gitRoot != "" {
			scanRoot = gitRoot
		}
	}

	offender := ""
	called := ""
	err := filepath.WalkDir(scanRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// Never part of a PR: git metadata, and terragrunt's own
			// generated scratch (contents are copies of dependency configs,
			// not files terragrunt evaluates during discovery).
			if name := d.Name(); name == ".git" || name == ".terragrunt-cache" {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > maxScannedConfigBytes {
			return nil
		}
		raw, err := readFileAsString(path)
		if err != nil {
			return nil
		}
		suspected := ""
		for name := range configExecFunctionNames {
			if strings.Contains(raw, name) {
				suspected = name
				break
			}
		}
		if suspected == "" {
			return nil
		}

		// HCL parses regardless of file extension, so configs hidden behind
		// odd names (common.tgconf, files in .tg/, ...) are still caught by
		// the AST check. Files that are not HCL and not JSON (docs, scripts)
		// are skipped: terragrunt cannot evaluate them either.
		file, diags := hclsyntax.ParseConfig([]byte(raw), path, hcl.InitialPos)
		if diags.HasErrors() {
			if strings.HasSuffix(strings.ToLower(d.Name()), ".json") {
				offender = path
				called = suspected
				return errUnsafeConfigFunction
			}
			return nil
		}
		if called = hclBodyExecutesCommands(file.Body.(*hclsyntax.Body)); called != "" {
			offender = path
			return errUnsafeConfigFunction
		}
		return nil
	})
	if errors.Is(err, errUnsafeConfigFunction) {
		return fmt.Errorf("config file %q calls %q, which generation refuses to run; pass --allow-config-command-execution to override", offender, called)
	}
	return err
}

// findGitRoot walks up from dir until it finds a .git entry and returns that
// directory, or "" when dir is not inside a git working tree.
func findGitRoot(dir string) string {
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// hclBodyExecutesCommands returns the name of the first command-executing
// config function called anywhere in the body (blocks and attributes
// included), or "" when the body is clean.
func hclBodyExecutesCommands(body *hclsyntax.Body) string {
	for _, attr := range body.Attributes {
		if name := exprExecutesCommands(attr.Expr); name != "" {
			return name
		}
	}
	for _, block := range body.Blocks {
		if name := hclBodyExecutesCommands(block.Body); name != "" {
			return name
		}
	}
	return ""
}

func exprExecutesCommands(expr hclsyntax.Expression) string {
	finder := &commandFunctionFinder{names: configExecFunctionNames}
	hclsyntax.Walk(expr, finder)
	return finder.called
}

// commandFunctionFinder records whether an HCL syntax tree calls any of the
// command-executing config functions.
type commandFunctionFinder struct {
	names  map[string]bool
	called string
}

func (f *commandFunctionFinder) Enter(node hclsyntax.Node) hcl.Diagnostics {
	if call, ok := node.(*hclsyntax.FunctionCallExpr); ok && f.names[call.Name] && f.called == "" {
		f.called = call.Name
	}
	return nil
}

func (f *commandFunctionFinder) Exit(node hclsyntax.Node) hcl.Diagnostics { return nil }

// scrubbedEnv returns the process environment without credential-bearing
// variables, for subprocesses that evaluate repository config files. The
// evaluation itself can execute code from the repository; keeping
// credentials out of that subprocess limits what such code can reach.
//
// Note: this is defense-in-depth, not a boundary. On Linux a child process
// can read the environment of same-uid ancestors via /proc/<pid>/environ,
// so it cannot protect against a determined attacker — the guard above is
// the real protection, and --allow-config-command-execution must only be
// used on repositories you trust.
func scrubbedEnv() []string {
	scrub := func(key string) bool {
		upper := strings.ToUpper(key)
		if strings.HasPrefix(upper, "ATLANTIS_") {
			return true
		}
		switch upper {
		case "GITHUB_TOKEN", "GH_TOKEN", "GH_ENTERPRISE_TOKEN",
			"GITLAB_TOKEN", "GITLAB_CI_TOKEN", "BITBUCKET_TOKEN",
			"AZURE_DEVOPS_TOKEN", "SSH_AUTH_SOCK", "SSH_AGENT_PID",
			"GIT_ASKPASS", "NETRC":
			return true
		}
		return false
	}

	environ := os.Environ()
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		key, _, _ := strings.Cut(kv, "=")
		if !scrub(key) {
			out = append(out, kv)
		}
	}
	return out
}
