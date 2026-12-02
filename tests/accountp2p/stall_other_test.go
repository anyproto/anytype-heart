//go:build integration && !unix

package accountp2p_test

import "testing"

func pauseFixtureNode(t *testing.T, dir string) func() {
	t.Skip("the stalled-node comparison requires a Unix process suspend signal")
	return func() {}
}
