package actions

import (
	"fmt"
	"gosrc/parser"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// NormalizeSubdir cleans and validates a monorepo subdirectory path (e.g. "server" or "apps/api").
func NormalizeSubdir(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if strings.ContainsRune(s, '\x00') {
		return "", fmt.Errorf("invalid subdirectory path: null byte")
	}

	slash := strings.ReplaceAll(s, "\\", "/")
	if strings.HasPrefix(slash, "/") || (len(slash) >= 2 && slash[1] == ':') {
		return "", fmt.Errorf("subdirectory must be relative to repository root: %s", raw)
	}

	cleaned := path.Clean(slash)
	cleaned = strings.Trim(cleaned, "/")
	if cleaned == "" || cleaned == "." {
		return "", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") {
		return "", fmt.Errorf("security violation: subdirectory escapes repository root: %s", raw)
	}
	return cleaned, nil
}

// ParseSharedPaths parses a comma/newline-separated list of shared monorepo directories.
func ParseSharedPaths(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r'
	})
	seen := make(map[string]bool)
	var out []string
	for _, p := range parts {
		norm, err := NormalizeSubdir(p)
		if err != nil {
			return nil, err
		}
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	return out, nil
}

// ResolveProjectWorkDir returns codebase/ (for normal repos) or codebase/<subdir> (for monorepos).
func ResolveProjectWorkDir(cfg *parser.Config) (string, error) {
	codebasePath := filepath.Join(cfg.ServiceDir, "codebase")
	if cfg == nil || strings.TrimSpace(cfg.Subdir) == "" {
		return codebasePath, nil
	}
	norm, err := NormalizeSubdir(cfg.Subdir)
	if err != nil {
		return "", err
	}
	if norm == "" {
		return codebasePath, nil
	}
	return safeJoinUnder(codebasePath, norm)
}

// ResolveProjectCicdFile looks up .cicd/<filename> inside workDir first, falling back to codebase/.cicd/<filename>.
func ResolveProjectCicdFile(cfg *parser.Config, filename string) (string, bool) {
	codebasePath := filepath.Join(cfg.ServiceDir, "codebase")
	workDir, err := ResolveProjectWorkDir(cfg)
	if err == nil {
		candidate := filepath.Join(workDir, ".cicd", filename)
		if _, statErr := os.Stat(candidate); statErr == nil {
			return candidate, true
		}
	}
	if workDir != codebasePath {
		fallback := filepath.Join(codebasePath, ".cicd", filename)
		if _, statErr := os.Stat(fallback); statErr == nil {
			return fallback, true
		}
	}
	return filepath.Join(workDir, ".cicd", filename), false
}

// BuildSparseCheckoutDirs returns the monorepo directories to include in git sparse-checkout cone mode.
func BuildSparseCheckoutDirs(cfg *parser.Config) ([]string, error) {
	if cfg == nil {
		return nil, nil
	}
	subdir, err := NormalizeSubdir(cfg.Subdir)
	if err != nil {
		return nil, err
	}
	if subdir == "" {
		return nil, nil
	}

	shared, err := ParseSharedPaths(cfg.SharedPaths)
	if err != nil {
		return nil, err
	}

	seen := map[string]bool{subdir: true}
	dirs := []string{subdir}
	for _, s := range shared {
		if !seen[s] {
			seen[s] = true
			dirs = append(dirs, s)
		}
	}
	// Include root .cicd directory if a monorepo shares a root .cicd hook folder
	if !seen[".cicd"] {
		dirs = append(dirs, ".cicd")
	}
	return dirs, nil
}

// ShouldDeployForChangedFiles decides whether a push webhook's changed files affect this service.
// When Subdir is empty or changedFiles is empty (e.g. truncated GitHub payload), returns true.
func ShouldDeployForChangedFiles(subdir, sharedPaths string, changedFiles []string) bool {
	normSubdir, err := NormalizeSubdir(subdir)
	if err != nil || normSubdir == "" {
		return true
	}
	if len(changedFiles) == 0 {
		return true
	}

	shared, err := ParseSharedPaths(sharedPaths)
	if err != nil {
		return true
	}

	ignoredRootDocs := map[string]bool{
		"readme.md":      true,
		"readme":         true,
		"license":        true,
		"license.md":     true,
		".gitignore":     true,
		".gitattributes": true,
	}

	for _, raw := range changedFiles {
		f := strings.TrimLeft(strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/"), "/")
		if f == "" {
			continue
		}
		// Root-level config/workspace files (no "/") affect all monorepo services
		if !strings.Contains(f, "/") {
			if !ignoredRootDocs[strings.ToLower(f)] {
				return true
			}
			continue
		}
		if f == normSubdir || strings.HasPrefix(f, normSubdir+"/") {
			return true
		}
		if f == ".cicd" || strings.HasPrefix(f, ".cicd/") {
			return true
		}
		for _, sp := range shared {
			if f == sp || strings.HasPrefix(f, sp+"/") {
				return true
			}
		}
	}
	return false
}

