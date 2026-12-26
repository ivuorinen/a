package cmd

import (
	"bytes"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, nil))
}

func TestParseKeyLines(t *testing.T) {
	got := parseKeyLines("ssh-ed25519 AAA\n\n  ssh-rsa BBB  \n")
	assert.Equal(t, []string{"ssh-ed25519 AAA", "ssh-rsa BBB"}, got)
	assert.Nil(t, parseKeyLines("\n   \n"), "blank body yields no keys")
}

func TestReadKeyCache(t *testing.T) {
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "octocat.keys")
	require.NoError(t, os.WriteFile(cachePath, []byte("ssh-ed25519 AAA\n"), 0o600))

	keys, ok := readKeyCache(cachePath, 60)
	require.True(t, ok, "fresh cache should be a hit")
	assert.Equal(t, []string{"ssh-ed25519 AAA"}, keys)

	// Age the file beyond the TTL: it must now miss.
	old := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(cachePath, old, old))
	_, ok = readKeyCache(cachePath, 60)
	assert.False(t, ok, "stale cache should miss")

	_, ok = readKeyCache(filepath.Join(dir, "missing.keys"), 60)
	assert.False(t, ok, "absent cache should miss")
}

func TestWriteKeyCache(t *testing.T) {
	// InitConfigPaths leaves the directory to the first write.
	dir := filepath.Join(t.TempDir(), "cache", "a")
	cachePath := filepath.Join(dir, "user.keys")
	writeKeyCache(cachePath, []byte("ssh-rsa X\n"), discardLogger())

	data, err := os.ReadFile(cachePath) // #nosec G304 -- test-controlled temp path
	require.NoError(t, err)
	assert.Equal(t, "ssh-rsa X\n", string(data))

	info, err := os.Stat(cachePath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "cache file must be 0600")
	info, err = os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm(), "cache directory must be 0700")
}

// A fresh cache entry must be served without any network access.
func TestFetchGitHubKeys_CacheHit(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cacheduser.keys"), []byte("ssh-ed25519 CACHED\n"), 0o600))

	cfg := &Config{CacheDir: dir, CacheTTLMinutes: 60}
	keys, err := fetchGitHubKeys(cfg, "cacheduser", discardLogger())
	require.NoError(t, err)
	assert.Equal(t, []string{"ssh-ed25519 CACHED"}, keys)
}

// parseRecipients accepts SSH public-key files and literal ssh key strings (as
// GitHub returns them); a full encrypt/decrypt round trip through the age library
// recovers the input and writes the plaintext 0600.
func TestParseRecipientsAndRoundTrip(t *testing.T) {
	dir := t.TempDir()
	priv, pub := makeSSHKey(t, dir)

	fromFile, err := parseRecipients([]string{pub})
	require.NoError(t, err)
	assert.Len(t, fromFile, 1, "recipient parsed from .pub file")

	pubBytes, err := os.ReadFile(pub) // #nosec G304 -- test temp path
	require.NoError(t, err)
	fromString, err := parseRecipients([]string{strings.TrimSpace(string(pubBytes))})
	require.NoError(t, err)
	assert.Len(t, fromString, 1, "recipient parsed from raw key string")

	plain := filepath.Join(dir, "msg.txt")
	require.NoError(t, os.WriteFile(plain, []byte("library secret"), 0o600))
	enc := filepath.Join(dir, "msg.age")
	require.NoError(t, encryptFile(plain, enc, fromFile))

	dec := filepath.Join(dir, "msg.dec")
	require.NoError(t, tryDecrypt(priv, dec, enc))
	got, err := os.ReadFile(dec) // #nosec G304 -- test temp path
	require.NoError(t, err)
	assert.Equal(t, "library secret", string(got))

	info, err := os.Stat(dec)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "decrypted output must be 0600")
}

func TestParseRecipients_Invalid(t *testing.T) {
	_, err := parseRecipients([]string{""})
	assert.ErrorContains(t, err, "empty recipient")

	_, err = parseRecipients([]string{"garbage-not-a-key"})
	assert.ErrorContains(t, err, `invalid recipient "garbage-not-a-key"`,
		"the rejected recipient must be named, or the user cannot tell which one failed")
}

