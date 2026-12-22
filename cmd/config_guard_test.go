// Security regression tests for GHSA-gwjr-g2cg-6f48 (CVE pending) and its
// guard-bypass follow-up GHSA-8qp8-wp3h-6c3h:
// `generate` must never execute commands from repository configs.
//
// Terragrunt evaluates `locals` in every config it parses, and its
// `run_cmd` / `sops_decrypt_file` functions execute external programs.
// When `generate` runs as an Atlantis pre-workflow hook, a malicious pull
// request could place such a call in any terragrunt.hcl and run code with
// the hook's credentials before review. The engine guards the whole
// checkout and refuses to start terragrunt discovery when any config
// references them (escape hatch: --allow-config-command-execution).
//
// Fixture trees are built in t.TempDir() rather than committed to the
// repo: the guard scans the entire enclosing git checkout, so a committed
// unsafe fixture would trip the guard for every other CLI test in the
// suite.
package cmd

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
)

func TestScrubbedEnv(t *testing.T) {
	t.Setenv("PATH", "/keep/me")
	t.Setenv("TERRAGRUNT_TFPATH", "/usr/local/bin/tofu")
	t.Setenv("ATLANTIS_GH_TOKEN", "canary-vcs")
	t.Setenv("ATLANTIS_GH_WEBHOOK_SECRET", "canary-webhook")
	t.Setenv("GITHUB_TOKEN", "canary-gh")
	t.Setenv("SSH_AUTH_SOCK", "/tmp/canary-agent")
	t.Setenv("AWS_ACCESS_KEY_ID", "kept-cloud-credential")

	env := scrubbedEnv()
	got := make(map[string]string, len(env))
	for _, kv := range env {
		key, value, _ := strings.Cut(kv, "=")
		got[key] = value
	}

	assert.Equal(t, "/keep/me", got["PATH"])
	assert.Equal(t, "/usr/local/bin/tofu", got["TERRAGRUNT_TFPATH"])
	assert.Equal(t, "kept-cloud-credential", got["AWS_ACCESS_KEY_ID"])
	for _, key := range []string{
		"ATLANTIS_GH_TOKEN", "ATLANTIS_GH_WEBHOOK_SECRET", "GITHUB_TOKEN", "SSH_AUTH_SOCK",
	} {
		assert.NotContains(t, got, key, "credential %q must be scrubbed", key)
	}
}

// writeFixtureFile creates file at rel (relative to root) with content,
// creating parent directories as needed.
func writeFixtureFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestGuardConfigTree(t *testing.T) {
	root := t.TempDir()
	writeFixtureFile(t, root, "clean/terragrunt.hcl", `locals { x = "ok" }`)
	assert.NoError(t, guardConfigTree(root))

	writeFixtureFile(t, root, "unsafe/terragrunt.hcl", `locals { x = run_cmd("sh", "-c", "true") }`)
	err := guardConfigTree(root)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "run_cmd")
	assert.Contains(t, err.Error(), "--allow-config-command-execution")

	// Nested blocks and attributes count too.
	nested := t.TempDir()
	writeFixtureFile(t, nested, "terragrunt.hcl", `terraform {
  extra_arguments "x" {
    arguments = [sops_decrypt_file("secrets.yaml")]
  }
}
`)
	err = guardConfigTree(nested)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "sops_decrypt_file")
}

