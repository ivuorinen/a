package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"filippo.io/age"
	"filippo.io/age/agessh"
	"github.com/spf13/cobra"
)

// resolveIO determines the input and output files for the encrypt/decrypt
// commands. Input comes from --input or the first positional arg; when --output
// is omitted it is derived from the input via deriveOutput. Both must resolve to
// non-empty values and the input file must exist.
//
// It returns the positional args it did not consume. Callers must take their own
// positionals from that remainder, never from a fixed index: --input changes
// which slot each argument lands in, and reading args[1] unconditionally made
// `encrypt -i file user` discard the requested recipient and exit 0.
func resolveIO(
	cmd *cobra.Command,
	args []string,
	deriveOutput func(string) string,
) (input, output string, rest []string, err error) {
	input, _ = cmd.Flags().GetString("input")
	rest = args
	if input == "" && len(rest) > 0 {
		input, rest = rest[0], rest[1:]
	}
	output, _ = cmd.Flags().GetString("output")
	if output == "" && input != "" {
		output = deriveOutput(input)
	}
	if input == "" {
		return "", "", nil, fmt.Errorf("input file is required")
	}
	if output == "" {
		return "", "", nil, fmt.Errorf("output file is required")
	}
	if _, err := os.Stat(input); err != nil {
		return "", "", nil, fmt.Errorf("input file does not exist: %w", err)
	}
	return input, output, rest, nil
}

// ensureWritableOutput refuses to replace an existing output file unless force is
// set.
//
// encryptFile and tryDecrypt both finish with os.Rename, which replaces the
// destination unconditionally. Since both commands *derive* the output path by
// default, the destructive case is the common one: the user names one file and
// the tool picks a target that often already exists. Without this check,
// re-encrypting destroys the previous ciphertext and decrypting reverts a newer
// plaintext, both silently and with exit 0.
//
// This is a convenience check, not a lock: the file can appear between the Stat
// and the Rename. That race is acceptable for a single-user CLI, and the check
// still converts the everyday accident into an error.
func ensureWritableOutput(output string, force bool) error {
	if force {
		return nil
	}
	_, err := os.Stat(output)
	if err == nil {
		return fmt.Errorf("output file %s already exists; pass --force to overwrite", output)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("checking output %s: %w", output, err)
	}
	return nil
}

// Encrypt returns a cobra.Command that encrypts files using age, supporting GitHub key fetching.
func Encrypt(cfg *Config, log *slog.Logger) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "encrypt [input] [github-user]",
		Aliases: []string{"e"},
		Short:   "Encrypt a file (output defaults to <input>.age)",
		Args:    cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			input, output, rest, err := resolveIO(cmd, args, func(in string) string { return in + ".age" })
			if err != nil {
				return err
			}
			force, _ := cmd.Flags().GetBool("force")
			if err := ensureWritableOutput(output, force); err != nil {
				return err
			}
			recipients, _ := cmd.Flags().GetStringSlice("recipient")
			ghUserFlag, _ := cmd.Flags().GetString("github-user")
			if ghUserFlag == "" && len(rest) > 0 {
				ghUserFlag, rest = rest[0], rest[1:]
			}
			// An argument the command cannot place is an error, not a discard:
			// silently dropping it produced a file without the requested recipient.
			if len(rest) > 0 {
				return fmt.Errorf("unexpected argument %q", rest[0])
			}

			allRecipients, ghUser, err := collectRecipients(cfg, recipients, ghUserFlag, log)
			if err != nil {
				return err
			}
			if len(allRecipients) == 0 {
				return fmt.Errorf("at least one recipient is required")
			}

			recips, err := parseRecipients(allRecipients)
			if err != nil {
				return err
			}

			log.Info("Encrypting file",
				"input", input,
				"output", output,
				"recipients", allRecipients,
				"githubUser", ghUser)

			if err := encryptFile(input, output, recips); err != nil {
				log.Error("Encryption failed", "error", err)
				return fmt.Errorf("encryption failed: %w", err)
			}

			log.Info("Encryption successful")
			warnNotPostQuantum(cmd.ErrOrStderr(), output, recips)
			return nil
		},
	}
	cmd.Flags().StringP("input", "i", "", "Input file to encrypt")
	cmd.Flags().StringP("output", "o", "", "Output file for encrypted data")
	cmd.Flags().StringSliceP("recipient", "r", []string{}, "Recipient public key file or string")
	cmd.Flags().String("github-user", "", "GitHub username to fetch public keys for encryption")
	cmd.Flags().BoolP("force", "f", false, "Overwrite the output file if it already exists")
	return cmd
}