// An age-keygen file names its public key only in a "# public key:" comment, so
// passing the file as a recipient reaches the secret key line. That one recipient
// must be refused without being quoted: every other invalid recipient is named in
// the error, and naming this one printed the secret key to the terminal.
func TestParseRecipients_SecretKeyIsRefusedUnquoted(t *testing.T) {
	id, err := age.GenerateHybridIdentity()
	require.NoError(t, err)
	secret := id.String()

	keyFile := filepath.Join(t.TempDir(), "key.txt")
	keygenOutput := "# created: 2026-12-06T00:00:00Z\n# public key: " + id.Recipient().String() + "\n" + secret + "\n"
	require.NoError(t, os.WriteFile(keyFile, []byte(keygenOutput), 0o600))

	for name, input := range map[string]string{"age-keygen file": keyFile, "literal key": secret} {
		_, err := parseRecipients([]string{input})
		require.Error(t, err, name)
		assert.ErrorContains(t, err, "secret key", name)
		assert.NotContains(t, err.Error(), secret, "%s: the secret key must never appear in the error", name)
	}
}

// An age1pq1 recipient, literal or in a recipients file, parses to a post-quantum
// HybridRecipient, and the file encrypted to it opens with the matching identity.
func TestParseRecipients_PostQuantum(t *testing.T) {
	id, err := age.GenerateHybridIdentity()
	require.NoError(t, err)
	pq := id.Recipient().String()
	dir := t.TempDir()
	recipientsFile := filepath.Join(dir, "recipients.txt")
	require.NoError(t, os.WriteFile(recipientsFile, []byte(pq+"\n"), 0o600))

	for name, input := range map[string]string{"literal": pq, "file": recipientsFile} {
		recips, err := parseRecipients([]string{input})
		require.NoError(t, err, name)
		require.Len(t, recips, 1, name)
		assert.IsType(t, &age.HybridRecipient{}, recips[0], name)
	}

	recips, err := parseRecipients([]string{pq})
	require.NoError(t, err)
	plain := filepath.Join(dir, "msg.txt")
	require.NoError(t, os.WriteFile(plain, []byte("pq secret"), 0o600))
	enc := filepath.Join(dir, "msg.age")
	require.NoError(t, encryptFile(plain, enc, recips))

	f, err := os.Open(enc) // #nosec G304 -- test temp path
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	r, err := age.Decrypt(f, id)
	require.NoError(t, err)
	got, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Equal(t, "pq secret", string(got))
}

// age refuses to mix post-quantum and classic recipients: the classic one would
// leave the file only as strong as itself. The refusal must fail closed, with an
// error and no output file.
func TestEncryptFile_MixedPostQuantumAndClassicFails(t *testing.T) {
	dir := t.TempDir()
	_, pub := makeSSHKey(t, dir)
	id, err := age.GenerateHybridIdentity()
	require.NoError(t, err)

	recips, err := parseRecipients([]string{pub, id.Recipient().String()})
	require.NoError(t, err)
	plain := filepath.Join(dir, "msg.txt")
	require.NoError(t, os.WriteFile(plain, []byte("data"), 0o600))
	enc := filepath.Join(dir, "msg.age")

	assert.ErrorContains(t, encryptFile(plain, enc, recips), "can't mix post-quantum and classic recipients")
	assert.NoFileExists(t, enc)
}

