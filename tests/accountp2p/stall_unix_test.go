//go:build integration && unix

package accountp2p_test

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// Pause only the standalone child of this test after its DRPC connection is
// established. The client sends a real request and must release that attempt on
// timeout before another route can finish.
func pauseFixtureNode(t *testing.T, dir string) func() {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "node.pid"))
	require.NoError(t, err)
	pid, err := strconv.Atoi(string(data))
	require.NoError(t, err)
	p, err := os.FindProcess(pid)
	require.NoError(t, err)
	require.NoError(t, p.Signal(syscall.SIGSTOP))
	return func() { require.NoError(t, p.Signal(syscall.SIGCONT)) }
}