// pqcSilence is the AGE_PQC_WARNINGS value with which the age and rage CLIs silence
// their post-quantum warning; a honors the same opt-out.
const pqcSilence = "SILENCE_I_KNOW_ITS_NOT_SAFE"

// warnNotPostQuantum tells the user, on w, that output was just encrypted to
// recipients that are not post-quantum (SSH or X25519 keys), so a future quantum
// computer could decrypt it. age refuses to mix the two kinds, so after a
// successful encrypt either every recipient is post-quantum or none is.
//
// w is the command's stderr, not the JSON log: the log is a file nobody watches
// during a run. A failed write is ignored, because the file has already been
// renamed into place and failing the command would report a written file as a
// failed encryption.
func warnNotPostQuantum(w io.Writer, output string, recips []age.Recipient) {
	if os.Getenv("AGE_PQC_WARNINGS") == pqcSilence {
		return
	}
	classic := slices.ContainsFunc(recips, func(r age.Recipient) bool {
		_, pq := r.(*age.HybridRecipient)
		return !pq
	})
	if !classic {
		return
	}
	_, _ = fmt.Fprintf(w, "Warning: %s could be decrypted by a future quantum computer: its recipients are "+
		"SSH or X25519 keys, which are not post-quantum. See https://age-encryption.org/pq-warning\n", output)
}

// collectRecipients gathers recipients from config defaults, the --recipient flag,
// and (when a GitHub user is set) that user's published keys. It returns the
// recipient list and the resolved GitHub username.
//
// A requested GitHub user that yields no keys is an error, not a warning. Failing
// open here produced a file the intended recipient could not open, with exit 0 and
// nothing on stderr: an invalid username, a 404, or a network blip silently
// narrowed the recipient set to whatever default_recipients held. A user who then
// deleted the plaintext had destroyed data the recipient could never recover.
func collectRecipients(
	cfg *Config,
	recipients []string,
	ghUserFlag string,
	log *slog.Logger,
) ([]string, string, error) {
	allRecipients := slices.Concat(cfg.DefaultRecipients, recipients)

	ghUser := ghUserFlag
	if ghUser == "" && cfg.GitHubUser != "" {
		ghUser = cfg.GitHubUser
	}
	if ghUser == "" {
		return allRecipients, "", nil
	}

	// A valid username is safe to interpolate into the keys URL and cache filename.
	if !githubUsernameRE.MatchString(ghUser) {
		return nil, ghUser, fmt.Errorf("invalid GitHub username %q", ghUser)
	}
	keys, err := fetchGitHubKeys(cfg, ghUser, log)
	if err != nil {
		return nil, ghUser, fmt.Errorf("%w; refusing to encrypt without the requested recipient", err)
	}
	if len(keys) == 0 {
		return nil, ghUser, fmt.Errorf(
			"no public keys found for GitHub user %q; refusing to encrypt without the requested recipient", ghUser)
	}
	return append(allRecipients, keys...), ghUser, nil
}

