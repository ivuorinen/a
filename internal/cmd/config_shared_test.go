package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestApplyConfigDefaults(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", "")

	cfg := &Config{}
	require.NoError(t, applyConfigDefaults(cfg))
	assert.Contains(t, cfg.LogFilePath, filepath.Join(".local", "state", "a", "cli.log"))

	// XDG_STATE_HOME must win: config and cache already honor their XDG variables,
	// and the log ignoring its own stranded state in ~/.state whenever a user
	// relocated the other two.
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	cfg3 := &Config{}
	require.NoError(t, applyConfigDefaults(cfg3))
	assert.Equal(t, filepath.Join(state, "a", "cli.log"), cfg3.LogFilePath)

	cfg2 := &Config{LogFilePath: "/custom.log"}
	require.NoError(t, applyConfigDefaults(cfg2))
	assert.Equal(t, "/custom.log", cfg2.LogFilePath)
}

// InitConfigPaths writes the default config before LoadConfig runs, so a missing
// file is an error rather than a second, different set of defaults.
func TestLoadConfig_MissingIsAnError(t *testing.T) {
	_, err := LoadConfig(filepath.Join(t.TempDir(), "nope.yaml"))
	assert.ErrorContains(t, err, "could not stat config file")
	assert.ErrorIs(t, err, os.ErrNotExist)
}

// Each mode isolates one triplet. A single 0644 case sets bits in both, so it
// cannot tell the halves apart: narrowing the mask to 0o070 or 0o007 kept the
// test green while silently accepting a group- or other-readable config. 0610
// and 0601 cover the execute bits, which the check deliberately includes.
func TestLoadConfig_RejectsGroupOtherPerms(t *testing.T) {
	for _, mode := range []os.FileMode{0o640, 0o604, 0o644, 0o610, 0o601} {
		t.Run(fmt.Sprintf("%#o", mode), func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(p, []byte("github_user: x\n"), 0o600))
			// Chmod after the write so the process umask cannot clear the bits
			// under test.
			require.NoError(t, os.Chmod(p, mode))

			_, err := LoadConfig(p)
			require.Error(t, err, "%#o must be refused", mode)
			assert.ErrorContains(t, err, "group/other accessible")
			// The check runs in PersistentPreRunE, so it blocks `config set` too
			// -- the remedy has to be in the message or the user is stuck guessing.
			assert.ErrorContains(t, err, "chmod 600", "the error must name the fix")
		})
	}
}

func TestLoadConfig_AcceptsStricterPerms(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", "") // else the default log path escapes to the real home
	p := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(p, []byte("github_user: ok\n"), 0o600))
	require.NoError(t, os.Chmod(p, 0o400)) // stricter than 0600 must be accepted
	cfg, err := LoadConfig(p)
	require.NoError(t, err)
	assert.Equal(t, "ok", cfg.GitHubUser)
}

func TestLoadConfig_BadYAML(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(p, []byte("github_user: [unterminated\n"), 0o600))

	_, err := LoadConfig(p)
	assert.ErrorContains(t, err, "yaml:",
		"a malformed config must be reported as a parse failure, not swallowed into a default")
}

func TestSaveConfig_Error(t *testing.T) {
	// Parent directory does not exist, so CreateTemp fails before anything is
	// written. Asserting the message keeps this pinned to that stage rather
	// than to "some error happened".
	err := SaveConfig(filepath.Join(t.TempDir(), "missing-dir", "config.yaml"), &Config{})
	assert.ErrorContains(t, err, "no such file or directory")
}

func TestInitConfigPaths_Full(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "cfg"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))

	paths, err := InitConfigPaths()
	require.NoError(t, err)
	assert.DirExists(t, filepath.Dir(paths.ConfigFile))
	assert.FileExists(t, paths.ConfigFile)
	assert.DirExists(t, paths.CacheDir)

	cfg, err := LoadConfig(paths.ConfigFile)
	require.NoError(t, err)
	assert.Equal(t, 120, cfg.CacheTTLMinutes, "bootstrapped config should default cache TTL to 120")

	// Idempotent: a second call must not error or overwrite the existing config.
	require.NoError(t, os.WriteFile(paths.ConfigFile, []byte("github_user: keepme\n"), 0o600))
	_, err = InitConfigPaths()
	require.NoError(t, err)
	reloaded, err := LoadConfig(paths.ConfigFile)
	require.NoError(t, err)
	assert.Equal(t, "keepme", reloaded.GitHubUser, "existing config must not be overwritten")
}

// With no XDG variable set and no ~/.config or ~/.cache, the config and cache take
// the platform's own default: macOS's ~/Library locations, ~/.config and ~/.cache
// elsewhere. On macOS this fails if InitConfigPaths swaps "Application Support"
// and "Caches".
func TestInitConfigPaths_Defaults(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	configBase, cacheBase := ".config", ".cache"
	if runtime.GOOS == "darwin" {
		configBase = filepath.Join("Library", "Application Support")
		cacheBase = filepath.Join("Library", "Caches")
	}

	paths, err := InitConfigPaths()
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, configBase, "a", "config.yaml"), paths.ConfigFile)
	assert.Equal(t, filepath.Join(home, cacheBase, "a"), paths.CacheDir)
}

