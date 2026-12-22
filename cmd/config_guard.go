package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
// restores the previous behaviour in both engines for repositories that need it.
var configExecFunctionNames = map[string]bool{
	"run_cmd":           true,
	"sops_decrypt_file": true,
}

const allowConfigCommandExecutionWarning = "--allow-config-command-execution: repository config code runs with this process's credentials and can read its environment (e.g. via /proc/<pid>/environ); use only on trusted repositories"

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

		// Terragrunt treats exactly ".json" (case-sensitive) as JSON config;
		// anything else — including common.JSON — parses as native HCL.
		if filepath.Ext(d.Name()) == ".json" {
			if _, jReason := jsonConfigExecutesCommands([]byte(raw), path); jReason != "" {
				offender = path
				reason = jReason
				return errUnsafeConfigFunction
			}
			return nil
		}

		// HCL parses regardless of file extension, so configs hidden behind
		// odd names (common.tgconf, files in .tg/, ...) are still caught by
		// the AST check. Files that are not HCL (docs, scripts) produce no
		// matching expressions and are skipped. Function names cannot be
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
		file, _ := hclsyntax.ParseConfig([]byte(raw), path, hcl.InitialPos)
		if file == nil || file.Body == nil {
			return nil
		}
		// Do not skip files with parse diagnostics. Terragrunt still
		// evaluates the partial AST HCL recovers (for example a duplicate
		// attribute or a syntax error later in the file), so the guard must
		// inspect that same partial body or the call hides behind the
		// diagnostic (GHSA-8qp8-wp3h-6c3h).
		if body, ok := file.Body.(*hclsyntax.Body); ok {
			if called := hclBodyExecutesCommands(body); called != "" {
				offender = path
				reason = fmt.Sprintf("calls %q", called)
				return errUnsafeConfigFunction
			}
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

// stripJSONC removes // and /* */ comments from JSON so editor-style files
// (tsconfig.json, .vscode/settings.json, ...) decode. Strings are respected:
// comment markers inside strings are preserved verbatim.
func stripJSONC(raw []byte) []byte {
	out := make([]byte, 0, len(raw))
	inString := false
	escaped := false
	lineComment := false
	blockComment := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if lineComment {
			if c == '\n' {
				lineComment = false
				out = append(out, c)
			}
			continue
		}
		if blockComment {
			if c == '*' && i+1 < len(raw) && raw[i+1] == '/' {
				blockComment = false
				i++
			}
			continue
		}
		if inString {
			out = append(out, c)
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
			out = append(out, c)
		case '/':
			if i+1 < len(raw) && raw[i+1] == '/' {
				lineComment = true
				i++
				continue
			}
			if i+1 < len(raw) && raw[i+1] == '*' {
				blockComment = true
				i++
				continue
			}
			out = append(out, c)
		default:
			out = append(out, c)
		}
	}
	return out
}

// removeTrailingCommas drops a comma that is the last non-whitespace token
// before } or ], outside strings.
func removeTrailingCommas(raw []byte) []byte {
	out := make([]byte, 0, len(raw))
	inString := false
	escaped := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inString {
			out = append(out, c)
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			out = append(out, c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(raw) && (raw[j] == ' ' || raw[j] == '\t' || raw[j] == '\n' || raw[j] == '\r') {
				j++
			}
			if j < len(raw) && (raw[j] == '}' || raw[j] == ']') {
				continue // drop the trailing comma
			}
		}
		out = append(out, c)
	}
	return out
}

// jsonConfigExecutesCommands reports whether any object key or string value
// in a JSON config references a command-executing config function, and which
// one. Keys and values are parsed as HCL templates — HCL evaluates both, and
// template syntax tolerates whitespace and comments that substring checks
// would miss. Decoding uses UseNumber so oversized numbers (which HCL JSON
// reads fine) don't abort the decode; a file that does not decode at all is
// refused, since HCL may still be able to read it.
//
// The JSON is walked as a token stream rather than decoded into a map: a
// map keeps only one value for duplicate keys (Go's encoding/json keeps the
// last, HCL's JSON parser keeps the first), so a config could put run_cmd
// under the first occurrence and a harmless value under the second. Every
// string token — key or value — is checked, so no duplicate can hide a call
// (GHSA-8qp8-wp3h-6c3h).
func jsonConfigExecutesCommands(raw []byte, path string) (string, string) {
	// Tolerate jsonc (comments, trailing commas) like the tools that produce
	// .vscode/settings.json and tsconfig.json, then decode with UseNumber so
	// oversized numbers (which HCL JSON reads fine) don't abort the decode. A
	// file that still does not decode is refused, since HCL may still be able
	// to read it.
	clean := removeTrailingCommas(stripJSONC(raw))
	dec := json.NewDecoder(bytes.NewReader(clean))
	dec.UseNumber()
	sawToken := false
	depth := 0
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", "cannot be decoded as JSON"
		}
		sawToken = true
		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth < 0 {
					return "", "cannot be decoded as JSON"
				}
			}
			continue
		}
		s, ok := tok.(string)
		if !ok {
			continue
		}
		expr, diags := hclsyntax.ParseTemplate([]byte(s), path, hcl.InitialPos)
		if diags.HasErrors() {
			continue
		}
		if name := exprExecutesCommands(expr); name != "" {
			return name, fmt.Sprintf("calls %q", name)
		}
	}
	if !sawToken || depth != 0 {
		// Preserve the fail-closed behaviour for empty, comment-only or
		// truncated files (json.Decoder.Token reports io.EOF for a truncated
		// object instead of an error, so track container depth).
		return "", "cannot be decoded as JSON"
	}
	return "", ""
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
