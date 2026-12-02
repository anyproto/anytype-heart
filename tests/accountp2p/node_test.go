//go:build integration

package accountp2p_test

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// startNode creates a fresh network for the public share and join operations.
// All data belongs to this test. Only a loopback-bound standalone node should
// be supplied. The test shuts it down before either test attachment is uploaded.
func startNode(t *testing.T, dir string) (network []byte, stop func()) {
	t.Helper()
	bin := os.Getenv("ACCOUNT_P2P_NODE_BINARY")
	mongo := os.Getenv("ACCOUNT_P2P_MONGO_BIN")
	redis := os.Getenv("ACCOUNT_P2P_REDIS_ROOT")
	if bin == "" || mongo == "" || redis == "" {
		t.Skip("joined-Space fixture requires ACCOUNT_P2P_NODE_BINARY, ACCOUNT_P2P_MONGO_BIN and ACCOUNT_P2P_REDIS_ROOT")
	}
	// Hold all five reservations together so the OS cannot reuse one number
	// for two listeners in this fixture.
	var reservations []net.Listener
	var ports []int
	for range 5 {
		l, e := net.Listen("tcp4", "127.0.0.1:0")
		require.NoError(t, e)
		reservations = append(reservations, l)
		ports = append(ports, l.Addr().(*net.TCPAddr).Port)
	}
	for _, l := range reservations {
		require.NoError(t, l.Close())
	}
	mongoPort, redisPort, tcp, udp, status := ports[0], ports[1], ports[2], ports[3], ports[4]
	addr := func(p int) string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(p)) }
	for _, name := range []string{"mongo", "redis", "export"} {
		require.NoError(t, os.Mkdir(filepath.Join(dir, name), 0700))
	}
	start := func(name, file string, args ...string) func() {
		f, e := os.Create(filepath.Join(dir, name+".log"))
		require.NoError(t, e)
		cmd := exec.Command(file, args...)
		cmd.Dir = dir
		cmd.Stdout, cmd.Stderr = f, f
		require.NoError(t, cmd.Start())
		if name == "anysync" {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "node.pid"), []byte(strconv.Itoa(cmd.Process.Pid)), 0600))
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait(); _ = f.Close() }()
		var once sync.Once
		stop := func() {
			once.Do(func() {
				_ = cmd.Process.Signal(os.Interrupt)
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					_ = cmd.Process.Kill()
					<-done
				}
			})
		}
		t.Cleanup(stop)
		return stop
	}
	start("mongod", filepath.Join(mongo, "mongod"), "--bind_ip", "127.0.0.1", "--port", strconv.Itoa(mongoPort), "--replSet", "test", "--dbpath", filepath.Join(dir, "mongo"), "--nounixsocket", "--wiredTigerCacheSizeGB", "0.25", "--oplogSize", "64")
	start("redis", filepath.Join(redis, "bin", "redis-server"), "--bind", "127.0.0.1", "--port", strconv.Itoa(redisPort), "--dir", filepath.Join(dir, "redis"), "--appendonly", "no", "--save", "", "--loadmodule", filepath.Join(redis, "lib", "redisbloom.so"))
	for service, p := range map[string]int{"MongoDB": mongoPort, "Redis": redisPort} {
		require.EventuallyWithT(t, func(check *assert.CollectT) {
			conn, err := net.DialTimeout("tcp", addr(p), time.Second)
			if assert.NoError(check, err) {
				_ = conn.Close()
			}
		}, 60*time.Second, 100*time.Millisecond, "%s loopback listener", service)
	}
	shell := func(js string) error {
		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, filepath.Join(mongo, "mongo"), "--norc", "--quiet", "--host", "127.0.0.1", "--port", strconv.Itoa(mongoPort), "--eval", js)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("mongo shell: %w: %s", err, out)
		}
		return nil
	}
	initReplica := fmt.Sprintf("var res=db.adminCommand({replSetInitiate:{_id:'test',members:[{_id:0,host:'%s'}]}}); quit(res.ok || res.codeName === 'AlreadyInitialized' ? 0 : 1)", addr(mongoPort))
	require.EventuallyWithT(t, func(check *assert.CollectT) { assert.NoError(check, shell(initReplica)) }, 100*time.Second, time.Second)
	require.EventuallyWithT(t, func(check *assert.CollectT) { assert.NoError(check, shell("quit(db.isMaster().ismaster ? 0 : 1)")) }, 60*time.Second, 200*time.Millisecond)
	write := func(name, value string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(value), 0600))
		return p
	}
	mongoURI := write("mongo-uri", "mongodb://"+addr(mongoPort)+"/?replicaSet=test&directConnection=true")
	redisURI := write("redis-uri", "redis://"+addr(redisPort)+"/0")
	config := write("runtime.yml", fmt.Sprintf("configVersion: 1\nsync:\n  host: 127.0.0.1\n  tcpPort: %d\n  udpPort: %d\nstatus:\n  listen: %s\nstores:\n  mongoURIFile: %s\n  redisURIFile: %s\n  fileBackend: flatfs\n", tcp, udp, addr(status), mongoURI, redisURI))
	export := filepath.Join(dir, "export", "network.yaml")
	args := []string{"-settings", config, "-identity-dir", filepath.Join(dir, "identity"), "-sync-dir", filepath.Join(dir, "trees"), "-files-dir", filepath.Join(dir, "files"), "-nodeconf-dir", filepath.Join(dir, "nodeconf"), "-export", export}
	init := exec.Command(bin, append([]string{"init"}, args...)...)
	init.Dir = dir
	out, err := init.CombinedOutput()
	require.NoError(t, err, string(out))
	stop = start("anysync", bin, append([]string{"start"}, args...)...)
	client := http.Client{Timeout: time.Second}
	require.Eventually(t, func() bool {
		r, e := client.Get("http://" + addr(status) + "/readyz")
		if e != nil {
			return false
		}
		_ = r.Body.Close()
		return r.StatusCode == http.StatusOK
	}, 45*time.Second, 200*time.Millisecond)
	data, err := os.ReadFile(export)
	require.NoError(t, err)
	return data, stop
}
