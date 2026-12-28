package cmd

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests for the branches that only the production seams make reachable:
// yamlMarshal, createTemp/tempFile, userDir and the term wrappers. Each
// guards a real failure — a full disk, an I/O error mid-write, a macOS path, a
// terminal read — that cannot be provoked against a real file, filesystem or
// tty inside `go test`.

// errWriteFile is a tempFile whose Write always fails. Name() returns a real
// path so the caller's cleanup still has something to remove.
type errWriteFile struct {
	name     string
	closeErr error
}

func (*errWriteFile) Write([]byte) (int, error) { return 0, errors.New("simulated write failure") }
func (f *errWriteFile) Close() error            { return f.closeErr }
func (f *errWriteFile) Name() string            { return f.name }

// okWriteCloseErrFile accepts every write and fails only on Close, which is the
// distinct branch: the data reached the kernel but the file did not close
// cleanly, so the rename must not happen.
type okWriteCloseErrFile struct{ name string }

func (*okWriteCloseErrFile) Write(p []byte) (int, error) { return len(p), nil }
func (*okWriteCloseErrFile) Close() error                { return errors.New("simulated close failure") }
func (f *okWriteCloseErrFile) Name() string              { return f.name }

// countingFile counts writes and fails from the failOn-th onward (1-based; zero
// never fails). Counting is what lets a test target one specific write in a
// sequence it does not control, such as the age writer's final chunk flush.
type countingFile struct {
	name   string
	writes int
	failOn int
}

func (f *countingFile) Write(p []byte) (int, error) {
	f.writes++
	if f.failOn != 0 && f.writes >= f.failOn {
		return 0, errors.New("simulated write failure")
	}
	return len(p), nil
}
func (*countingFile) Close() error   { return nil }
func (f *countingFile) Name() string { return f.name }

// withCreateTemp swaps the createTemp seam for the duration of a test.
func withCreateTemp(t *testing.T, fn func(dir, pattern string) (tempFile, error)) {
	t.Helper()
	orig := createTemp
	createTemp = fn
	t.Cleanup(func() { createTemp = orig })
}

// withFailingMarshal makes yamlMarshal fail, reaching the marshal-error branches
// that are dead for the real Config.
func withFailingMarshal(t *testing.T) {
	t.Helper()
	orig := yamlMarshal
	yamlMarshal = func(any) ([]byte, error) { return nil, errors.New("simulated marshal failure") }
	t.Cleanup(func() { yamlMarshal = orig })
}

// ---------------------------------------------------------------------------
// yamlMarshal
// ---------------------------------------------------------------------------

func TestSaveConfig_MarshalError(t *testing.T) {
	withFailingMarshal(t)

	dir := t.TempDir()
	err := SaveConfig(filepath.Join(dir, "config.yaml"), &Config{})
	assert.ErrorContains(t, err, "simulated marshal failure")

	entries, readErr := os.ReadDir(dir)
	require.NoError(t, readErr)
	assert.Empty(t, entries, "a marshal failure must happen before any temp file exists")
}

func TestBootstrapConfig_MarshalError(t *testing.T) {
	withFailingMarshal(t)

	dir := t.TempDir()
	err := bootstrapConfig("linux", filepath.Join(dir, "config.yaml"))
	assert.ErrorContains(t, err, "simulated marshal failure")

	entries, readErr := os.ReadDir(dir)
	require.NoError(t, readErr)
	assert.Empty(t, entries, "a marshal failure must happen before any temp file exists")
}

// ---------------------------------------------------------------------------
// linkFile
// ---------------------------------------------------------------------------

// withoutHardLinks makes publishing fall back to a rename, which replaces what is
// there. No temp directory on a supported platform rejects hard links by itself.
func withoutHardLinks(t *testing.T) {
	t.Helper()
	orig := linkFile
	linkFile = func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EPERM}
	}
	t.Cleanup(func() { linkFile = orig })
}

// A filesystem without hard links rejects os.Link with an error other than
// EEXIST (Linux vfat answers EPERM). A config directory on one must still get
// its first config, or every run stops on the same error.
func TestCreateAtomic_NoHardLinks(t *testing.T) {
	withoutHardLinks(t)

	dir := t.TempDir()
	target := filepath.Join(dir, "config.yaml")
	require.NoError(t, createAtomic(target, ".config-*.yaml", writeBytes([]byte("github_user: x\n"))))
	data, err := os.ReadFile(target) // #nosec G304 -- test temp path
	require.NoError(t, err)
	assert.Equal(t, "github_user: x\n", string(data))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "only the published file; the temp file must be gone")
}

