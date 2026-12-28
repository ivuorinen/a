package cmd

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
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
			// The space is the one in ~/Library/Application Support.
			p := filepath.Join(t.TempDir(), "my config.yaml")
			require.NoError(t, os.WriteFile(p, []byte("github_user: x\n"), 0o600))
			// Chmod after the write so the process umask cannot clear the bits
			// under test.
			require.NoError(t, os.Chmod(p, mode))

			_, err := LoadConfig(p)
			require.Error(t, err, "%#o must be refused", mode)
			assert.ErrorContains(t, err, "group/other accessible")
			// The check runs in PersistentPreRunE, so it blocks `config set` too
			// -- the remedy has to be in the message or the user is stuck guessing.
			assert.ErrorContains(t, err, "chmod 600 '"+p+"'", "the error must name a fix that can be pasted")
		})
	}
}

// Error messages print commands to paste, so what matters is what a shell makes
// of the quoted path: one argument, with nothing in it expanded.
func TestShellQuote(t *testing.T) {
	for _, path := range []string{
		"/home/u/config.yaml",
		"/Users/u/Library/Application Support/a/config.yaml",
		"/tmp/it's/config.yaml",
		"/tmp/$HOME/`id`/*",
	} {
		t.Run(path, func(t *testing.T) {
			sh := exec.Command("sh")
			sh.Stdin = strings.NewReader("printf '[%s]' " + shellQuote(path))
			out, err := sh.Output()
			require.NoError(t, err)
			assert.Equal(t, "["+path+"]", string(out))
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
	assert.NoDirExists(t, paths.CacheDir, "the first cached key creates it")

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

	// userDir picks ~/Library only while ~/.config does not exist, so any program
	// creating ~/.config moves cfgFile there. The Library config moves with it.
	t.Run("darwin moves a Library config once ~/.config exists", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		library := filepath.Join(home, "Library", "Application Support", "a", "config.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(library), 0o700))
		require.NoError(t, os.WriteFile(library, []byte("github_user: library\n"), 0o600))
		cfgFile := filepath.Join(home, ".config", "a", "config.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(cfgFile), 0o700))
		require.NoError(t, bootstrapConfig("darwin", cfgFile))
		assert.Equal(t, "github_user: library\n", content(t, cfgFile))
		assert.NoFileExists(t, library)
	})

	// Both can exist only when XDG_CONFIG_HOME points elsewhere. ~/.config is
	// the XDG location, so its file wins and the Library one is left alone.
	t.Run("darwin prefers the ~/.config file over a Library one", func(t *testing.T) {
		legacy, cfgFile := legacyConfig(t), newPath(t)
		home := filepath.Dir(filepath.Dir(filepath.Dir(legacy))) // HOME/.config/a/config.yaml
		library := filepath.Join(home, "Library", "Application Support", "a", "config.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(library), 0o700))
		require.NoError(t, os.WriteFile(library, []byte("github_user: library\n"), 0o600))
		require.NoError(t, bootstrapConfig("darwin", cfgFile))
		assert.Equal(t, "github_user: legacy\n", content(t, cfgFile))
		assert.NoFileExists(t, legacy)
		assert.FileExists(t, library)
	})

	// A rename would carry the link's relative target text to a directory it no
	// longer resolves from, leaving a dangling link that the next run replaces
	// with defaults. The content is copied instead, and the target is left alone.
	t.Run("darwin copies what a relative symlink points to", func(t *testing.T) {
		legacy, cfgFile := legacyConfig(t), newPath(t)
		target := filepath.Join(filepath.Dir(legacy), "settings.yaml")
		require.NoError(t, os.Rename(legacy, target))
		require.NoError(t, os.Symlink("settings.yaml", legacy))
		require.NoError(t, bootstrapConfig("darwin", cfgFile))
		assert.Equal(t, "github_user: legacy\n", content(t, cfgFile))
		info, err := os.Lstat(cfgFile)
		require.NoError(t, err)
		assert.True(t, info.Mode().IsRegular(), "the new config must be a file, not the moved link")
		assert.NoFileExists(t, legacy)
		assert.FileExists(t, target)
	})

	t.Run("darwin without an old file writes defaults", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		cfgFile := newPath(t)
		require.NoError(t, bootstrapConfig("darwin", cfgFile))
		assert.Contains(t, content(t, cfgFile), defaults)
	})

	// A file named ~/.config is why userDir picked ~/Library, and reading through
	// it fails with ENOTDIR rather than ENOENT. It holds no config either way, so
	// it must not stop the first run.
	t.Run("darwin with a file at ~/.config writes defaults", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		require.NoError(t, os.WriteFile(filepath.Join(home, ".config"), nil, 0o600))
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

	// A missing directory for the new path makes the copy fail. Defaults written
	// in its place would hide the old settings, so the error names both paths.
	t.Run("darwin reports a failed copy with both paths", func(t *testing.T) {
		legacy := legacyConfig(t)
		cfgFile := filepath.Join(t.TempDir(), "missing", "config.yaml")
		err := bootstrapConfig("darwin", cfgFile)
		require.Error(t, err)
		assert.ErrorContains(t, err, legacy)
		assert.ErrorContains(t, err, cfgFile)
		assert.FileExists(t, legacy)
	})

	// Only a missing old file means there is nothing to move; any other read
	// failure stops rather than writing defaults over the settings it holds.
	t.Run("darwin reports an old config it cannot read", func(t *testing.T) {
		legacy, cfgFile := legacyConfig(t), newPath(t)
		require.NoError(t, os.Remove(legacy))
		require.NoError(t, os.Mkdir(legacy, 0o700))
		err := bootstrapConfig("darwin", cfgFile)
		require.Error(t, err)
		assert.ErrorContains(t, err, legacy)
		assert.NoFileExists(t, cfgFile)
	})

	// A link that resolves to nothing is not a missing file. Its target can come
	// back, with a volume that was not mounted, and defaults written meanwhile
	// would keep the settings it holds from ever being moved.
	for name, target := range map[string]string{
		"loops":               "config.yaml",
		"has lost its target": "missing.yaml",
	} {
		t.Run("darwin reports an old config link that "+name, func(t *testing.T) {
			legacy, cfgFile := legacyConfig(t), newPath(t)
			require.NoError(t, os.Remove(legacy))
			require.NoError(t, os.Symlink(target, legacy))
			err := bootstrapConfig("darwin", cfgFile)
			require.Error(t, err)
			assert.ErrorContains(t, err, legacy)
			assert.NoFileExists(t, cfgFile)
		})
	}

	// LoadConfig refuses a config that group or other can access, because they
	// could have changed it. The copy is created 0600, so moving it would accept
	// the content LoadConfig refuses; the old file stays, and the error says how
	// to fix it.
	t.Run("darwin refuses an old config others can access", func(t *testing.T) {
		legacy, cfgFile := legacyConfig(t), newPath(t)
		// #nosec G302 -- the fault injection: a config that group and other can read
		require.NoError(t, os.Chmod(legacy, 0o644))
		err := bootstrapConfig("darwin", cfgFile)
		require.Error(t, err)
		assert.ErrorContains(t, err, "chmod 600 '"+legacy+"'")
		assert.ErrorContains(t, err, cfgFile)
		assert.NoFileExists(t, cfgFile)
		assert.FileExists(t, legacy)
	})

	// The copy is already in place, so the next run loads it; the error says
	// where, so the stale old file can be deleted by hand.
	t.Run("darwin reports an old config it cannot remove", func(t *testing.T) {
		requireNonRoot(t)
		legacy, cfgFile := legacyConfig(t), newPath(t)
		dir := filepath.Dir(legacy)
		// #nosec G302 -- a directory, so the execute bit is required; 0500 is the
		// fault injection and 0700 is restored for t.TempDir's cleanup.
		require.NoError(t, os.Chmod(dir, 0o500))
		// #nosec G302 -- see above
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		err := bootstrapConfig("darwin", cfgFile)
		require.Error(t, err)
		assert.ErrorContains(t, err, legacy)
		assert.ErrorContains(t, err, cfgFile)
		assert.Equal(t, "github_user: legacy\n", content(t, cfgFile))
	})

	// Two first runs can both find cfgFile missing. A config the other one
	// published in the meantime, migrated or default, must survive this one.
	t.Run("a config published meanwhile is kept", func(t *testing.T) {
		for _, goos := range []string{"darwin", "linux"} {
			t.Run(goos, func(t *testing.T) {
				legacy, cfgFile := legacyConfig(t), newPath(t)
				orig := linkFile
				linkFile = func(oldname, newname string) error {
					require.NoError(t, os.WriteFile(cfgFile, []byte("github_user: other\n"), 0o600))
					return orig(oldname, newname)
				}
				t.Cleanup(func() { linkFile = orig })
				require.NoError(t, bootstrapConfig(goos, cfgFile))
				assert.Equal(t, "github_user: other\n", content(t, cfgFile))
				assert.FileExists(t, legacy, "the old file stays until a copy of it is published")
				leftovers, err := filepath.Glob(filepath.Join(filepath.Dir(cfgFile), ".config-*"))
				require.NoError(t, err)
				assert.Empty(t, leftovers, "the unpublished temp file must be removed")
			})
		}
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
