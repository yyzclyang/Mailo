//go:build darwin

package macos

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestNetworkChangeDebouncerCoalesceAndEdgeRules(t *testing.T) {
	var fired atomic.Int32
	d := NewNetworkChangeDebouncer(40*time.Millisecond, func() {
		fired.Add(1)
	})
	defer d.Stop()

	// 1. 启动首次快照与相同可达快照不得误触发。
	d.Observe(true, "m=1;en0#4,")
	d.Observe(true, "m=1;en0#4,")
	time.Sleep(80 * time.Millisecond)
	if fired.Load() != 0 {
		t.Fatalf("initial or duplicate satisfied event should not fire, got %d", fired.Load())
	}

	// 2. 断网→短时间连续抖动切网，合并为单次恢复回调。
	d.Observe(false, "m=0;")
	d.Observe(true, "m=1;en0#4,")
	time.Sleep(15 * time.Millisecond)
	d.Observe(true, "m=9;en0#4,utun3#12,")
	time.Sleep(90 * time.Millisecond)
	if fired.Load() != 1 {
		t.Fatalf("expected coalesced single recovery callback, got %d", fired.Load())
	}

	// 3. 在线切网（接口签名变化）稳定后触发一次。
	d.Observe(true, "m=2;en5#8,")
	time.Sleep(80 * time.Millisecond)
	if fired.Load() != 2 {
		t.Fatalf("expected interface switch callback, got %d", fired.Load())
	}

	// 4. 恢复后在防抖窗口内又断网，取消本次误触发。
	d.Observe(false, "m=0;")
	d.Observe(true, "m=1;en0#4,")
	time.Sleep(10 * time.Millisecond)
	d.Observe(false, "m=0;")
	time.Sleep(80 * time.Millisecond)
	if fired.Load() != 2 {
		t.Fatalf("disconnect during debounce window should cancel callback, got %d", fired.Load())
	}

	// 5. Stop 立即取消挂起回调且后续事件无效。
	d.Observe(true, "m=1;en0#4,")
	d.Stop()
	time.Sleep(80 * time.Millisecond)
	if fired.Load() != 2 {
		t.Fatalf("stopped debouncer must not fire, got %d", fired.Load())
	}
}

func TestStartNetworkMonitorStartAndStopCleanly(t *testing.T) {
	stop := StartNetworkMonitor(50*time.Millisecond, func() {})
	time.Sleep(30 * time.Millisecond)
	stop()
	// 幂等二次停止不应崩溃。
	stop()
}