// After a successful encrypt to recipients that are not post-quantum, Encrypt warns
// on stderr: the JSON log is a file nobody watches during a run. AGE_PQC_WARNINGS,
// the opt-out the age and rage CLIs document, silences it. A post-quantum file and
// a failed encrypt get no warning.
func TestEncryptCmd_PostQuantumWarning(t *testing.T) {
	dir := t.TempDir()
	_, pub := makeSSHKey(t, dir)
	id, err := age.GenerateHybridIdentity()
	require.NoError(t, err)
	pq := id.Recipient().String()
	plain := filepath.Join(dir, "msg.txt")
	require.NoError(t, os.WriteFile(plain, []byte("data"), 0o600))

	// encrypt runs the command with AGE_PQC_WARNINGS set explicitly, so a value in
	// the developer's or CI's environment cannot decide the outcome.
	encrypt := func(t *testing.T, warnings string, recipients ...string) (out, stderr string, err error) {
		t.Helper()
		t.Setenv("AGE_PQC_WARNINGS", warnings)
		out = filepath.Join(t.TempDir(), "msg.age")
		var buf bytes.Buffer
		c := Encrypt(&Config{DefaultRecipients: recipients}, discardLogger())
		c.SetErr(&buf)
		require.NoError(t, c.Flags().Set("input", plain))
		require.NoError(t, c.Flags().Set("output", out))
		err = c.RunE(c, nil)
		return out, buf.String(), err
	}

	t.Run("classic recipient warns", func(t *testing.T) {
		out, stderr, err := encrypt(t, "", pub)
		require.NoError(t, err)
		assert.Contains(t, stderr, "Warning: "+out, "the warning must name the file it is about")
		assert.Contains(t, stderr, "not post-quantum")
		assert.Contains(t, stderr, "https://age-encryption.org/pq-warning")
	})
	t.Run("X25519 recipient warns", func(t *testing.T) {
		// A classic age public key from age's own test data (cmd/age/testdata/x25519.txt).
		// It is a public key, so the literal holds nothing secret.
		_, stderr, err := encrypt(t, "", "age1xmwwc06ly3ee5rytxm9mflaz2u56jjj36s0mypdrwsvlul66mv4q47ryef")
		require.NoError(t, err)
		assert.Contains(t, stderr, "not post-quantum")
	})
	t.Run("silenced", func(t *testing.T) {
		_, stderr, err := encrypt(t, "SILENCE_I_KNOW_ITS_NOT_SAFE", pub)
		require.NoError(t, err)
		assert.Empty(t, stderr)
	})
	t.Run("post-quantum recipient does not warn", func(t *testing.T) {
		_, stderr, err := encrypt(t, "", pq)
		require.NoError(t, err)
		assert.Empty(t, stderr)
	})
	t.Run("failed encrypt does not warn", func(t *testing.T) {
		out, stderr, err := encrypt(t, "", pub, pq)
		require.ErrorContains(t, err, "can't mix post-quantum and classic recipients")
		assert.Empty(t, stderr)
		assert.NoFileExists(t, out)
	})
}

// An empty recipient from config must surface parseRecipients's error through Encrypt's RunE.
func TestEncryptCmd_BuildArgsError(t *testing.T) {
	in := filepath.Join(t.TempDir(), "in.txt")
	require.NoError(t, os.WriteFile(in, []byte("data"), 0o600))

	c := Encrypt(&Config{DefaultRecipients: []string{""}}, discardLogger())
	require.NoError(t, c.Flags().Set("input", in))
	require.NoError(t, c.Flags().Set("output", filepath.Join(t.TempDir(), "o.txt")))
	assert.ErrorContains(t, c.RunE(c, nil), "empty recipient")
}

// The name is matched in any case: on a case-insensitive volume, macOS's
// default, a Config.yaml directory is found at config.yaml.
func TestWriteKeyCache_NoDirectoryNamedLikeAConfig(t *testing.T) {
	for _, name := range []string{"config.yaml", "Config.YAML"} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), name)
			var logged bytes.Buffer
			writeKeyCache(filepath.Join(dir, "a", "u.keys"), []byte("ssh-rsa X\n"),
				slog.New(slog.NewTextHandler(&logged, nil)))
			assert.NoDirExists(t, dir)
			assert.Contains(t, logged.String(), "XDG_CACHE_HOME", "the warning must name the setting to change")
		})
	}
}

// Caching is best effort: neither failure may stop an encryption that already
// has the keys, and each must say why the next one goes to the network again.
func TestWriteKeyCache_ErrorIsNonFatal(t *testing.T) {
	for name, cachePath := range map[string]string{
		"directory cannot be created": filepath.Join(blockedPath(t), "u.keys"),
		"file cannot be written":      t.TempDir(),
	} {
		t.Run(name, func(t *testing.T) {
			var logged bytes.Buffer
			writeKeyCache(cachePath, []byte("ssh-rsa X\n"), slog.New(slog.NewTextHandler(&logged, nil)))
			assert.Contains(t, logged.String(), "Failed to cache GitHub keys")
			assert.NoFileExists(t, cachePath)
		})
	}
}