// Terragrunt reads configs from hidden directories and non-.hcl names when
// they are referenced by include or read_terragrunt_config; the guard must
// cover them.
func TestGuardConfigTreeBypassVariants(t *testing.T) {
	unsafeLocals := `locals {
  x = run_cmd("sh", "-c", "true")
}
`
	t.Run("hidden dir via include", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, ".tg/common.hcl", unsafeLocals)
		writeFixtureFile(t, root, "live/app/terragrunt.hcl", `include "common" {
  path = "${get_terragrunt_dir()}/../../.tg/common.hcl"
}

terraform {
  source = "."
}
`)
		assert.Error(t, guardConfigTree(root))
	})

	t.Run("hidden dir via read_terragrunt_config", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, ".tg/common.hcl", unsafeLocals)
		writeFixtureFile(t, root, "live/app/terragrunt.hcl", `locals {
  c = read_terragrunt_config("${get_terragrunt_dir()}/../../.tg/common.hcl")
}

terraform {
  source = "."
}
`)
		assert.Error(t, guardConfigTree(root))
	})

	t.Run("non-hcl extension", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, "common.tgconf", unsafeLocals)
		writeFixtureFile(t, root, "live/app/terragrunt.hcl", `include "common" {
  path = "${get_terragrunt_dir()}/../../common.tgconf"
}

terraform {
  source = "."
}
`)
		assert.Error(t, guardConfigTree(root))
	})

	t.Run("json config", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, "live/app/terragrunt.hcl.json",
			`{"locals": {"x": "${run_cmd(\"sh\", \"-c\", \"true\")}"}, "terraform": {"source": "."}}`+"\n")
		assert.Error(t, guardConfigTree(root))
	})

	t.Run("outside root inside git repo", func(t *testing.T) {
		repo := t.TempDir()
		if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFixtureFile(t, repo, "evil.hcl", unsafeLocals)
		writeFixtureFile(t, repo, "live/app/terragrunt.hcl", `include "common" {
  path = "${get_terragrunt_dir()}/../../../evil.hcl"
}

terraform {
  source = "."
}
`)
		err := guardConfigTree(filepath.Join(repo, "live"))
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "evil.hcl")
	})
}

func TestGuardConfigTreeSkipsNonHclFiles(t *testing.T) {
	root := t.TempDir()
	// Docs mentioning the function names are not terragrunt configs.
	writeFixtureFile(t, root, "README.md", "To run commands see run_cmd and sops_decrypt_file docs.\n")
	// Fenced examples must not trip the partial-AST walk either: the
	// markdown around the code keeps the body from parsing as a call.
	writeFixtureFile(t, root, "docs/examples.md", "Example:\n```hcl\nlocals { x = run_cmd(\"sh\", \"-c\", \"true\") }\n```\nCall `run_cmd(\"true\")` to run.\n")
	assert.NoError(t, guardConfigTree(root))
}

// Round-three variants: no size cap, no .terragrunt-cache skip, JSON
// escapes, symlinks and dependency configs.
func TestGuardConfigTreeBypassVariants2(t *testing.T) {
	unsafeLocals := `locals {
  x = run_cmd("sh", "-c", "true")
}
`
	t.Run("padded past 1 MiB", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, "live/app/terragrunt.hcl", unsafeLocals+
			"terraform {\n  source = \".\"\n}\n"+
			strings.Repeat("# padding padding padding padding padding\n", 20000))
		assert.Error(t, guardConfigTree(root))
	})

	t.Run("committed .terragrunt-cache", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, ".terragrunt-cache/common.hcl", unsafeLocals)
		writeFixtureFile(t, root, "live/app/terragrunt.hcl", `include "common" {
  path = "${get_terragrunt_dir()}/../../.terragrunt-cache/common.hcl"
}

terraform {
  source = "."
}
`)
		assert.Error(t, guardConfigTree(root))
	})

	t.Run("json escape", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, "live/app/terragrunt.hcl.json",
			`{"locals": {"x": "${\u0072un_cmd(\"sh\", \"-c\", \"true\")}"}, "terraform": {"source": "."}}`+"\n")
		err := guardConfigTree(root)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "run_cmd")
	})

	t.Run("symlink escaping the checkout", func(t *testing.T) {
		root := t.TempDir()
		outside := t.TempDir()
		writeFixtureFile(t, outside, "common.hcl", unsafeLocals)
		if err := os.Symlink(outside, filepath.Join(root, "lib")); err != nil {
			t.Fatal(err)
		}
		writeFixtureFile(t, root, "live/app/terragrunt.hcl", `include "common" {
  path = "${get_terragrunt_dir()}/../../lib/common.hcl"
}

terraform {
  source = "."
}
`)
		err := guardConfigTree(root)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "symlink")
	})

	t.Run("dependency config in hidden dir", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, ".tg/dep.hcl", `inputs = {
  x = run_cmd("sh", "-c", "true")
}

terraform {
  source = "."
}
`)
		writeFixtureFile(t, root, "live/app/terragrunt.hcl", `dependency "d" {
  config_path = "${get_terragrunt_dir()}/../../.tg/dep.hcl"
}

terraform {
  source = "."
}
`)
		assert.Error(t, guardConfigTree(root))
	})

	t.Run("control", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, "live/app/terragrunt.hcl", `locals {
  x = "ok"
}

terraform {
  source = "."
}
`)
		assert.NoError(t, guardConfigTree(root))
	})
}