// ---------------------------------------------------------------------------
// syncPath
// ---------------------------------------------------------------------------

// moveConfig syncs both the copy and the directory holding its entry, so both
// must be syncable on the platforms the tests run on; a path that is gone is not.
func TestSyncPath(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(file, []byte("github_user: x\n"), 0o600))
	require.NoError(t, syncPath(file))
	require.NoError(t, syncPath(dir))
	assert.ErrorIs(t, syncPath(filepath.Join(dir, "missing")), os.ErrNotExist)
}

// The old config is removed only once its copy is on the disk: a host crash
// after the removal but before writeback would otherwise lose both. A sync
// that fails therefore keeps the old file, and the published copy is loaded
// by the next run.
func TestBootstrapConfig_SyncError(t *testing.T) {
	orig := syncPath
	syncPath = func(string) error { return errors.New("simulated sync failure") }
	t.Cleanup(func() { syncPath = orig })

	legacy := legacyConfig(t)
	cfgFile := filepath.Join(t.TempDir(), "config.yaml")
	err := bootstrapConfig("darwin", cfgFile)
	assert.ErrorContains(t, err, "simulated sync failure")
	assert.ErrorContains(t, err, cfgFile)
	assert.FileExists(t, legacy, "the old file must survive an unsynced copy")
	assert.FileExists(t, cfgFile)
}

// The directory sync is what makes the copy's entry durable, and with the file
// sync passing, only this case fails if it is dropped or its error ignored.
func TestBootstrapConfig_DirSyncError(t *testing.T) {
	cfgFile := filepath.Join(t.TempDir(), "config.yaml")
	cfgDir := filepath.Dir(cfgFile)
	orig := syncPath
	syncPath = func(path string) error {
		if path == cfgDir {
			return errors.New("simulated directory sync failure")
		}
		return nil
	}
	t.Cleanup(func() { syncPath = orig })

	legacy := legacyConfig(t)
	err := bootstrapConfig("darwin", cfgFile)
	assert.ErrorContains(t, err, "simulated directory sync failure")
	assert.FileExists(t, legacy, "the old file must survive an unsynced directory entry")
	assert.FileExists(t, cfgFile)
}

// Without hard links, publishing replaces what another first run published, so
// a run must stop once it finds a config at cfgFile. Writing defaults there
// would lose settings whose old file is gone, and when cfgFile is itself an old
// path, the run would copy it onto itself and then remove it.
func TestBootstrapConfig_PublishedMeanwhileNoHardLinks(t *testing.T) {
	for name, cfgFileFor := range map[string]func(t *testing.T, legacy string) string{
		"moved from an old path": func(t *testing.T, legacy string) string {
			t.Helper()
			cfgFile := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.Rename(legacy, cfgFile))
			return cfgFile
		},
		"published at an old path": func(_ *testing.T, legacy string) string { return legacy },
	} {
		t.Run(name, func(t *testing.T) {
			withoutHardLinks(t)
			cfgFile := cfgFileFor(t, legacyConfig(t))
			require.NoError(t, bootstrapConfig("darwin", cfgFile))
			data, err := os.ReadFile(cfgFile) // #nosec G304 -- test temp path
			require.NoError(t, err)
			assert.Equal(t, "github_user: legacy\n", string(data))
		})
	}
}

// Without hard links two first runs can both publish the old config, and the
// later one finds it already removed. That is what it was about to do.
func TestBootstrapConfig_RemovedMeanwhile(t *testing.T) {
	legacy := legacyConfig(t)
	orig := syncPath
	syncPath = func(string) error { _ = os.Remove(legacy); return nil }
	t.Cleanup(func() { syncPath = orig })

	require.NoError(t, bootstrapConfig("darwin", filepath.Join(t.TempDir(), "config.yaml")))
}

// Several first runs can find the same old config, and one of them moves it
// while the others are about to read it. None may fail or change its settings.
// syncPath is called just before the removal, so the others start there; which
// of their steps it falls between is still chance, hence the rounds.
func TestBootstrapConfig_ConcurrentMove(t *testing.T) {
	orig := syncPath
	t.Cleanup(func() { syncPath = orig })

	// round needs its own old config each time, since every round moves it.
	round := func(t *testing.T) {
		t.Helper()
		legacy := legacyConfig(t)
		cfgFile := filepath.Join(t.TempDir(), "config.yaml")
		removing := make(chan struct{})
		release := sync.OnceFunc(func() { close(removing) })
		syncPath = func(string) error { release(); return nil }

		errs := make([]error, 5)
		var others sync.WaitGroup
		for i := range 4 {
			others.Go(func() {
				<-removing
				errs[i] = bootstrapConfig("darwin", cfgFile)
			})
		}
		errs[4] = bootstrapConfig("darwin", cfgFile)
		release() // so a run that failed before syncing does not leave them waiting
		others.Wait()

		require.NoError(t, errors.Join(errs...))
		data, err := os.ReadFile(cfgFile) // #nosec G304 -- test temp path
		require.NoError(t, err)
		require.Equal(t, "github_user: legacy\n", string(data))
		require.NoFileExists(t, legacy)
	}

	t.Run("hard links", func(t *testing.T) {
		for range 100 {
			round(t)
		}
	})
	t.Run("no hard links", func(t *testing.T) {
		withoutHardLinks(t)
		for range 100 {
			round(t)
		}
	})
}

