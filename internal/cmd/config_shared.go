package cmd

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	// The YAML organization's maintained fork of gopkg.in/yaml.v3, which is
	// archived; same API, and already in the module graph via cobra and testify.
	"go.yaml.in/yaml/v4"
)

// defaultCacheTTLMinutes is the GitHub-key cache lifetime written to a freshly
// bootstrapped config, and the value `a config rem cache_ttl_minutes` restores.
// There is no flag for it: the TTL is config-file only, so this constant is its
// single declaration.
const defaultCacheTTLMinutes = 120

// maxCacheTTLMinutes is the largest cache_ttl_minutes that survives conversion
// to a time.Duration, which counts int64 nanoseconds.
//
// Past this the multiplication in readKeyCache wraps, and not gracefully: the
// result is non-monotonic, so 200000000 minutes yields a negative duration that
// disables the cache while the larger 999999999 yields a positive ~147 years.
// An operator raising the TTL therefore gets the opposite of what they asked
// for, silently. Derived rather than written out so it cannot drift.
const maxCacheTTLMinutes = int(math.MaxInt64 / int64(time.Minute))

// yamlMarshal wraps yaml.Marshal so its failure is reachable from a test.
//
// yaml.Marshal cannot actually fail for Config: every field is a string,
// []string or int, and none of those can error. The error branches in SaveConfig
// and formatConfig are therefore dead as written — they exist because ignoring
// the return of a function that returns an error is worse, not because the
// failure can happen. This seam is what lets those branches be exercised instead
// of merely asserted to be unreachable.
var yamlMarshal = yaml.Marshal

// tempFile is the subset of *os.File that writeAtomic uses.
//
// writeAtomic guards the Write and Close of its temp file. Those guards exist
// for a full disk or an I/O error mid-write, neither of which can be provoked
// against a real file in a temp directory — so without this interface those
// branches cannot be tested at all.
type tempFile interface {
	io.Writer
	Close() error
	Name() string
}

// createTemp wraps os.CreateTemp, which creates the file with 0600. It is a
// package variable so tests can substitute a file whose Write or Close fails;
// see tempFile.
//
// The explicit nil on the error path matters: returning os.CreateTemp's results
// directly would wrap a nil *os.File in a non-nil tempFile, and every `tmp ==
// nil` check downstream would silently stop working.
var createTemp = func(dir, pattern string) (tempFile, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// writeAtomic writes target through a 0600 temp file in target's directory,
// filled by fill, and renames it into place only after fill and Close both
// succeed. A failed or interrupted write therefore never truncates an existing
// target or leaves a partial one at its path, and the temp file is removed on
// every error path.
//
// SaveConfig, encryptFile, tryDecrypt and writeKeyCache all write through it.
// Each used to carry its own copy of this sequence, and the key cache was the
// one that skipped it: os.WriteFile truncated the cache in place, so a
// concurrent encrypt could read it as a fresh, empty hit.
//
// The rename is not fsynced, so the guarantee stops at process death: a host
// crash inside the writeback window can still leave a zero-length target. Add
// tmp.Sync() before the Close below if that ever needs to hold.
func writeAtomic(target, pattern string, fill func(io.Writer) error) (err error) {
	tmp, err := createTemp(filepath.Dir(target), pattern)
	if err != nil {
		return fmt.Errorf("creating temp output: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmpName)
		}
	}()
	if err = fill(tmp); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("closing temp output: %w", err)
	}
	if err = os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("finalizing output: %w", err)
	}
	return nil
}

// writeBytes is a writeAtomic fill that writes content already in memory.
func writeBytes(data []byte) func(io.Writer) error {
	return func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	}
}

