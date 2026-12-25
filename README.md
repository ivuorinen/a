# a — age encryption wrapper

A small CLI that encrypts and decrypts files with your SSH keys or age keys —
post-quantum ones included — using the
[age](https://github.com/FiloSottile/age) format. age is built in as a Go
library, so **no external `age` binary is needed** — one self-contained tool.
It can pull recipients' public keys straight from GitHub, keeps settings in a
YAML config, and caches fetched keys locally. Files are fully interoperable with
the standard `age` CLI.

## Install

Builds for Linux, macOS, FreeBSD, OpenBSD, and NetBSD. Windows is not supported.
No runtime dependencies.

**Download a binary** — take the archive for your platform from the
[latest release](https://github.com/ivuorinen/a/releases/latest), unpack it, and
put `a` on your `PATH`.

**Linux packages** — `.deb`, `.rpm`, and `.apk` are attached to every release:

```bash
sudo dpkg -i a_<version>_linux_amd64.deb
sudo rpm -i a_<version>_linux_amd64.rpm
sudo apk add --allow-untrusted ./a_<version>_linux_amd64.apk
```

**With Go** (requires Go 1.26+):

```bash
go install github.com/ivuorinen/a@latest
```

**From source**:

```bash
go build -o a
sudo mv a /usr/local/bin/   # optional
```

### Verifying a download

Release checksums are keyless-signed with cosign via Sigstore. Download
`checksums.txt` and `checksums.txt.sigstore.json`, then:

```bash
cosign verify-blob checksums.txt \
  --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp 'https://github.com/ivuorinen/a/.*' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

Releases up to v1.0.0 ship `checksums.txt.sig` and `checksums.txt.pem` instead
of the bundle; pass `--signature checksums.txt.sig --certificate
checksums.txt.pem` in place of `--bundle` for those.

That authenticates `checksums.txt` itself. It says nothing about the archive you
downloaded until you check that against it:

```bash
sha256sum --ignore-missing --check checksums.txt
```

`--ignore-missing` skips the platforms you did not download; it still exits
nonzero if nothing was verified. Without GNU coreutils (macOS, BSD), check the
one archive you did download — substitute its own platform suffix for the
`darwin_arm64` in the example:

```bash
grep a_<version>_darwin_arm64.tar.gz checksums.txt | shasum -a 256 -c -
```

## Commands

| Command | Alias | Description |
| --- | --- | --- |
| `config [set\|rem\|show]` | `c` | View or change settings; bare `config` prints the commands and current config |
| `encrypt [input] [github-user]` | `e` | Encrypt a file; output defaults to `<input>.age` |
| `decrypt [input]` | `d` | Decrypt a file; output defaults to `<input>` without `.age` |
| `completion [bash\|zsh\|fish\|powershell]` | | Print a shell-completion script |

Add `-v` for verbose (debug) logging, and `--version` to print the build version
(quote it in bug reports). The long flag form still works:
`encrypt -i in -o out -r key.pub --github-user octocat`,
`decrypt -i in -o out --ssh-key key`.

`encrypt` and `decrypt` refuse to replace an existing output file; pass `-f` /
`--force` to overwrite. Naming a GitHub user whose keys cannot be fetched is an
error, not a warning — `a` will not produce a file the requested recipient
cannot open.

## Example

```bash
# 1. Have an SSH key (create one if needed)
ssh-keygen -t ed25519 -f ~/.ssh/id_ed25519 -N ''

# 2. Configure: private key for decrypting, your public key as a default recipient
a config set ssh_key_path ~/.ssh/id_ed25519
a config set default_recipients ~/.ssh/id_ed25519.pub   # comma-separate for several

# 3. Encrypt to the configured recipients -> message.txt.age
a e message.txt
a e message.txt octocat        # also encrypt to github.com/octocat.keys

# 4. Decrypt -> message.txt (written 0600)
a d message.txt.age
```

`a c show` prints the current config; `a config rem <key>` resets one key.

## Configuration

Stored at `$XDG_CONFIG_HOME/a/config.yaml`, and created with defaults on first
run. Without `$XDG_CONFIG_HOME` it is `~/.config/a/config.yaml`, or on a Mac
with no `~/.config` directory, `~/Library/Application Support/a/config.yaml`.
Releases up to v1.1.0 used `~/.config/a/config.yaml` on macOS even with the
variable set; the first run with it pointing elsewhere moves that file there.
A config in `~/Library/Application Support/a/` moves the same way once a
`~/.config` directory exists. A symlink is moved as a copy of the file it
points to, which stays where it is. The file, and an old one before it is
moved, must not be group- or other-accessible: any bit set in the group or
other triplet — not just the read bits — makes `a` refuse to run and print
the `chmod` to apply.

| Key | Description |
| --- | --- |
| `ssh_key_path` | SSH private key or age identity file used for decryption; if empty, `~/.ssh/id_*` keys are tried in turn |
| `github_user` | Default GitHub user whose published keys are added as recipients |
| `default_recipients` | Public-key files or key strings (`ssh-…`, `age1pq1…`, `age1…`) always added as recipients |
| `cache_ttl_minutes` | Lifetime of cached GitHub keys, in minutes. Default `120`, which `a config rem cache_ttl_minutes` restores; zero or negative disables caching entirely |
| `log_file_path` | JSON log of every encrypt and decrypt, including file paths and recipients (see below) |

The log defaults to `$XDG_STATE_HOME/a/cli.log` (`~/.local/state/a/cli.log`),
is created with mode `0600`, and is rolled to `cli.log.1` past 5 MiB. Point
`log_file_path` at `/dev/null` to keep no record.

Fetched GitHub keys are cached (mode `0600`) at `$XDG_CACHE_HOME/a/<user>.keys`
(without the variable, `~/.cache/a/`, or on a Mac with no `~/.cache` directory,
`~/Library/Caches/a/`) for `cache_ttl_minutes`, avoiding a network request on
every encryption. Delete the file to force a refresh before the TTL expires.

## Post-quantum keys

SSH keys and classic `age1…` keys are not post-quantum: a file encrypted to them
could be decrypted by a future quantum computer. After encrypting to such keys,
`a` prints a warning on stderr:

```text
Warning: message.txt.age could be decrypted by a future quantum computer: its recipients are SSH or X25519 keys, which are not post-quantum. See https://age-encryption.org/pq-warning
```

Set `AGE_PQC_WARNINGS=SILENCE_I_KNOW_ITS_NOT_SAFE` to silence it; the `age` and
`rage` CLIs honor the same setting.

SSH keys have no post-quantum form, so encrypting to a GitHub user's published
keys always prints the warning. For post-quantum encryption, use an age key pair
from `age-keygen`, which generates post-quantum keys by default from age v1.4.0:

```bash
age-keygen -o key.txt                       # the identity file: keep it private
age-keygen -y key.txt > key.pub             # its public key, age1pq1…
a config set ssh_key_path key.txt           # decrypt with the identity file
a config set default_recipients key.pub     # encrypt to the public key
```

- `--ssh-key` and `ssh_key_path` take an age identity file as well as an SSH
  key. With neither set, `decrypt` only tries `~/.ssh/id_*`, so name the
  identity file.
- age refuses to encrypt one file to post-quantum and classic keys together,
  since the classic key would leave the file only as strong as itself. A
  post-quantum recipient next to `github_user` or an SSH default recipient makes
  `encrypt` fail; drop one of them.
- Give the public key as the recipient, never `key.txt` itself: `a` refuses a
  secret key passed as a recipient, without printing it.
- Passphrase-encrypted identity files are not supported.

See [age and post-quantum cryptography](https://age-encryption.org/pq-warning)
for the background.

## Development

See [CONTRIBUTING.md](CONTRIBUTING.md) for the toolchain, the checks a pull
request must pass, and the commit message format.

## License

MIT — see [LICENSE.md](LICENSE.md).