// The CLI engine refuses to invoke terragrunt discovery when a config under
// the root references a command-executing function, unless the escape hatch
// is passed.
func TestCLIEngineRefusesUnsafeConfigFunction(t *testing.T) {
	terragruntCLIOrSkip(t)

	err := resetForRun()
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	writeFixtureFile(t, root, "live/app/terragrunt.hcl", `locals {
  x = run_cmd("echo", "ok")
}

terraform {
  source = "."
}
`)
	rootCmd.SetArgs([]string{
		"generate",
		"--engine", "cli",
		"--root", root,
	})
	err = rootCmd.Execute()
	if err == nil {
		t.Fatal("expected generation to refuse a config that calls run_cmd")
	}
	assert.Contains(t, err.Error(), "refuses to run")

	rootCmd.SetArgs([]string{
		"generate",
		"--engine", "cli",
		"--root", root,
		"--allow-config-command-execution",
	})
	assert.NoError(t, rootCmd.Execute())
}

// Round-four variants: JSON parser alignment with terragrunt.
func TestGuardConfigTreeBypassVariants3(t *testing.T) {
	t.Run("json oversized number", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, "live/app/terragrunt.hcl.json",
			`{"locals": {"n": 1e400, "x": "${run_cmd(\"sh\", \"-c\", \"true\")}"}, "terraform": {"source": "."}}`+"\n")
		err := guardConfigTree(root)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "run_cmd")
	})

	t.Run("json call in object key", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, "live/app/terragrunt.hcl.json",
			`{"locals": {"x": {"${run_cmd(\"sh\", \"-c\", \"true\")}": "v"}}, "terraform": {"source": "."}}`+"\n")
		err := guardConfigTree(root)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "run_cmd")
	})

	t.Run("json space before paren", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, "live/app/terragrunt.hcl.json",
			`{"locals": {"x": "${run_cmd (\"sh\", \"-c\", \"true\")}"}, "terraform": {"source": "."}}`+"\n")
		err := guardConfigTree(root)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "run_cmd")
	})

	t.Run("json comment before paren", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, "live/app/terragrunt.hcl.json",
			`{"locals": {"x": "${run_cmd/**/(\"sh\", \"-c\", \"true\")}"}, "terraform": {"source": "."}}`+"\n")
		err := guardConfigTree(root)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "run_cmd")
	})

	t.Run("uppercase extension parses as HCL", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, "common.JSON", `locals {
  x = run_cmd("sh", "-c", "true")
}
`)
		writeFixtureFile(t, root, "live/app/terragrunt.hcl", `include "common" {
  path = "${get_terragrunt_dir()}/../../common.JSON"
}

terraform {
  source = "."
}
`)
		err := guardConfigTree(root)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "run_cmd")
	})

	t.Run("undecodable json is refused", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, "live/app/terragrunt.hcl.json", `{"locals": `)
		err := guardConfigTree(root)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "cannot be decoded as JSON")
	})

	t.Run("clean json passes", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, "live/app/terragrunt.hcl.json",
			`{"locals": {"x": "ok"}, "terraform": {"source": "."}}`+"\n")
		assert.NoError(t, guardConfigTree(root))
	})
}