// userDir resolves a per-user base directory: the config directory from
// XDG_CONFIG_HOME, or the cache directory from XDG_CACHE_HOME.
//
// Outside darwin, std (os.UserConfigDir or os.UserCacheDir) already reads env
// first, then ~/<xdgDir>, so it answers. On darwin std ignores the XDG variables
// and answers ~/Library/<darwinDir>, so the XDG order is kept here instead: env,
// then ~/<xdgDir> when it is a directory, and ~/Library/<darwinDir> only when
// neither is there. A relative env is refused, as std refuses it, because it
// would resolve against whatever directory a command runs from; an unresolvable
// home is an error rather than the relative "Library/<darwinDir>". The messages
// are std's, so both platforms name the same variables.
//
// Parameterized on goos rather than reading runtime.GOOS directly so the darwin
// branch is reachable from a test on any platform; the callers pass
// runtime.GOOS.
func userDir(goos, env, xdgDir, darwinDir string, std func() (string, error)) (string, error) {
	if goos != "darwin" {
		return std()
	}
	if dir := os.Getenv(env); dir != "" {
		if !filepath.IsAbs(dir) {
			return "", fmt.Errorf("path in $%s is relative", env)
		}
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("neither $%s nor $HOME are defined", env)
	}
	if info, err := os.Stat(filepath.Join(home, xdgDir)); err == nil && info.IsDir() {
		return filepath.Join(home, xdgDir), nil
	}
	return filepath.Join(home, "Library", darwinDir), nil
}

// bootstrapConfig writes the first config at cfgFile, which InitConfigPaths
// found missing. On darwin, releases up to v1.1.0 kept the config at
// ~/.config/a/config.yaml whatever XDG_CONFIG_HOME said. That file, when there,
// is moved to cfgFile, because defaults written instead would drop its
// default_recipients and log_file_path. Without XDG_CONFIG_HOME, a ~/.config
// that exists makes cfgFile that very path, so it is never there to move.
//
// A failed move is an error, whose rename error names both paths, rather than a
// quiet fall back to defaults: moving the file by hand fixes it, as when
// XDG_CONFIG_HOME is on another volume. Outside darwin the variable was always
// honored, so only defaults are written. Parameterized on goos like userDir.
func bootstrapConfig(goos, cfgFile string) error {
	home, err := os.UserHomeDir()
	if goos == "darwin" && err == nil {
		err = os.Rename(filepath.Join(home, ".config", "a", "config.yaml"), cfgFile)
		if err == nil {
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("moving the config an earlier release used: %w", err)
		}
	}
	return SaveConfig(cfgFile, &Config{CacheTTLMinutes: defaultCacheTTLMinutes})
}

// Config represents the application's YAML configuration.
type Config struct {
	SSHKeyPath        string   `yaml:"ssh_key_path"`
	GitHubUser        string   `yaml:"github_user"`
	DefaultRecipients []string `yaml:"default_recipients"`
	CacheTTLMinutes   int      `yaml:"cache_ttl_minutes"`
	LogFilePath       string   `yaml:"log_file_path"`

	// CacheDir is the runtime cache directory (from InitConfigPaths). It is not
	// persisted to the YAML file; it is populated after loading.
	CacheDir string `yaml:"-"`
}

// ConfigPaths holds config and cache file paths.
type ConfigPaths struct {
	ConfigFile string
	CacheDir   string
}

// InitConfigPaths initializes configuration and cache directories and returns their paths.
func InitConfigPaths() (ConfigPaths, error) {
	configDir, err := userDir(runtime.GOOS, "XDG_CONFIG_HOME", ".config", "Application Support", os.UserConfigDir)
	if err != nil {
		return ConfigPaths{}, err
	}

	cfgDir := filepath.Join(configDir, "a")
	cfgFile := filepath.Join(cfgDir, "config.yaml")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		return ConfigPaths{}, err
	}

	// Materialize a config on first run so the `config` command (and any other
	// command whose PreRun loads config) can bootstrap without a manual step.
	if _, err := os.Stat(cfgFile); errors.Is(err, os.ErrNotExist) {
		if err := bootstrapConfig(runtime.GOOS, cfgFile); err != nil {
			return ConfigPaths{}, err
		}
	}

	cacheBase, err := userDir(runtime.GOOS, "XDG_CACHE_HOME", ".cache", "Caches", os.UserCacheDir)
	if err != nil {
		return ConfigPaths{}, err
	}
	cacheDir := filepath.Join(cacheBase, "a")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return ConfigPaths{}, err
	}

	return ConfigPaths{
		ConfigFile: cfgFile,
		CacheDir:   cacheDir,
	}, nil
}