// With XDG_CONFIG_HOME unset, cfgFile is itself one of the old paths, so another
// first run can publish it between two looks at old. Each call is a run arriving
// at a different moment, up to the one that finds the config there.
func TestMoveConfig_PublishedAtOldPath(t *testing.T) {
	for range 100 {
		cfgFile := filepath.Join(t.TempDir(), "config.yaml")
		errs := make([]error, 2)
		var arriving, done sync.WaitGroup
		arriving.Add(len(errs))
		for i := range errs {
			done.Go(func() {
				arriving.Done()
				for found := false; !found; {
					found, errs[i] = moveConfig(cfgFile, cfgFile)
				}
			})
		}
		arriving.Wait()
		_, err := publishConfig(cfgFile, []byte("github_user: x\n"))
		require.NoError(t, err)
		done.Wait()

		require.NoError(t, errors.Join(errs...))
		require.FileExists(t, cfgFile)
	}
}

func TestFormatConfig_MarshalError(t *testing.T) {
	withFailingMarshal(t)

	// formatConfig returns the error as display text rather than failing the
	// command: `config show` still prints something a user can read.
	out := formatConfig(&Config{})
	assert.Contains(t, out, "error rendering config")
	assert.Contains(t, out, "simulated marshal failure")
}

// ---------------------------------------------------------------------------
// createTemp / tempFile
// ---------------------------------------------------------------------------

func TestSaveConfig_TempFileWriteAndCloseErrors(t *testing.T) {
	t.Run("write fails", func(t *testing.T) {
		dir := t.TempDir()
		tmpName := filepath.Join(dir, ".config-stub.yaml")
		require.NoError(t, os.WriteFile(tmpName, nil, 0o600))
		withCreateTemp(t, func(string, string) (tempFile, error) {
			return &errWriteFile{name: tmpName}, nil
		})

		target := filepath.Join(dir, "config.yaml")
		err := SaveConfig(target, &Config{GitHubUser: "x"})
		assert.ErrorContains(t, err, "simulated write failure")
		assert.NoFileExists(t, target, "a failed write must not produce a config")
		assert.NoFileExists(t, tmpName, "the temp file must be removed on failure")
	})

	t.Run("close fails", func(t *testing.T) {
		dir := t.TempDir()
		tmpName := filepath.Join(dir, ".config-stub.yaml")
		require.NoError(t, os.WriteFile(tmpName, nil, 0o600))
		withCreateTemp(t, func(string, string) (tempFile, error) {
			return &okWriteCloseErrFile{name: tmpName}, nil
		})

		target := filepath.Join(dir, "config.yaml")
		err := SaveConfig(target, &Config{GitHubUser: "x"})
		assert.ErrorContains(t, err, "simulated close failure")
		assert.NoFileExists(t, target, "a file that did not close cleanly must not be renamed into place")
		assert.NoFileExists(t, tmpName, "the temp file must be removed on failure")
	})
}

