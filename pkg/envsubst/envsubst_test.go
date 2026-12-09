package envsubst

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func env(vars map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := vars[k]; return v, ok }
}

func TestExpand(t *testing.T) {
	out, err := Expand([]byte("# uses ${UNSET}\ntoken: ${TOKEN}\nurl: ${A}-${A}\n"), env(map[string]string{"TOKEN": "s3cret", "A": "x"}))
	require.NoError(t, err)
	assert.Equal(t, "# uses ${UNSET}\ntoken: s3cret\nurl: x-x\n", string(out))
}

func TestExpandReportsEveryMissingVariable(t *testing.T) {
	_, err := Expand([]byte("a: ${ONE}\nb: ${TWO}\n"), env(nil))
	require.Error(t, err)
	assert.ErrorContains(t, err, "ONE")
	assert.ErrorContains(t, err, "TWO")
}