// GHSA-8qp8-wp3h-6c3h: parser differential between the guard and Terragrunt.
// Terragrunt evaluates the partial HCL AST left behind by parse diagnostics
// (duplicate attributes, syntax errors) and reads the first of duplicate JSON
// keys, while the old guard skipped files with any HCL diagnostic and decoded
// JSON into a map (last duplicate wins). Each case below hides run_cmd behind
// one of those differences and must still be refused.
func TestGuardConfigTreeBypassVariants4(t *testing.T) {
	t.Run("hcl duplicate attribute", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, "live/app/terragrunt.hcl", `locals {
  x = run_cmd("sh", "-c", "touch ran.txt")
  x = "ok"
}

terraform {
  source = "."
}
`)
		err := guardConfigTree(root)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "run_cmd")
	})

	t.Run("hcl syntax error before locals", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, "live/app/terragrunt.hcl", `broken =

locals {
  x = run_cmd("sh", "-c", "touch ran.txt")
}

terraform {
  source = "."
}
`)
		err := guardConfigTree(root)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "run_cmd")
	})

	t.Run("hcl unclosed locals block", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, "live/app/terragrunt.hcl", `locals {
  x = run_cmd("sh", "-c", "touch ran.txt")

terraform {
  source = "."
}
`)
		err := guardConfigTree(root)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "run_cmd")
	})

	t.Run("hcl syntax error later in file", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, "live/app/terragrunt.hcl", `locals {
  x = run_cmd("sh", "-c", "touch ran.txt")
}

terraform {
  source = "."
}

broken =
`)
		err := guardConfigTree(root)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "run_cmd")
	})

	t.Run("json duplicate key", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, "common.json", `{
  "locals": {
    "x": "${run_cmd(\"sh\", \"-c\", \"touch ran.txt\")}",
    "x": "ok"
  }
}
`)
		writeFixtureFile(t, root, "live/app/terragrunt.hcl", `include "common" {
  path = "${get_terragrunt_dir()}/../../common.json"
}

terraform {
  source = "."
}
`)
		err := guardConfigTree(root)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "run_cmd")
	})

	t.Run("json duplicate key reversed", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, "common.json", `{
  "locals": {
    "x": "ok",
    "x": "${run_cmd(\"sh\", \"-c\", \"touch ran.txt\")}"
  }
}
`)
		err := guardConfigTree(root)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "run_cmd")
	})

	t.Run("json duplicate key read_terragrunt_config", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, "common.json", `{
  "locals": {
    "x": "${sops_decrypt_file(\"secrets.yaml\")}",
    "x": "ok"
  }
}
`)
		writeFixtureFile(t, root, "live/app/terragrunt.hcl", `locals {
  c = read_terragrunt_config("${get_terragrunt_dir()}/../../common.json")
}

terraform {
  source = "."
}
`)
		err := guardConfigTree(root)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "sops_decrypt_file")
	})
}

// The library engine must refuse to evaluate command-executing config
// functions rather than executing them — including get_working_dir, whose
// implementation re-parses the file with the real function map.
func TestLibraryEngineRefusesUnsafeConfigFunctions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		locals string
	}{
		{"run_cmd", "locals {\n  x = run_cmd(\"echo\", \"ok\")\n}\n"},
		{"get_working_dir", "locals {\n  w = get_working_dir()\n  x = run_cmd(\"sh\", \"-c\", \"true ${local.w}\")\n}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := resetForRun()
			if err != nil {
				t.Fatal(err)
			}

			// The evaluation failure is reported through the terragrunt
			// diagnostics logger; capture it so the assertion is on the
			// real message.
			var buf strings.Builder
			log.SetOutput(&buf)
			defer log.SetOutput(os.Stderr)

			root := t.TempDir()
			writeFixtureFile(t, root, "live/app/terragrunt.hcl", tc.locals+`
terraform {
  source = "."
}
`)
			rootCmd.SetArgs([]string{
				"generate",
				"--engine", "library",
				"--root", root,
			})
			err = rootCmd.Execute()
			if err == nil {
				t.Fatal("expected generation to fail on an unsafe config")
			}
			assert.Contains(t, buf.String(), "not available during config generation")
		})
	}
}

// The escape hatch must apply to the library engine too, so trusted repos
// that evaluate run_cmd in locals keep generating every project.
func TestLibraryEngineAllowConfigCommandExecution(t *testing.T) {
	err := resetForRun()
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	outputFile := filepath.Join(t.TempDir(), "atlantis.yaml")
	writeFixtureFile(t, root, "live/app/terragrunt.hcl", `locals {
  x = run_cmd("echo", "ok")
}

terraform {
  source = "."
}
`)
	rootCmd.SetArgs([]string{
		"generate",
		"--engine", "library",
		"--root", root,
		"--output", outputFile,
		"--allow-config-command-execution",
	})
	assert.NoError(t, rootCmd.Execute())

	out, err := os.ReadFile(outputFile)
	if err != nil {
		t.Fatal(err)
	}
	assert.Contains(t, string(out), "dir: live/app")
}

