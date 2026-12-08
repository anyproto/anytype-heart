package filedownloader

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/commonfile/fileblockstore"
	blocks "github.com/ipfs/go-block-format"
	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/files/filestorage/rpcstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// fakeDeviceBlocks is the connected own devices and the root blocks they hold.
type fakeDeviceBlocks struct {
	mu        sync.Mutex
	connected int
	holds     map[cid.Cid]bool
	err       error
	requests  [][]cid.Cid
}

func (f *fakeDeviceBlocks) DevicesHaveBlocks(_ context.Context, _ string, cids []cid.Cid) ([]cid.Cid, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, cids)
	if f.err != nil {
		return nil, 0, f.err
	}
	if f.connected == 0 {
		return nil, 0, nil
	}
	var have []cid.Cid
	for _, c := range cids {
		if f.holds[c] {
			have = append(have, c)
		}
	}
	return have, f.connected, nil
}

func (f *fakeDeviceBlocks) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

type unbackedFixture struct {
	*unbackedLane
	devices *fakeDeviceBlocks
	clock   time.Time
	// queued collects the tasks handed to the workers
	queuedMu sync.Mutex
	queued   []downloadTask
}

func newUnbackedFixture(t *testing.T) *unbackedFixture {
	t.Helper()
	d := New().(*service).newDownloader(0)
	t.Cleanup(d.stop)
	fx := &unbackedFixture{
		devices: &fakeDeviceBlocks{connected: 1, holds: map[cid.Cid]bool{}},
		clock:   time.Unix(1_000_000, 0),
	}
	fx.unbackedLane = newUnbackedLane(d, fx.devices, 0)
	fx.now = func() time.Time { return fx.clock }
	d.unbacked = fx.unbackedLane
	// stands in for the manager: takes what the prober hands over
	go func() {
		for {
			select {
			case <-d.ctx.Done():
				return
			case task := <-d.addTaskCh:
				fx.queuedMu.Lock()
				fx.queued = append(fx.queued, task)
				fx.queuedMu.Unlock()
			}
		}
	}()
	return fx
}

func (fx *unbackedFixture) queuedTasks() []downloadTask {
	fx.queuedMu.Lock()
	defer fx.queuedMu.Unlock()
	return append([]downloadTask(nil), fx.queued...)
}

func unbackedTask(name string) (downloadTask, cid.Cid) {
	root := blocks.NewBlock([]byte(name)).Cid()
	return downloadTask{objectId: "object-" + name, spaceId: "space", fileId: domain.FileId(root.String())}, root
}

func TestFilesThatAreNotBackedUp(t *testing.T) {
	t.Run("a file no device reports never reaches the workers", func(t *testing.T) {
		// given
		fx := newUnbackedFixture(t)
		task, _ := unbackedTask("a")
		fx.park(task)

		// when
		fx.probeOnce(context.Background())
		fx.probeOnce(context.Background())

		// then: the devices were asked, and answered that they do not have it
		assert.Equal(t, 2, fx.devices.requestCount())
		assert.Empty(t, fx.queuedTasks())
	})
	t.Run("without a connected device nothing reaches the workers", func(t *testing.T) {
		// given
		fx := newUnbackedFixture(t)
		task, root := unbackedTask("a")
		fx.devices.holds[root] = true
		fx.devices.connected = 0
		fx.park(task)

		// when
		fx.probeOnce(context.Background())

		// then
		assert.Equal(t, 1, fx.devices.requestCount())
		assert.Empty(t, fx.queuedTasks())
	})
	t.Run("a file a device reports is handed over once, marked as not backed up", func(t *testing.T) {
		// given
		fx := newUnbackedFixture(t)
		reported, root := unbackedTask("a")
		other, _ := unbackedTask("b")
		fx.devices.holds[root] = true
		fx.park(reported)
		fx.park(other)
		want := reported
		want.notBackedUp = true

		// when: the second probe finds it queued already
		fx.probeOnce(context.Background())
		fx.probeOnce(context.Background())

		// then
		require.Eventually(t, func() bool { return len(fx.queuedTasks()) == 1 }, 2*time.Second, 5*time.Millisecond)
		assert.Equal(t, []downloadTask{want}, fx.queuedTasks())
	})
	t.Run("a failed download backs off and needs a fresh report", func(t *testing.T) {
		// given
		fx := newUnbackedFixture(t)
		task, root := unbackedTask("a")
		fx.devices.holds[root] = true
		fx.park(task)
		fx.probeOnce(context.Background())
		require.Eventually(t, func() bool { return len(fx.queuedTasks()) == 1 }, 2*time.Second, 5*time.Millisecond)

		// when: the download fails
		fx.failed(task)

		// then: not due before the backoff is over
		fx.probeOnce(context.Background())
		assert.Len(t, fx.queuedTasks(), 1)
		fx.clock = fx.clock.Add(unbackedBackoffMin - time.Second)
		fx.probeOnce(context.Background())
		assert.Len(t, fx.queuedTasks(), 1)

		// and after it, only because the device still reports the file
		fx.clock = fx.clock.Add(time.Second)
		fx.probeOnce(context.Background())
		require.Eventually(t, func() bool { return len(fx.queuedTasks()) == 2 }, 2*time.Second, 5*time.Millisecond)

		// a second failure doubles the wait
		fx.failed(task)
		fx.clock = fx.clock.Add(2*unbackedBackoffMin - time.Second)
		fx.probeOnce(context.Background())
		assert.Len(t, fx.queuedTasks(), 2)
		fx.clock = fx.clock.Add(time.Second)
		fx.devices.holds[root] = false
		fx.probeOnce(context.Background())
		assert.Len(t, fx.queuedTasks(), 2, "the device has it no longer")
	})
	t.Run("a download cut off because every device went away is not counted", func(t *testing.T) {
		// given
		fx := newUnbackedFixture(t)
		task, root := unbackedTask("a")
		fx.devices.holds[root] = true
		fx.park(task)
		fx.probeOnce(context.Background())
		require.Eventually(t, func() bool { return len(fx.queuedTasks()) == 1 }, 2*time.Second, 5*time.Millisecond)

		// when: the endpoint closed under the download
		fx.devices.connected = 0
		fx.failed(task)

		// then: tried again as soon as a device is back
		fx.devices.connected = 1
		fx.probeOnce(context.Background())
		require.Eventually(t, func() bool { return len(fx.queuedTasks()) == 2 }, 2*time.Second, 5*time.Millisecond)
	})
	t.Run("a file that left the subscription is forgotten", func(t *testing.T) {
		// given
		fx := newUnbackedFixture(t)
		task, root := unbackedTask("a")
		fx.devices.holds[root] = true
		fx.park(task)

		// when
		fx.unpark(task.objectId)
		fx.probeOnce(context.Background())

		// then
		assert.Zero(t, fx.devices.requestCount())
		assert.Empty(t, fx.queuedTasks())
	})
	t.Run("a failing check leaves the files parked", func(t *testing.T) {
		// given
		fx := newUnbackedFixture(t)
		task, _ := unbackedTask("a")
		fx.devices.err = errors.New("closed")
		fx.park(task)

		// when
		fx.probeOnce(context.Background())

		// then
		assert.Empty(t, fx.queuedTasks())
		assert.Len(t, fx.due()["space"], 1)
	})
}