// LoadConfig loads configuration from the YAML file.
//
// cfgFile is supplied by InitConfigPaths (derived from userDir), not from
// user input, so it is trusted. InitConfigPaths also writes the default file on
// first run, so a missing file here is an error. A separate in-memory default
// for that case used to disagree with the written one (cache TTL 0, i.e.
// caching off, instead of defaultCacheTTLMinutes).
func LoadConfig(cfgFile string) (*Config, error) {
	info, err := os.Stat(cfgFile)
	if err != nil {
		return nil, fmt.Errorf("could not stat config file: %w", err)
	}
	// Reject only group/other access; stricter modes such as 0400 are fine. The
	// remedy belongs in the message: this check runs in PersistentPreRunE, so it
	// fails every command including `config set` — the documented way to change
	// settings — and a rule with no stated fix leaves the user guessing.
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return nil, fmt.Errorf(
			"config file %s is group/other accessible (perms %#o); fix it with: chmod 600 %s",
			cfgFile, perm, cfgFile)
	}
	// #nosec G304 -- cfgFile is supplied by InitConfigPaths (userDir-derived), not user input
	data, err := os.ReadFile(cfgFile)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	if err := applyConfigDefaults(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// applyConfigDefaults fills in derived defaults for any unset fields.
//
// The home directory comes from os.UserHomeDir, which errors when it cannot be
// resolved. os.Getenv("HOME") does not: with HOME unset it yields "", and
// filepath.Join turns that into the relative path ".local/state/a" — so the log
// landed in whatever directory the command happened to run from, and a read-only
// working directory made the MkdirAll fail and bricked every command.
//
// The state directory follows $XDG_STATE_HOME (default ~/.local/state) rather
// than a hardcoded ~/.state, which is not a location any specification defines.
// The config and cache paths already honor their XDG variables via userDir;
// the log opting out stranded state in
// ~/.state whenever a user relocated the other two. The standard library has no
// os.UserStateDir, so this is resolved by hand.
func applyConfigDefaults(cfg *Config) error {
	if cfg.LogFilePath == "" {
		stateBase := os.Getenv("XDG_STATE_HOME")
		if stateBase == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return fmt.Errorf("resolving home directory for the default log path: %w", err)
			}
			stateBase = filepath.Join(home, ".local", "state")
		}
		stateDir := filepath.Join(stateBase, "a")
		// #nosec G703 -- stateDir is derived from XDG_STATE_HOME or os.UserHomeDir plus constants
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			return err
		}
		cfg.LogFilePath = filepath.Join(stateDir, "cli.log")
	}
	return nil
}

// SaveConfig saves configuration to the YAML file.
//
// It goes through writeAtomic, so a failed or interrupted write cannot truncate
// the existing config, and the result is always 0600 (which LoadConfig
// requires). A zero-length config left by a host crash (see writeAtomic) is read
// by LoadConfig as an empty one rather than an error.
func SaveConfig(cfgFile string, cfg *Config) error {
	data, err := yamlMarshal(cfg)
	if err != nil {
		return err
	}
	return writeAtomic(cfgFile, ".config-*.yaml", writeBytes(data))
}

// ScanSSHPrivateKeys scans ~/.ssh for private keys matching id_* (excluding .pub).
//
// os.UserHomeDir rather than os.Getenv("HOME"): an unset HOME made the empty
// string join to the relative ".ssh", so the scan read private keys out of the
// current working directory — meaning a checkout could plant ./.ssh/id_* and have
// them parsed.
func ScanSSHPrivateKeys() ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("resolving home directory to scan for SSH keys: %w", err)
	}
	sshDir := filepath.Join(home, ".ssh")
	files, err := os.ReadDir(sshDir)
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		name := f.Name()
		if strings.HasPrefix(name, "id_") && !strings.HasSuffix(name, ".pub") {
			keys = append(keys, filepath.Join(sshDir, name))
		}
	}
	return keys, nil
}