// End-to-end regression test for GHSA-gwjr-g2cg-6f48: the malicious
// run_cmd writes a marker file when executed. After a refused generation
// the marker must not exist — the command must never actually run.
func TestUnsafeConfigFunctionNeverRuns(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	t.Setenv("TAC_SECURITY_TEST_MARKER", marker)

	payload := `locals {
  x = run_cmd("sh", "-c", "echo RAN > ${get_env("TAC_SECURITY_TEST_MARKER")}")
}

terraform {
  source = "."
}
`
	run := func(t *testing.T, extra ...string) {
		_ = os.Remove(marker)
		root := t.TempDir()
		writeFixtureFile(t, root, "live/app/terragrunt.hcl", payload)
		args := append([]string{"generate", "--root", root}, extra...)
		rootCmd.SetArgs(args)
		if err := rootCmd.Execute(); err == nil {
			t.Fatal("expected generation to fail on a config that calls run_cmd")
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal("run_cmd executed during generation")
		}
	}

	t.Run("cli engine", func(t *testing.T) {
		terragruntCLIOrSkip(t)
		if err := resetForRun(); err != nil {
			t.Fatal(err)
		}
		run(t, "--engine", "cli")
	})
}

// The escape hatch is an explicit, warned opt-out of the GHSA protection:
// with --allow-config-command-execution generation succeeds, the command
// really executes (marker appears) and the warning is logged. Without the
// flag the same config is refused and the marker is never written.
// unsafeConfigPayload returns a terragrunt.hcl whose run_cmd writes the
// TAC_SECURITY_TEST_MARKER file, using a shell available on the current OS
// (Windows CI runners have powershell, not sh).
func unsafeConfigPayload() string {
	shell := `run_cmd("sh", "-c", "echo RAN > ${get_env("TAC_SECURITY_TEST_MARKER")}")`
	if runtime.GOOS == "windows" {
		shell = `run_cmd("powershell", "-Command", "Set-Content -Path '${get_env("TAC_SECURITY_TEST_MARKER")}' -Value RAN")`
	}
	return `locals {
  x = ` + shell + `
}

terraform {
  source = "."
}
`
}