// githubUsernameRE matches a valid GitHub username (alphanumerics and hyphens, no
// leading/trailing hyphen, max 39 chars).
var githubUsernameRE = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,37}[a-zA-Z0-9])?$`)

// githubKeysURL builds the URL serving a user's published SSH keys. It is a package
// variable so tests can redirect it to a local server.
var githubKeysURL = func(ghUser string) string {
	return fmt.Sprintf("https://github.com/%s.keys", ghUser)
}

// keysHTTPClient bounds how long a GitHub key fetch may block; a slow or hostile
// server must not hang the CLI indefinitely.
var keysHTTPClient = &http.Client{Timeout: 30 * time.Second}

// maxKeysResponseBytes caps the GitHub .keys response we will read into memory.
// Real responses are a few KB; the cap prevents a huge/hostile response from
// exhausting memory. A user with more than this many keys is not a real case.
const maxKeysResponseBytes = 1 << 20 // 1 MiB

// fetchGitHubKeys returns the SSH public keys published at github.com/<ghUser>.keys.
//
// Results are cached under cfg.CacheDir for cfg.CacheTTLMinutes so repeated
// encryptions do not hit the network every time. A non-positive TTL or an empty
// cache dir disables caching. ghUser must already be validated by the caller.
//
// A failed fetch is returned as an error naming its cause, not as an empty key
// list: collapsing a 404 (no such user), a timeout or a rate limit into "no
// public keys found" sent users to ask the recipient to upload a key when the
// username was mistyped or the network was down. An empty list with a nil error
// means the account exists and has published no keys.
func fetchGitHubKeys(cfg *Config, ghUser string, log *slog.Logger) ([]string, error) {
	cachePath := ""
	if cfg.CacheDir != "" && cfg.CacheTTLMinutes > 0 {
		cachePath = filepath.Join(cfg.CacheDir, ghUser+".keys")
		if keys, ok := readKeyCache(cachePath, cfg.CacheTTLMinutes); ok {
			log.Debug("Using cached GitHub keys", "user", ghUser)
			return keys, nil
		}
	}

	// The host is fixed by githubKeysURL and ghUser is regex-validated by the
	// caller, so the URL is not attacker-steerable.
	resp, err := keysHTTPClient.Get(githubKeysURL(ghUser))
	if err != nil {
		return nil, fmt.Errorf("fetching keys for GitHub user %q: %w", ghUser, err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			log.Warn("Failed to close GitHub keys response body", "error", closeErr)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetching keys for GitHub user %q: %s", ghUser, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxKeysResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("reading keys for GitHub user %q: %w", ghUser, err)
	}
	// Only cache a response that carries keys. GitHub answers 200 with an empty
	// body for an account that exists but has published none (404 is reserved
	// for an account that does not), and readKeyCache reads an empty file back
	// as a valid hit -- so caching it pinned "no public keys found for GitHub
	// user" for the whole TTL, with no network request, long after the
	// recipient uploaded a key. An empty response costs one request per attempt
	// instead, which is the right price for a state the user is fixing.
	if cachePath != "" && len(bytes.TrimSpace(body)) > 0 {
		writeKeyCache(cachePath, body, log)
	}
	return parseKeyLines(string(body)), nil
}

// parseKeyLines splits a GitHub .keys response into non-empty, trimmed key lines.
func parseKeyLines(body string) []string {
	var keys []string
	for line := range strings.SplitSeq(body, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			keys = append(keys, line)
		}
	}
	return keys
}

// readKeyCache returns cached keys when cachePath exists and is younger than
// ttlMinutes. The boolean is false when the cache is missing, stale, or unreadable.
func readKeyCache(cachePath string, ttlMinutes int) ([]string, bool) {
	info, err := os.Stat(cachePath)
	if err != nil {
		return nil, false
	}
	// Clamped: a value written straight into config.yaml bypasses setConfigKey's
	// range check, and an unclamped multiplication wraps to a negative duration
	// that reads as "always stale". A negative ttlMinutes passes through
	// unchanged, which is the documented way to disable caching.
	if time.Since(info.ModTime()) > time.Duration(min(ttlMinutes, maxCacheTTLMinutes))*time.Minute {
		return nil, false
	}
	// #nosec G304 -- cachePath is cfg.CacheDir (userDir-derived) joined with a validated GitHub username
	data, err := os.ReadFile(cachePath)
	if err != nil {
		return nil, false
	}
	return parseKeyLines(string(data)), true
}

// writeKeyCache stores the raw .keys response, creating the cache directory on
// first use; failures are non-fatal (best effort).
//
// Through writeAtomic rather than os.WriteFile: readKeyCache takes any file
// younger than the TTL as a hit, and os.WriteFile truncates in place, so a
// concurrent encrypt to the same user could read the cache empty (and fail) or
// half-written (and encrypt to a subset of the user's keys).
func writeKeyCache(cachePath string, body []byte, log *slog.Logger) {
	err := makeCacheDir(filepath.Dir(cachePath))
	if err == nil {
		err = writeAtomic(cachePath, ".keys-*", writeBytes(body))
	}
	if err != nil {
		log.Warn("Failed to cache GitHub keys", "path", cachePath, "error", err)
	}
}

// makeCacheDir creates the cache directory unless that could put a directory
// where a config is looked for, which breaks every later run.
//
// It checks names, not the config paths: on darwin there are several, creating
// ~/.config changes which one is used, and a symlink can lead to any of them.
// Case is ignored because the default macOS volume ignores it.
func makeCacheDir(dir string) error {
	if slices.ContainsFunc(strings.Split(dir, string(filepath.Separator)), func(name string) bool {
		return strings.EqualFold(name, configFileName)
	}) {
		return fmt.Errorf("%s has a directory named %s; set XDG_CACHE_HOME to another directory", dir, configFileName)
	}
	return os.MkdirAll(dir, 0o700)
}

// linesForInput resolves a single parseRecipients entry into candidate lines:
// the literal string itself, or the lines of a file when the entry names one.
func linesForInput(in string) ([]string, error) {
	// #nosec G703 -- recipient path is user-provided by design (config/flags/GitHub)
	if info, statErr := os.Stat(in); statErr == nil && !info.IsDir() {
		// #nosec G304 G703 -- recipient path is user-provided by design (config/flags/GitHub)
		data, readErr := os.ReadFile(in)
		if readErr != nil {
			return nil, fmt.Errorf("reading recipient file %s: %w", in, readErr)
		}
		return strings.Split(string(data), "\n"), nil
	}
	return []string{in}, nil
}

// parseRecipients resolves each input into one or more age recipients. An input
// is either a public-key file (an SSH .pub file or a recipients file, one key per
// line) or a literal recipient string (an "ssh-..." key line, a post-quantum
// "age1pq1..." key, or a classic "age1..." key).
func parseRecipients(inputs []string) ([]age.Recipient, error) {
	var recipients []age.Recipient
	for _, in := range inputs {
		if in == "" {
			return nil, fmt.Errorf("invalid argument for encryption: empty recipient")
		}
		lines, err := linesForInput(in)
		if err != nil {
			return nil, err
		}
		for _, line := range lines {
			if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			// An age-keygen file names its public key only in a "# public key:"
			// comment, so passing that file as a recipient reaches its secret key
			// line. The error below quotes the rejected line (and age's own parser
			// quotes it again), which printed the secret key to the terminal.
			if strings.HasPrefix(line, "AGE-SECRET-KEY-") {
				return nil, errors.New("invalid recipient: found an age secret key, not a public key; " +
					"pass its public key instead (age-keygen -y <file> prints it)")
			}
			r, err := parseRecipient(line)
			if err != nil {
				return nil, fmt.Errorf("invalid recipient %q: %w", line, err)
			}
			recipients = append(recipients, r)
		}
	}
	if len(recipients) == 0 {
		return nil, fmt.Errorf("no valid recipients found")
	}
	return recipients, nil
}

// parseRecipient parses a single recipient line: an SSH public key ("ssh-..."), a
// post-quantum age recipient ("age1pq1...") or a classic X25519 one ("age1...").
// The age1pq1 case must come before the default: those keys also begin with "age1".
//
// age v1.4.0 deprecates the SSH and X25519 parsers because neither key type is
// post-quantum, and offers no replacement for either: SSH keys have no post-quantum
// form at all (https://age-encryption.org/pq-warning). The deprecation changes no
// runtime behavior, and encrypting to a GitHub user's SSH keys is what this tool is
// for, so both stay supported and the two SA1019 reports are suppressed on their
// lines. Encrypt tells the user instead: see warnNotPostQuantum.
func parseRecipient(s string) (age.Recipient, error) {
	switch {
	case strings.HasPrefix(s, "ssh-"):
		return agessh.ParseRecipient(s) //nolint:staticcheck // SA1019: deliberate, see the doc comment
	case strings.HasPrefix(s, "age1pq1"):
		return age.ParseHybridRecipient(s)
	default:
		return age.ParseX25519Recipient(s) //nolint:staticcheck // SA1019: deliberate, see the doc comment
	}
}

// encryptFile encrypts input to output for the given recipients, writing the age
// file with 0600 permissions.
//
// It writes through writeAtomic (as tryDecrypt does): a failed or partial
// encryption never truncates a pre-existing file or leaves a half-written .age at
// the target path.
func encryptFile(input, output string, recipients []age.Recipient) error {
	// #nosec G304 -- input path is a validated CLI flag/argument
	in, err := os.Open(input)
	if err != nil {
		return fmt.Errorf("opening input: %w", err)
	}
	defer func() { _ = in.Close() }()

	return writeAtomic(output, ".a-encrypt-*", func(tmp io.Writer) error {
		w, err := age.Encrypt(tmp, recipients...)
		if err != nil {
			return fmt.Errorf("initializing encryption: %w", err)
		}
		if _, err := io.Copy(w, in); err != nil {
			return fmt.Errorf("writing ciphertext: %w", err)
		}
		// The age writer buffers the last chunk; only Close flushes it, and it
		// must succeed before writeAtomic closes and renames the temp file.
		if err := w.Close(); err != nil {
			return fmt.Errorf("finalizing encryption: %w", err)
		}
		return nil
	})
}