// legacyConfig writes the file releases up to v1.1.0 used on macOS whatever
// XDG_CONFIG_HOME said, under a fresh HOME, and returns its path.
func legacyConfig(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	legacy := filepath.Join(home, ".config", "a", "config.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(legacy), 0o700))
	require.NoError(t, os.WriteFile(legacy, []byte("github_user: legacy\n"), 0o600))
	return legacy
}

// Defaults bootstrapped over a missing new file would drop the old file's
// default_recipients and log_file_path, so on macOS the old file is moved into
// place. Elsewhere the variable was always honored, so there is nothing to move.
func TestInitConfigPaths_LegacyConfig(t *testing.T) {
	setup := func(t *testing.T) (legacy, cfgFile string) {
		t.Helper()
		legacy = legacyConfig(t)
		cfgHome := filepath.Join(t.TempDir(), "cfg")
		t.Setenv("XDG_CONFIG_HOME", cfgHome)
		t.Setenv("XDG_CACHE_HOME", filepath.Join(t.TempDir(), "cache"))
		t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
		return legacy, filepath.Join(cfgHome, "a", "config.yaml")
	}

	t.Run("moved into place on macOS, left alone elsewhere", func(t *testing.T) {
		legacy, _ := setup(t)
		paths, err := InitConfigPaths()
		require.NoError(t, err)
		cfg, err := LoadConfig(paths.ConfigFile)
		require.NoError(t, err)
		if runtime.GOOS == "darwin" {
			assert.Equal(t, "legacy", cfg.GitHubUser, "the old settings must survive")
			assert.NoFileExists(t, legacy)
		} else {
			assert.Empty(t, cfg.GitHubUser)
			assert.FileExists(t, legacy)
		}
	})

	t.Run("an existing config stays authoritative", func(t *testing.T) {
		legacy, cfgFile := setup(t)
		require.NoError(t, os.MkdirAll(filepath.Dir(cfgFile), 0o700))
		require.NoError(t, os.WriteFile(cfgFile, []byte("github_user: current\n"), 0o600))
		paths, err := InitConfigPaths()
		require.NoError(t, err)
		cfg, err := LoadConfig(paths.ConfigFile)
		require.NoError(t, err)
		assert.Equal(t, "current", cfg.GitHubUser)
		assert.FileExists(t, legacy)
	})
}

// bootstrapConfig's darwin branch, reachable from any platform through goos.
func TestBootstrapConfig(t *testing.T) {
	newPath := func(t *testing.T) string {
		t.Helper()
		return filepath.Join(t.TempDir(), "config.yaml")
	}
	content := func(t *testing.T, path string) string {
		t.Helper()
		data, err := os.ReadFile(path) // #nosec G304 -- test temp path
		require.NoError(t, err)
		return string(data)
	}
	const defaults = "cache_ttl_minutes: 120"

	t.Run("darwin moves the old file to the new path", func(t *testing.T) {
		legacy, cfgFile := legacyConfig(t), newPath(t)
		require.NoError(t, bootstrapConfig("darwin", cfgFile))
		assert.Equal(t, "github_user: legacy\n", content(t, cfgFile))
		assert.NoFileExists(t, legacy)
	})

	t.Run("darwin without an old file writes defaults", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		cfgFile := newPath(t)
		require.NoError(t, bootstrapConfig("darwin", cfgFile))
		assert.Contains(t, content(t, cfgFile), defaults)
	})

	// XDG_CONFIG_HOME can be set while HOME is not; there is no old path to read.
	t.Run("darwin without a home writes defaults", func(t *testing.T) {
		t.Setenv("HOME", "")
		cfgFile := newPath(t)
		require.NoError(t, bootstrapConfig("darwin", cfgFile))
		assert.Contains(t, content(t, cfgFile), defaults)
	})

	// A directory at the new path makes the rename fail. Defaults written in its
	// place would hide the old settings, so the error names both paths.
	t.Run("darwin reports a failed move with both paths", func(t *testing.T) {
		legacy, cfgFile := legacyConfig(t), newPath(t)
		require.NoError(t, os.MkdirAll(filepath.Join(cfgFile, "occupied"), 0o700))
		err := bootstrapConfig("darwin", cfgFile)
		require.Error(t, err)
		assert.ErrorContains(t, err, legacy)
		assert.ErrorContains(t, err, cfgFile)
		assert.FileExists(t, legacy)
	})

	t.Run("other platforms write defaults and leave the old file", func(t *testing.T) {
		legacy, cfgFile := legacyConfig(t), newPath(t)
		require.NoError(t, bootstrapConfig("linux", cfgFile))
		assert.Contains(t, content(t, cfgFile), defaults)
		assert.FileExists(t, legacy)
	})
}

func TestScanSSHPrivateKeys(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	// Missing ~/.ssh -> error naming the directory it could not read.
	_, err := ScanSSHPrivateKeys()
	require.Error(t, err)
	assert.ErrorContains(t, err, ".ssh")
	assert.ErrorContains(t, err, "no such file or directory")

	sshDir := filepath.Join(home, ".ssh")
	require.NoError(t, os.MkdirAll(sshDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(sshDir, "id_rsa"), []byte("k"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(sshDir, "id_rsa.pub"), []byte("k"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(sshDir, "config"), []byte("x"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(sshDir, "id_subdir"), 0o700))

	keys, err := ScanSSHPrivateKeys()
	require.NoError(t, err)
	assert.Equal(t, []string{filepath.Join(sshDir, "id_rsa")}, keys,
		"only id_* non-.pub regular files should be returned")
}
