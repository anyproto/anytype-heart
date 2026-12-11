package application

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/anyproto/anytype-heart/pkg/lib/logging"
)

// probeCore is a log core that runs probe on every written entry.
type probeCore struct {
	zapcore.LevelEnabler
	probe func(msg string)
}

func (c probeCore) With([]zapcore.Field) zapcore.Core { return c }

func (c probeCore) Check(e zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	return ce.AddCore(e, c)
}

func (c probeCore) Write(e zapcore.Entry, _ []zapcore.Field) error {
	c.probe(e.Message)
	return nil
}

func (c probeCore) Sync() error { return nil }

func TestStartLifecycle_LogsOutsideStartMu(t *testing.T) {
	// given: a log sink that notes every write made while startMu is held,
	// where a stalled sink would block every other start and stop
	s := New()
	var (
		mu               sync.Mutex
		heldWhileLogging []string
	)
	original := log
	log = &logging.Sugared{SugaredLogger: zap.New(probeCore{
		LevelEnabler: zapcore.DebugLevel,
		probe: func(msg string) {
			if s.startMu.TryLock() {
				s.startMu.Unlock()
				return
			}
			mu.Lock()
			heldWhileLogging = append(heldWhileLogging, msg)
			mu.Unlock()
		},
	}).Sugar()}
	t.Cleanup(func() { log = original })

	// when: start B supersedes start A, then a stop cancels B
	runA := s.beginStart(context.Background(), "")
	runB := s.beginStart(context.Background(), "")
	stopped := s.cancelStart()

	// then
	assert.True(t, stopped)
	mu.Lock()
	assert.Empty(t, heldWhileLogging)
	mu.Unlock()
	s.lock.Lock()
	s.endStart(runA, nil)
	s.endStart(runB, nil)
	s.lock.Unlock()
}
