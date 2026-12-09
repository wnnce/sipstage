package version

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGet(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		info := Get()
		assert.Equal(t, "dev", info.Version)
		assert.Equal(t, runtime.Version(), info.GoVersion)
	})
	t.Run("ldflags win over build info", func(t *testing.T) {
		for p, v := range map[*string]string{&Version: "v1.2.3", &Commit: "abc123", &BuildTime: "2026-01-02T03:04:05Z"} {
			old := *p
			*p = v
			t.Cleanup(func() { *p = old })
		}
		assert.Equal(t, Info{
			Version:   "v1.2.3",
			Commit:    "abc123",
			BuildTime: "2026-01-02T03:04:05Z",
			GoVersion: runtime.Version(),
		}, Get())
	})
}
