package metrics

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/samber/lo"
	"google.golang.org/grpc"

	"github.com/anyproto/anytype-heart/core/debug/debugreporter"
	"github.com/anyproto/anytype-heart/util/debug"
)

var (
	maxDuration = time.Second * 10
	cache       = new(methodsCache)

	// reporter is the process-wide debugreporter.Reporter used to emit
	// long-method reports. Wired once at bootstrap via SetReporter; left nil
	// in non-app contexts (unit tests) where the interceptor simply skips
	// reporting.
	reporter atomic.Pointer[debugreporter.Reporter]
)

// SetReporter installs the Reporter used by the long-method interceptor.
// Passing nil clears it (useful in tests). Concurrency-safe.
func SetReporter(r debugreporter.Reporter) {
	if r == nil {
		reporter.Store(nil)
		return
	}
	reporter.Store(&r)
}

func loadReporter() debugreporter.Reporter {
	p := reporter.Load()
	if p == nil {
		return nil
	}
	return *p
}

type methodsCache struct {
	methods map[string]struct{}
	mu      sync.RWMutex
}

func (c *methodsCache) addMethod(method string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.methods == nil {
		c.methods = make(map[string]struct{})
	}
	c.methods[method] = struct{}{}
}

func (c *methodsCache) hasMethod(method string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	_, exists := c.methods[method]
	return exists
}

func extractMethodName(info string) string {
	// it looks like that, we need the last part /anytype.ClientCommands/FileNodeUsage
	return strings.Split(info, "/")[2]
}

func LongMethodsInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
	return SharedLongMethodsInterceptor(ctx, req, extractMethodName(info.FullMethod), handler)
}

var excludedLongExecutionMethods = []string{
	"DebugRunProfiler",
}

func SharedLongMethodsInterceptor(ctx context.Context, req any, methodName string, actualCall func(ctx context.Context, req any) (any, error)) (any, error) {
	if lo.Contains(excludedLongExecutionMethods, methodName) {
		return actualCall(ctx, req)
	}
	done := make(chan struct{})
	start := time.Now()

	// time.NewTimer + Stop instead of time.After so a fast-returning RPC
	// releases the timer immediately. With time.After the runtime keeps the
	// 10s timer alive for every call until it fires uselessly.
	timer := time.NewTimer(maxDuration)
	go func() {
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			// Double-check the stack still contains the method: guards
			// against the race where actualCall returned between the timer
			// firing and this goroutine getting scheduled.
			if !cache.hasMethod(methodName) && stackTraceHasMethod(methodName, debug.Stack(true)) {
				reportLongMethod(methodName, start)
				cache.addMethod(methodName)
			}
		}
	}()
	ctx = context.WithValue(ctx, CtxKeyRPC, methodName)
	resp, err := actualCall(ctx, req)
	close(done)
	return resp, err
}

// reportLongMethod dispatches a LONG_RPC report through the registered
// Reporter. The Reporter captures goroutine stacks at this moment (while
// the method is still blocked if the goroutine fires first), so the
// archive contains the useful stack context. If no Reporter is registered
// yet (startup race, unit test), the call is silently skipped.
func reportLongMethod(methodName string, start time.Time) {
	r := loadReporter()
	if r == nil {
		return
	}
	r.Report("LONG_RPC", map[string]any{
		"method":     methodName,
		"durationMs": time.Since(start).Milliseconds(),
	}, debugreporter.Capture{Kind: debugreporter.KindGoroutines})
}

func stackTraceHasMethod(method string, stackTrace []byte) bool {
	return bytes.Contains(stackTrace, []byte("core.(*Middleware)."+method+"("))
}
