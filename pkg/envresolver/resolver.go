// Package envresolver expands ${VAR} and ${VAR:-default} placeholders in
// configuration strings using environment variable lookups. It intentionally
// does not support the bare $VAR form: config files often contain literal
// dollar signs (shell scripts, cost strings, regex), and requiring braces
// eliminates ambiguity without meaningful ergonomic cost.
package envresolver

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// tokenPattern matches ${VAR} and ${VAR:-default}. No nesting, no bare $VAR.
var tokenPattern = regexp.MustCompile(`\$\{([^}]+)\}`)

// Expand replaces every ${VAR} and ${VAR:-default} placeholder in s with its
// resolved value. An unset variable with no default resolves to the empty
// string. Expand never returns an error; use ExpandStrict when a missing
// variable must be fatal.
func Expand(s string) string {
	if s == "" || !strings.Contains(s, "${") {
		return s
	}

	return tokenPattern.ReplaceAllStringFunc(s, func(token string) string {
		expr := token[2 : len(token)-1] // strip ${ and }
		name, fallback, hasFallback := strings.Cut(expr, ":-")

		v, set := os.LookupEnv(name)
		// POSIX :- semantics: use default when the variable is unset OR empty.
		// An explicitly set but empty variable still triggers the default, matching
		// shell behaviour and making empty-string auth values detectable downstream.
		if set && v != "" {
			return v
		}
		if hasFallback {
			return fallback
		}
		return ""
	})
}

// ExpandStrict is like Expand but returns an error when a placeholder has no
// environment value and no default. The error does not name the variable: it may
// be a secret that somebody put between the braces.
func ExpandStrict(s string) (string, error) {
	if s == "" || !strings.Contains(s, "${") {
		return s, nil
	}

	missing := false

	expanded := tokenPattern.ReplaceAllStringFunc(s, func(token string) string {
		expr := token[2 : len(token)-1]
		name, fallback, hasFallback := strings.Cut(expr, ":-")

		v, set := os.LookupEnv(name)
		// POSIX :- semantics: empty triggers default just like unset.
		if set && v != "" {
			return v
		}
		if hasFallback {
			return fallback
		}
		// Only report as missing when the variable is genuinely unset;
		// an explicit empty value is a valid (if unusual) operator choice
		// and is handled by the downstream empty-token validation.
		if !set {
			missing = true
		}
		return ""
	})

	if missing {
		return "", errors.New("it needs an environment variable that is not set")
	}

	return expanded, nil
}

// ExpandWithFile resolves a config value that may come from either a literal
// string or a file path (the _file sibling-field convention). Callers pass the
// literal value and the file path; exactly one must be non-empty.
//
// When fileValue is set, the file is read and its contents are returned with
// leading/trailing whitespace trimmed. This mirrors the Docker Secrets / k8s
// mounted-secret pattern where a file holds a single secret value.
//
// Both values being non-empty is a configuration error the operator must fix
// before the process starts. This function fails fast so the mistake surfaces
// immediately rather than silently preferring one source.
func ExpandWithFile(value, fileValue string) (string, error) {
	hasValue := value != ""
	hasFile := fileValue != ""

	if hasValue && hasFile {
		return "", errors.New("both value and value_file are set; use exactly one")
	}

	if hasFile {
		raw, err := os.ReadFile(fileValue)
		if err != nil {
			return "", fileError(fileValue, err)
		}
		return strings.TrimSpace(string(raw)), nil
	}

	// Plain value path: still expand any ${VAR} placeholders inside it.
	return Expand(value), nil
}

// fileError names the file only if its directory exists. Anything else may be a
// secret that somebody put where the path belongs.
func fileError(path string, err error) error {
	if wrong, ok := errors.AsType[*os.PathError](err); ok {
		err = wrong.Err // without the path
	}
	dir := filepath.Dir(path)
	if info, statErr := os.Stat(dir); dir == "." || dir == filepath.Dir(dir) || statErr != nil || !info.IsDir() {
		return fmt.Errorf("reading secret file: %w (its path is not shown, because it is in no existing directory)", err)
	}
	return fmt.Errorf("reading secret file %q: %w", path, err)
}