func TestEncryptFile_TempFileWriteAndCloseErrors(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.txt")
	require.NoError(t, os.WriteFile(in, []byte("data"), 0o600))
	_, pub := makeSSHKey(t, dir)
	recips, err := parseRecipients([]string{pub})
	require.NoError(t, err)

	t.Run("age writer cannot flush its final chunk", func(t *testing.T) {
		// age writes its header during age.Encrypt and buffers the payload into
		// 64 KiB chunks, so for a small input the *last* write is the flush
		// w.Close performs. Failing any earlier write lands in "initializing
		// encryption" instead, so the target write has to be the final one.
		//
		// Calibrated rather than hardcoded: the header's write count is an age
		// implementation detail that a version bump can change, and a stale
		// constant here would silently start testing the wrong branch.
		cal := &countingFile{name: filepath.Join(t.TempDir(), "stub")}
		withCreateTemp(t, func(string, string) (tempFile, error) { return cal, nil })
		// The rename at the end fails (the stub's Name is not a real file); only
		// the write count matters here.
		_ = encryptFile(in, filepath.Join(t.TempDir(), "cal.age"), recips)
		require.Greater(t, cal.writes, 1, "a successful encrypt must write a header and a payload flush")

		out := filepath.Join(t.TempDir(), "out.age")
		withCreateTemp(t, func(string, string) (tempFile, error) {
			return &countingFile{name: filepath.Join(t.TempDir(), "stub"), failOn: cal.writes}, nil
		})

		assert.ErrorContains(t, encryptFile(in, out, recips), "finalizing encryption")
		assert.NoFileExists(t, out)
	})

	t.Run("temp file cannot be closed", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "out.age")
		withCreateTemp(t, func(string, string) (tempFile, error) {
			return &okWriteCloseErrFile{name: filepath.Join(t.TempDir(), "stub")}, nil
		})

		assert.ErrorContains(t, encryptFile(in, out, recips), "closing temp output")
		assert.NoFileExists(t, out)
	})
}

func TestTryDecrypt_TempFileCloseError(t *testing.T) {
	dir := t.TempDir()
	priv, pub := makeSSHKey(t, dir)
	recips, err := parseRecipients([]string{pub})
	require.NoError(t, err)
	plain := filepath.Join(dir, "m.txt")
	require.NoError(t, os.WriteFile(plain, []byte("secret"), 0o600))
	enc := filepath.Join(dir, "m.age")
	require.NoError(t, encryptFile(plain, enc, recips))

	// Decryption succeeds and the plaintext is written; only the close fails.
	// The rename must not happen, so no plaintext reaches the target.
	out := filepath.Join(t.TempDir(), "out.txt")
	withCreateTemp(t, func(string, string) (tempFile, error) {
		return &okWriteCloseErrFile{name: filepath.Join(t.TempDir(), "stub")}, nil
	})

	assert.ErrorContains(t, tryDecrypt(priv, out, enc), "closing temp output")
	assert.NoFileExists(t, out, "plaintext must not reach the target when the temp file did not close")
}

// ---------------------------------------------------------------------------
// userDir
// ---------------------------------------------------------------------------

// os.UserConfigDir and os.UserCacheDir ignore the XDG variables on darwin, and
// answer ~/Library there. a follows XDG first on darwin too, with ~/Library as
// the last resort. Parameterizing on goos is what makes the darwin branch
// checkable from a linux runner.
func TestUserDir(t *testing.T) {
	// std stands in for os.UserConfigDir/os.UserCacheDir with a value no darwin
	// branch can produce, so a result equal to it means std was what answered.
	std := func() (string, error) { return "/from/std", nil }
	// Each subtest gets its own home, so a ~/.config made by one cannot decide
	// another's answer.
	newHome := func(t *testing.T) string {
		t.Helper()
		home := t.TempDir()
		t.Setenv("HOME", home)
		return home
	}

	// ~/.config exists too, so returning it instead would fail here.
	t.Run("darwin prefers the XDG variable", func(t *testing.T) {
		require.NoError(t, os.Mkdir(filepath.Join(newHome(t), ".config"), 0o700))
		xdg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", xdg)
		got, err := userDir("darwin", "XDG_CONFIG_HOME", ".config", "Application Support", std)
		require.NoError(t, err)
		assert.Equal(t, xdg, got)
	})

	t.Run("darwin uses an existing ~/.config without the variable", func(t *testing.T) {
		home := newHome(t)
		require.NoError(t, os.Mkdir(filepath.Join(home, ".config"), 0o700))
		t.Setenv("XDG_CONFIG_HOME", "")
		got, err := userDir("darwin", "XDG_CONFIG_HOME", ".config", "Application Support", std)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(home, ".config"), got)
	})

	t.Run("darwin falls back to ~/Library without the XDG directory", func(t *testing.T) {
		home := newHome(t)
		t.Setenv("XDG_CACHE_HOME", "")
		got, err := userDir("darwin", "XDG_CACHE_HOME", ".cache", "Caches", std)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(home, "Library", "Caches"), got)
	})

	// A regular file named .cache cannot hold a/, so it does not count.
	t.Run("darwin ignores a file in place of the XDG directory", func(t *testing.T) {
		home := newHome(t)
		require.NoError(t, os.WriteFile(filepath.Join(home, ".cache"), nil, 0o600))
		t.Setenv("XDG_CACHE_HOME", "")
		got, err := userDir("darwin", "XDG_CACHE_HOME", ".cache", "Caches", std)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(home, "Library", "Caches"), got)
	})

	// The rule os.UserConfigDir applies elsewhere: a relative path would resolve
	// against whatever directory a command runs from.
	t.Run("darwin rejects a relative XDG path", func(t *testing.T) {
		newHome(t)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join("relative", "cfg"))
		_, err := userDir("darwin", "XDG_CONFIG_HOME", ".config", "Application Support", std)
		assert.ErrorContains(t, err, "$XDG_CONFIG_HOME is relative")
	})

	// With HOME empty, filepath.Join would yield the relative "Library/Caches".
	t.Run("darwin surfaces an unresolvable home", func(t *testing.T) {
		t.Setenv("HOME", "")
		t.Setenv("XDG_CACHE_HOME", "")
		_, err := userDir("darwin", "XDG_CACHE_HOME", ".cache", "Caches", std)
		require.Error(t, err)
		assert.ErrorContains(t, err, "$XDG_CACHE_HOME", "the error must name the variable to set")
		assert.ErrorContains(t, err, "$HOME")
	})

	// XDG_CONFIG_HOME is set, so a darwin branch taken here would return it.
	t.Run("other platforms defer to the standard library", func(t *testing.T) {
		newHome(t)
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		got, err := userDir("linux", "XDG_CONFIG_HOME", ".config", "Application Support", std)
		require.NoError(t, err)
		assert.Equal(t, "/from/std", got)
	})
}

