package cmd

import (
	"errors"
	"maps"
	"path/filepath"
	"strings"

	"github.com/hashicorp/terraform-config-inspect/tfconfig"
)

var localModuleSourcePrefixes = []string{
	"./",
	"../",
	".\\",
	"..\\",
}

func parseTerraformLocalModuleSource(path string) ([]string, error) {
	return parseLocalModuleSources(path, map[string]bool{filepath.Clean(path): true})
}

// parseLocalModuleSources returns the globs of the local modules called from
// path, recursively. visited holds the module directories already walked, so
// a cyclic module graph (invalid Terraform, but the files can exist before
// init) ends instead of overflowing the stack.
func parseLocalModuleSources(path string, visited map[string]bool) ([]string, error) {
	// Try OpenTofu-aware parsing first. It works on a copy of visited so that
	// directories it marks before failing are still walked by the fallback.
	attempt := maps.Clone(visited)
	sources, err := parseTerraformLocalModuleSourceOpenTofu(path, attempt)
	if err == nil {
		maps.Copy(visited, attempt)
		return sources, nil
	}

	// Fallback to standard parsing
	module, diags := tfconfig.LoadModule(path)
	// modules, diags := parser.loadConfigDir(path)
	if diags.HasErrors() {
		return nil, errors.New(diags.Error())
	}

	var sourceMap = map[string]bool{}
	for _, mc := range module.ModuleCalls {
		if isLocalTerraformModuleSource(mc.Source) {
			modulePath := joinPath(path, mc.Source)
			modulePathGlob := joinPath(modulePath, "*.tf*")

			if _, exists := sourceMap[modulePathGlob]; exists {
				continue
			}
			sourceMap[modulePathGlob] = true
			if visited[modulePath] {
				continue
			}
			visited[modulePath] = true

			// find local module source recursively
			subSources, err := parseLocalModuleSources(modulePath, visited)
			if err != nil {
				return nil, err
			}

			for _, subSource := range subSources {
				sourceMap[subSource] = true
			}
		}
	}

	var resultSources = []string{}
	for source := range sourceMap {
		resultSources = append(resultSources, source)
	}

	return resultSources, nil
}

func isLocalTerraformModuleSource(raw string) bool {
	for _, prefix := range localModuleSourcePrefixes {
		if strings.HasPrefix(raw, prefix) {
			return true
		}
	}

	return false
}
