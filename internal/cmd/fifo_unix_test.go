//go:build unix

package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Two first runs with different XDG_CONFIG_HOMEs share the old config but not
// cfgFile, so one can remove it while the other has nothing at its own path yet.
// Settings the other has already read must be published, not dropped for
// defaults. The old config is a named pipe here because a read from one lasts
// until the writer closes it, which puts the removal in the middle of the read.
func TestBootstrapConfig_RemovedForAnotherPath(t *testing.T) {
	const settings = "log_file_path: /dev/null\n"
	legacy := legacyConfig(t)
	require.NoError(t, os.Remove(legacy))
	require.NoError(t, syscall.Mkfifo(legacy, 0o600))

	removed := make(chan error, 1)
	go func() {
		w, err := os.OpenFile(legacy, os.O_WRONLY, 0) // #nosec G304 -- test temp path
		if err != nil {
			removed <- err
			return
		}
		err = os.Remove(legacy)
		_, writeErr := w.WriteString(settings)
		removed <- errors.Join(err, writeErr, w.Close())
	}()

	cfgFile := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, bootstrapConfig("darwin", cfgFile))
	require.NoError(t, <-removed)
	data, err := os.ReadFile(cfgFile) // #nosec G304 -- test temp path
	require.NoError(t, err)
	assert.Equal(t, settings, string(data))
}