// ---------------------------------------------------------------------------
// term wrappers
// ---------------------------------------------------------------------------

// withTerm makes the process look like it has a tty and supplies what the user
// would have typed. os.Stderr is redirected for the duration because
// passphrasePrompt writes its prompt there, which would otherwise appear in the
// middle of the test run's output.
func withTerm(t *testing.T, isTerminal bool, pass []byte, readErr error) {
	t.Helper()
	origIs, origRead, origErr := termIsTerminal, termReadPassword, os.Stderr
	f, err := os.CreateTemp(t.TempDir(), "stderr")
	require.NoError(t, err)
	termIsTerminal = func(int) bool { return isTerminal }
	termReadPassword = func(int) ([]byte, error) { return pass, readErr }
	os.Stderr = f
	t.Cleanup(func() {
		termIsTerminal, termReadPassword, os.Stderr = origIs, origRead, origErr
		assert.NoError(t, f.Close())
	})
}

func TestPassphrasePrompt(t *testing.T) {
	t.Run("no terminal", func(t *testing.T) {
		withTerm(t, false, nil, nil)
		_, err := passphrasePrompt("/k/id_rsa")
		assert.ErrorContains(t, err, "stdin is not a terminal")
	})

	t.Run("reads the passphrase", func(t *testing.T) {
		withTerm(t, true, []byte("correct horse"), nil)
		got, err := passphrasePrompt("/k/id_rsa")
		require.NoError(t, err)
		assert.Equal(t, []byte("correct horse"), got)
	})

	t.Run("read failure names the key", func(t *testing.T) {
		withTerm(t, true, nil, errors.New("simulated read failure"))
		_, err := passphrasePrompt("/k/id_rsa")
		require.Error(t, err)
		assert.ErrorContains(t, err, "could not read passphrase")
		assert.ErrorContains(t, err, "/k/id_rsa", "the user must be told which key failed")
		assert.ErrorContains(t, err, "simulated read failure")
	})
}

// ---------------------------------------------------------------------------
// response-body close (no production seam needed: keysHTTPClient is already a var)
// ---------------------------------------------------------------------------

// errCloseBody serves a body that reads fine and fails to close.
type errCloseBody struct{ io.Reader }

func (errCloseBody) Close() error { return errors.New("simulated body close failure") }

type stubTransport struct{ body string }

func (s stubTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       errCloseBody{strings.NewReader(s.body)},
		Header:     make(http.Header),
	}, nil
}

// A body that fails to close is logged and otherwise ignored: the keys were
// already read, so failing the encryption over it would be a regression.
func TestFetchGitHubKeys_BodyCloseErrorIsNonFatal(t *testing.T) {
	orig := keysHTTPClient
	keysHTTPClient = &http.Client{Transport: stubTransport{body: "ssh-ed25519 CLOSEFAIL\n"}}
	t.Cleanup(func() { keysHTTPClient = orig })

	keys, err := fetchGitHubKeys(&Config{}, "octocat", discardLogger())
	require.NoError(t, err)
	assert.Equal(t, []string{"ssh-ed25519 CLOSEFAIL"}, keys,
		"a failed body close must not lose keys that were already read")
}
