package cmd

import (
	"path/filepath"
	"strings"
)

// filterWhenModifiedExcludes drops autoplan patterns whose repo-relative form
// matches any --when-modified-exclude-paths glob. Patterns are relative to the
// project directory; excludes are repo-relative (relative to --root), like
// the globs users write in the flag.
func filterWhenModifiedExcludes(projectDir string, patterns []string, excludeGlobs []string) []string {
	if len(excludeGlobs) == 0 || len(patterns) == 0 {
		return patterns
	}

	projectDir = filepath.ToSlash(filepath.Clean(projectDir))
	if projectDir == "." {
		projectDir = ""
	}

	filtered := make([]string, 0, len(patterns))
	for _, pattern := range patterns {
		if pattern == "" {
			continue
		}
		repoRelative := repoRelativeWhenModifiedPattern(projectDir, pattern)
		if whenModifiedPatternExcluded(repoRelative, excludeGlobs) {
			continue
		}
		filtered = append(filtered, pattern)
	}
	return filtered
}

// repoRelativeWhenModifiedPattern re-expresses a when_modified pattern
// (relative to the project directory) relative to the repo root, so it can be
// matched against the exclude globs.
func repoRelativeWhenModifiedPattern(projectDir, pattern string) string {
	pattern = filepath.ToSlash(pattern)
	var joined string
	if projectDir == "" {
		joined = filepath.Clean(pattern)
	} else {
		joined = filepath.Clean(filepath.Join(projectDir, pattern))
	}
	return filepath.ToSlash(joined)
}

func whenModifiedPatternExcluded(repoRelative string, excludeGlobs []string) bool {
	repoRelative = filepath.ToSlash(repoRelative)
	for _, exclude := range excludeGlobs {
		exclude = filepath.ToSlash(strings.TrimSpace(exclude))
		if exclude == "" {
			continue
		}
		if excludePatternMatches(repoRelative, exclude) {
			return true
		}
	}
	return false
}

// excludePatternMatches reports whether path matches the exclude glob.
// "**" globs match the whole subtree of their prefix; everything else uses
// filepath.Match semantics on the repo-relative path.
func excludePatternMatches(path, exclude string) bool {
	if strings.Contains(exclude, "**") {
		prefix := strings.TrimSuffix(exclude, "**")
		prefix = strings.TrimSuffix(prefix, "/")
		if prefix == "" {
			return true
		}
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	matched, err := filepath.Match(exclude, path)
	if err == nil && matched {
		return true
	}
	return false
}
