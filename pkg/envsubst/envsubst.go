// Package envsubst expands ${VAR} references in configuration files, so
// secrets stay in the environment and out of the files.
package envsubst

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
)

var ref = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// Expand replaces every ${VAR} in raw with lookup(VAR). Full-line comments
// are left untouched so documentation may mention variables. A variable
// that is not set is an error, so a secret is never silently replaced with
// an empty string; every missing variable is reported at once.
func Expand(raw []byte, lookup func(string) (string, bool)) ([]byte, error) {
	var missing []error
	lines := bytes.SplitAfter(raw, []byte("\n"))
	for i, line := range lines {
		if bytes.HasPrefix(bytes.TrimSpace(line), []byte("#")) {
			continue
		}
		lines[i] = ref.ReplaceAllFunc(line, func(m []byte) []byte {
			name := string(ref.FindSubmatch(m)[1])
			v, ok := lookup(name)
			if !ok {
				missing = append(missing, fmt.Errorf("envsubst: environment variable %s is not set", name))
			}
			return []byte(v)
		})
	}
	if len(missing) > 0 {
		return nil, errors.Join(missing...)
	}
	return bytes.Join(lines, nil), nil
}