func TestUnbackedBackoff(t *testing.T) {
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, time.Hour}
	got := []time.Duration{unbackedBackoff(1), unbackedBackoff(2), unbackedBackoff(3), unbackedBackoff(30)}
	assert.Equal(t, want, got)
}

func TestWifiOnly(t *testing.T) {
	running := func(fx *serviceFixture) bool {
		fx.lock.Lock()
		defer fx.lock.Unlock()
		return fx.downloader != nil
	}

	t.Run("the downloader does not start off Wi-Fi", func(t *testing.T) {
		// given
		fx := newServiceFixture(t)
		fx.network.set(model.DeviceNetworkType_CELLULAR)

		// when: as Run does at start, also after an in-process restart
		fx.setDownloadState(true, true, 0)

		// then
		assert.False(t, running(fx))
	})
	t.Run("it starts when the device reaches Wi-Fi and stops when it leaves", func(t *testing.T) {
		// given
		fx := newServiceFixture(t)
		fx.network.set(model.DeviceNetworkType_CELLULAR)
		fx.setDownloadState(true, true, 0)

		// when / then
		fx.networkStateChanged(model.DeviceNetworkType_WIFI)
		assert.True(t, running(fx))
		fx.waitForSubscribe(t)

		fx.networkStateChanged(model.DeviceNetworkType_CELLULAR)
		assert.False(t, running(fx))

		fx.networkStateChanged(model.DeviceNetworkType_WIFI)
		assert.True(t, running(fx), "leaving Wi-Fi does not switch the setting off")
		fx.waitForSubscribe(t)
	})
	t.Run("without the Wi-Fi-only setting the network does not matter", func(t *testing.T) {
		// given
		fx := newServiceFixture(t)
		fx.network.set(model.DeviceNetworkType_CELLULAR)

		// when
		fx.setDownloadState(true, false, 0)
		fx.networkStateChanged(model.DeviceNetworkType_CELLULAR)

		// then
		assert.True(t, running(fx))
		fx.waitForSubscribe(t)
	})
	t.Run("a network report does not start a downloader that is switched off", func(t *testing.T) {
		// given
		fx := newServiceFixture(t)
		fx.setDownloadState(false, true, 0)

		// when
		fx.networkStateChanged(model.DeviceNetworkType_WIFI)

		// then
		assert.False(t, running(fx))
	})
}

func TestDownloadOfAFileThatIsNotBackedUp(t *testing.T) {
	t.Run("the node is not asked to wait for its blocks", func(t *testing.T) {
		// a file that is not backed up may never be uploaded: a worker that
		// waits at the node for it is lost to every other file
		assert.False(t, rpcstore.IsWaitWhenAvailable(downloadContext(context.Background(), true)))
		assert.True(t, rpcstore.IsWaitWhenAvailable(downloadContext(context.Background(), false)), "a backed-up file still waits, as before")
	})
	t.Run("a block that was read but not stored fails the download", func(t *testing.T) {
		// given: one block is in the local store, one is not (its write
		// failed and was only logged)
		fx := newServiceFixture(t)
		ctx := fileblockstore.CtxWithSpaceId(context.Background(), "space")
		stored, err := fx.commonFile.AddFile(ctx, bytes.NewReader([]byte("stored")))
		require.NoError(t, err)
		lost := blocks.NewBlock([]byte("lost"))

		// when / then
		require.NoError(t, fx.requireStoredLocally("space", map[cid.Cid]struct{}{stored.Cid(): {}}))
		err = fx.requireStoredLocally("space", map[cid.Cid]struct{}{stored.Cid(): {}, lost.Cid(): {}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), lost.Cid().String())
	})
	t.Run("a file is downloaded by one worker at a time", func(t *testing.T) {
		// given
		d := New().(*service).newDownloader(0)
		t.Cleanup(d.stop)

		// when / then: the same file from the other subscription is skipped
		assert.True(t, d.begin("object"))
		assert.False(t, d.begin("object"))
		assert.True(t, d.begin("other"))
		d.end("object")
		assert.True(t, d.begin("object"))
	})
}
