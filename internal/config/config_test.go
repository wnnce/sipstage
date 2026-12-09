package config

import (
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func env(vars map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := vars[k]; return v, ok }
}

// minimal is the smallest valid document.
const minimal = `
region: ${REGION}
media: {public_ip: 203.0.113.10}
sip:
  public_ip: 203.0.113.10
`

func TestParseAppliesDefaultsAndOverrides(t *testing.T) {
	cfg, err := Parse([]byte(`
region: ${REGION}
media: {public_ip: 203.0.113.10}
sip:
  public_ip: 203.0.113.10
  allowed_sources: [198.51.100.187/32, 10.0.0.0/8]
numbers:
  prefix: "8"
  default_ttl: 90s
api:
  tokens:
    - {token: "${PROBE_TOKEN}", owner: probe, numbers: ["8*"]}
`), env(map[string]string{"REGION": "cn-north", "PROBE_TOKEN": "0123456789abcdef0123"}))
	require.NoError(t, err)
	assert.Equal(t, "cn-north", cfg.Region)
	assert.Equal(t, "8", cfg.Numbers.Prefix)
	assert.Equal(t, 90*time.Second, cfg.Numbers.DefaultTTL)
	assert.Equal(t, []netip.Prefix{netip.MustParsePrefix("198.51.100.187/32"), netip.MustParsePrefix("10.0.0.0/8")}, cfg.SIP.AllowedSources)
	assert.Equal(t, "probe", cfg.API.Tokens[0].Owner)

	// Defaults.
	assert.Equal(t, 10, cfg.Numbers.Digits)
	assert.Equal(t, ":9090", cfg.Admin.Listen)
	assert.Equal(t, "INFO", cfg.Log.Level)
	require.Len(t, cfg.SIP.Transports, 1)
	assert.Equal(t, "udp", cfg.SIP.Transports[0].Transport)
	assert.Equal(t, "0.0.0.0:5060", cfg.SIP.Transports[0].Listen)
	assert.Equal(t, time.Hour, cfg.Calls.MaxDuration)
}

func TestTransportListReplacesDefault(t *testing.T) {
	cfg, err := Parse([]byte(minimal+`
  transports:
    - {transport: tcp, listen: "0.0.0.0:5060"}
    - {transport: tls, listen: "0.0.0.0:5061", cert_file: /certs/tls.crt, key_file: /certs/tls.key}
`), env(map[string]string{"REGION": "r"}))
	require.NoError(t, err)
	require.Len(t, cfg.SIP.Transports, 2)
	assert.Equal(t, "tcp", cfg.SIP.Transports[0].Transport)
	assert.Equal(t, "/certs/tls.key", cfg.SIP.Transports[1].KeyFile)
}

func TestMissingEnvIsAnError(t *testing.T) {
	_, err := Parse([]byte("region: ${NOPE}\n"), env(nil))
	assert.ErrorContains(t, err, "NOPE")
}

func TestCommentLinesAreNotExpanded(t *testing.T) {
	cfg, err := Parse([]byte("# set ${UNSET_IN_COMMENT} before start\n"+minimal), env(map[string]string{"REGION": "r"}))
	require.NoError(t, err)
	assert.Equal(t, "r", cfg.Region)
}

func TestUnknownKeyIsRejected(t *testing.T) {
	_, err := Parse([]byte(minimal+"regoin: y\n"), env(map[string]string{"REGION": "r"}))
	assert.ErrorContains(t, err, "regoin")
}

func TestValidationCollectsErrors(t *testing.T) {
	_, err := Parse([]byte(`
admin: {listen: ""}
log: {level: loud}
api:
  tokens: [{token: short, owner: ""}]
`), env(nil))
	require.Error(t, err)
	for _, want := range []string{"region", "admin.listen", "loud", "public_ip", "16 characters", "owner is required"} {
		assert.ErrorContains(t, err, want)
	}
}

func TestExampleConfigIsValid(t *testing.T) {
	raw, err := os.ReadFile("../../configs/sipd.example.yaml")
	require.NoError(t, err)
	_, err = Parse(raw, env(map[string]string{
		"REGION":         "local",
		"PUBLIC_IP":      "127.0.0.1",
		"SIPSTAGE_TOKEN": "local-sipstage-token-0123456789",
	}))
	require.NoError(t, err)
}

func TestLoad(t *testing.T) {
	t.Run("reads the file and the environment", func(t *testing.T) {
		t.Setenv("REGION", "local")
		path := filepath.Join(t.TempDir(), "sipd.yaml")
		require.NoError(t, os.WriteFile(path, []byte(minimal), 0o600))
		cfg, err := Load(path)
		require.NoError(t, err)
		assert.Equal(t, "local", cfg.Region)
	})
	t.Run("missing file", func(t *testing.T) {
		_, err := Load(filepath.Join(t.TempDir(), "missing.yaml"))
		assert.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("invalid content", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "sipd.yaml")
		require.NoError(t, os.WriteFile(path, []byte("region: [unterminated"), 0o600))
		_, err := Load(path)
		assert.ErrorContains(t, err, "config: decode")
	})
}
