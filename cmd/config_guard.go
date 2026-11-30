package cmd

import (
	"encoding/json"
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

var errUnsafeConfigFunction = errors.New("unsafe config function")

// guardConfigTree scans the repository tree around root and fails generation
// when any file in it references a command-executing config function, or is
// a symlink escaping the checkout.
//
// The scan starts at the enclosing git root when root is inside a git
// working tree: terragrunt include chains, dependency config_paths and
// read_terragrunt_config paths are plain file paths and can point anywhere
// in the checkout — including hidden directories, non-.hcl extensions and
// directories outside --root. Every file is read and every parseable config
// is checked; there is deliberately no size cap.
//
// Known limits: files the checkout references that live OUTSIDE the checkout
// (for example another checkout in the Atlantis data dir) are not scanned.
// Mitigations for that residual are documented in SECURITY.md.
func guardConfigTree(root string) error {
	scanRoot := root
	if abs, err := filepath.Abs(root); err == nil {
		if gitRoot := findGitRoot(abs); gitRoot != "" {
			scanRoot = gitRoot
		}
	}

	offender := ""
	reason := ""
	err := filepath.WalkDir(scanRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// Git metadata is never part of a pull request. Everything else
			// is scanned: a PR can commit into gitignored directories
			// (.terragrunt-cache, .terraform, ...) with git add -f.
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			// A committed symlink must not smuggle files from outside the
			// checkout into the scan blind spot.
			resolved, resolveErr := filepath.EvalSymlinks(path)
			if resolveErr != nil || !pathWithin(scanRoot, resolved) {
				offender = path
				reason = fmt.Sprintf("is a symlink resolving outside the checkout (%q)", resolved)
				return errUnsafeConfigFunction
			}
			// Inside the checkout: the target is scanned at its real path.
			return nil
		}
		raw, err := readFileAsString(path)
		if err != nil {
			return nil
		}

		// JSON configs are decoded before inspection: JSON escapes (e.g.
		// \u0072un_cmd) would hide the names from a raw byte scan.
		if strings.HasSuffix(strings.ToLower(d.Name()), ".json") {
			if name, hit := jsonConfigExecutesCommands([]byte(raw)); hit {
				offender = path
				reason = fmt.Sprintf("calls %q", name)
				return errUnsafeConfigFunction
			}
			return nil
		}

		// HCL parses regardless of file extension, so configs hidden behind
		// odd names (common.tgconf, files in .tg/, ...) are still caught by
		// the AST check. Files that are not HCL (docs, scripts) are skipped:
		// terragrunt cannot evaluate them either. Function names cannot be
		// escaped in HCL, so a raw prefilter is exact for non-JSON files.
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
		file, diags := hclsyntax.ParseConfig([]byte(raw), path, hcl.InitialPos)
		if diags.HasErrors() {
			return nil
		}
		if called := hclBodyExecutesCommands(file.Body.(*hclsyntax.Body)); called != "" {
			offender = path
			reason = fmt.Sprintf("calls %q", called)
			return errUnsafeConfigFunction
		}
		return nil
	})
	if errors.Is(err, errUnsafeConfigFunction) {
		return fmt.Errorf("config file %q %s, which generation refuses to run; pass --allow-config-command-execution to override", offender, reason)
	}
	return err
}

// pathWithin reports whether path is scanRoot itself or below it, without
// following symlinks (both sides are already resolved where it matters).
func pathWithin(scanRoot, path string) bool {
	rel, err := filepath.Rel(scanRoot, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// jsonConfigExecutesCommands reports whether any string value in a JSON
// document (after JSON escaping is decoded) contains a command-executing
// config function call, and which one.
func jsonConfigExecutesCommands(raw []byte) (string, bool) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", false
	}
	found := ""
	var walk func(x any) bool
	walk = func(x any) bool {
		switch t := x.(type) {
		case string:
			for name := range configExecFunctionNames {
				if strings.Contains(t, name+"(") {
					found = name
					return true
				}
			}
		case []any:
			for _, e := range t {
				if walk(e) {
					return true
				}
			}
		case map[string]any:
			for _, e := range t {
				if walk(e) {
					return true
				}
			}
		}
		return false
	}
	return found, walk(v)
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