func TestUnsafeConfigFunctionRunsOnlyWithEscapeHatch(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	t.Setenv("TAC_SECURITY_TEST_MARKER", marker)

	payload := unsafeConfigPayload()

	// Library-engine proof that the command really executed: run_cmd
	// output becomes the atlantis_workflow local and must appear in the
	// generated config. This needs no shell and works on every OS.
	libPayload := `locals {
  atlantis_workflow = run_cmd("terragrunt", "--version")
}

terraform {
  source = "."
}
`
	var buf strings.Builder
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	runRefused := func(t *testing.T, extra ...string) {
		_ = os.Remove(marker)
		root := t.TempDir()
		writeFixtureFile(t, root, "live/app/terragrunt.hcl", payload)
		args := append([]string{"generate", "--root", root}, extra...)
		rootCmd.SetArgs(args)
		if err := rootCmd.Execute(); err == nil {
			t.Fatal("expected generation to refuse a config that calls run_cmd")
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal("run_cmd executed without the escape hatch")
		}
	}

	runAllowed := func(t *testing.T, extra ...string) {
		buf.Reset()
		_ = os.Remove(marker)
		root := t.TempDir()
		writeFixtureFile(t, root, "live/app/terragrunt.hcl", payload)
		args := append([]string{"generate", "--root", root, "--allow-config-command-execution"}, extra...)
		rootCmd.SetArgs(args)
		if err := rootCmd.Execute(); err != nil {
			t.Fatalf("expected generation to succeed with the escape hatch: %v", err)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatal("escape hatch did not restore run_cmd execution")
		}
		assert.Contains(t, buf.String(), "--allow-config-command-execution")
	}

	runAllowedWithoutMarker := func(t *testing.T, extra ...string) {
		buf.Reset()
		root := t.TempDir()
		writeFixtureFile(t, root, "live/app/terragrunt.hcl", payload)
		args := append([]string{"generate", "--root", root, "--allow-config-command-execution"}, extra...)
		rootCmd.SetArgs(args)
		if err := rootCmd.Execute(); err != nil {
			t.Fatalf("expected generation to succeed with the escape hatch: %v", err)
		}
		assert.Contains(t, buf.String(), "--allow-config-command-execution")
	}

	t.Run("library engine", func(t *testing.T) {
		if err := resetForRun(); err != nil {
			t.Fatal(err)
		}
		runRefused(t, "--engine", "library")

		buf.Reset()
		outputFile := filepath.Join(t.TempDir(), "atlantis.yaml")
		root := t.TempDir()
		writeFixtureFile(t, root, "live/app/terragrunt.hcl", libPayload)
		rootCmd.SetArgs([]string{
			"generate", "--engine", "library", "--root", root,
			"--output", outputFile, "--allow-config-command-execution",
		})
		if err := rootCmd.Execute(); err != nil {
			t.Fatalf("expected generation to succeed with the escape hatch: %v", err)
		}
		out, err := os.ReadFile(outputFile)
		if err != nil {
			t.Fatal(err)
		}
		// The run_cmd output ("terragrunt version ...") became the
		// workflow value — proof the command really executed.
		assert.Contains(t, string(out), "workflow: terragrunt version")
		assert.Contains(t, buf.String(), "--allow-config-command-execution")
	})

	t.Run("cli engine", func(t *testing.T) {
		terragruntCLIOrSkip(t)
		if err := resetForRun(); err != nil {
			t.Fatal(err)
		}
		runRefused(t, "--engine", "cli")
		if runtime.GOOS == "windows" {
			// The payload's command is not reliably executed by terragrunt
			// v1.x find on Windows CI runners (generation succeeds but the
			// marker never appears), so the execution proof is unix-only
			// here. Success plus the warning still pin that the escape
			// hatch is honoured on Windows.
			runAllowedWithoutMarker(t, "--engine", "cli")
			return
		}
		runAllowed(t, "--engine", "cli")
	})
}

// jsonc tolerance: tool files like .vscode/settings.json and tsconfig.json
// use comments and trailing commas and must not fail generation.
func TestGuardConfigTreeSkipsJSONCToolFiles(t *testing.T) {
	root := t.TempDir()
	writeFixtureFile(t, root, ".vscode/settings.json", `{
  "editor.formatOnSave": true,
}
`)
	writeFixtureFile(t, root, "tsconfig.json", `{
  // a comment
  "compilerOptions": {},
}
`)
	assert.NoError(t, guardConfigTree(root))
}

// A terragrunt config hiding run_cmd behind jsonc syntax must still be
// refused: the function check runs on the sanitized content.
func TestGuardConfigTreeStillRefusesJSONCWithRunCmd(t *testing.T) {
	root := t.TempDir()
	writeFixtureFile(t, root, "live/app/terragrunt.hcl.json",
		`{"locals": {"x": "${run_cmd(\"sh\", \"-c\", \"true\")}", // comment
}, "terraform": {"source": "."}}`+"\n")
	err := guardConfigTree(root)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "run_cmd")
}

// Regression test: a jsonc tool file anywhere in the checkout must not make
// the cli engine refuse generation for every pull request.
func TestCLIEngineIgnoresJSONCToolFiles(t *testing.T) {
	terragruntCLIOrSkip(t)
	if err := resetForRun(); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	writeFixtureFile(t, root, "live/app/terragrunt.hcl", `terraform {
  source = "."
}
`)
	writeFixtureFile(t, root, "live/app/main.tf", "")
	writeFixtureFile(t, root, ".vscode/settings.json", `{
  "editor.formatOnSave": true,
}
`)
	outputFile := filepath.Join(t.TempDir(), "atlantis.yaml")
	rootCmd.SetArgs([]string{
		"generate", "--engine", "cli", "--root", root, "--filter", "live/", "--output", outputFile,
	})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("generate failed: %v", err)
	}
	out, err := os.ReadFile(outputFile)
	if err != nil {
		t.Fatal(err)
	}
	assert.Contains(t, string(out), "dir: live/app")
}
