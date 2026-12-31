//go:build darwin

package macos

/*
#cgo CFLAGS: -fblocks
#cgo LDFLAGS: -framework Network
#include <Network/Network.h>
#include <dispatch/dispatch.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

extern void goMailoNetworkPathUpdate(uint64_t handleID, int satisfied, char *sig);

typedef struct {
	nw_path_monitor_t monitor;
	dispatch_queue_t queue;
} MailoNetWatchHandle;

static MailoNetWatchHandle *mailoStartNetWatch(uint64_t handleID) {
	nw_path_monitor_t monitor = nw_path_monitor_create();
	if (monitor == NULL) {
		return NULL;
	}
	dispatch_queue_t q = dispatch_queue_create("app.mailo.netwatch", DISPATCH_QUEUE_SERIAL);
	if (q == NULL) {
		nw_release(monitor);
		return NULL;
	}
	MailoNetWatchHandle *h = (MailoNetWatchHandle *)calloc(1, sizeof(MailoNetWatchHandle));
	if (h == NULL) {
		nw_release(monitor);
		dispatch_release(q);
		return NULL;
	}
	h->monitor = monitor;
	h->queue = q;

	nw_path_monitor_set_queue(monitor, q);
	nw_path_monitor_set_update_handler(monitor, ^(nw_path_t path) {
		int satisfied = (nw_path_get_status(path) == nw_path_status_satisfied) ? 1 : 0;
		char sigBuf[256];
		char *sig = sigBuf;
		const size_t cap = sizeof(sigBuf);
		__block size_t pos = 0;
		sig[0] = '\0';

		unsigned int mask = 0;
		if (nw_path_uses_interface_type(path, nw_interface_type_wifi)) mask |= 1u;
		if (nw_path_uses_interface_type(path, nw_interface_type_wired)) mask |= 2u;
		if (nw_path_uses_interface_type(path, nw_interface_type_cellular)) mask |= 4u;
		if (nw_path_uses_interface_type(path, nw_interface_type_other)) mask |= 8u;
		int n = snprintf(sig, cap, "m=%u;", mask);
		if (n > 0 && (size_t)n < cap) {
			pos = (size_t)n;
		}
		nw_path_enumerate_interfaces(path, ^bool(nw_interface_t iface) {
			const char *name = nw_interface_get_name(iface);
			uint32_t idx = nw_interface_get_index(iface);
			if (name != NULL && pos + 1 < cap) {
				int w = snprintf(sig + pos, cap - pos, "%s#%u,", name, idx);
				if (w > 0) {
					if (pos + (size_t)w < cap) {
						pos += (size_t)w;
					} else {
						pos = cap - 1;
					}
				}
			}
			return true;
		});
		goMailoNetworkPathUpdate(handleID, satisfied, sig);
	});
	nw_path_monitor_start(monitor);
	return h;
}

static void mailoStopNetWatch(MailoNetWatchHandle *h) {
	if (h == NULL) {
		return;
	}
	if (h->monitor != NULL) {
		nw_path_monitor_cancel(h->monitor);
		nw_release(h->monitor);
		h->monitor = NULL;
	}
	if (h->queue != NULL) {
		dispatch_release(h->queue);
		h->queue = NULL;
	}
	free(h);
}
*/
import "C"

import (
	"sync"
	"sync/atomic"
	"time"
)

// NetworkChangeDebouncer 合并短时间内的重复网络路径事件，仅在断网恢复或活跃路径切换稳定后触发一次回调。
type NetworkChangeDebouncer struct {
	mu            sync.Mutex
	debounce      time.Duration
	onRecover     func()
	initialized   bool
	lastSatisfied bool
	lastSig       string
	timer         *time.Timer
	stopped       bool
}

// NewNetworkChangeDebouncer 创建网络恢复与切网防抖器。
func NewNetworkChangeDebouncer(debounce time.Duration, onRecover func()) *NetworkChangeDebouncer {
	if debounce <= 0 {
		debounce = 2 * time.Second
	}
	return &NetworkChangeDebouncer{
		debounce:  debounce,
		onRecover: onRecover,
	}
}

// Observe 接收一次网络路径状态快照，启动首次快照仅记录基线不触发恢复。
func (d *NetworkChangeDebouncer) Observe(satisfied bool, sig string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return
	}
	if !d.initialized {
		d.initialized = true
		d.lastSatisfied = satisfied
		d.lastSig = sig
		return
	}
	prevSatisfied := d.lastSatisfied
	prevSig := d.lastSig
	d.lastSatisfied = satisfied
	d.lastSig = sig

	if !satisfied {
		if d.timer != nil {
			d.timer.Stop()
			d.timer = nil
		}
		return
	}
	// 仅在“不可达→可达”或“活跃接口/路径签名变化”时合并防抖触发，重复上报相同可达路径不打断正常连接。
	if prevSatisfied && sig == prevSig {
		return
	}
	if d.timer != nil {
		d.timer.Stop()
	}
	d.timer = time.AfterFunc(d.debounce, func() {
		d.mu.Lock()
		if d.stopped || !d.lastSatisfied {
			d.timer = nil
			d.mu.Unlock()
			return
		}
		d.timer = nil
		cb := d.onRecover
		d.mu.Unlock()
		if cb != nil {
			cb()
		}
	})
}

// Stop 立即取消挂起的防抖定时器，之后不再触发回调。
func (d *NetworkChangeDebouncer) Stop() {
	d.mu.Lock()
	d.stopped = true
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
	d.mu.Unlock()
}

var (
	netWatchSeq      atomic.Uint64
	netWatchMu       sync.RWMutex
	netWatchRegistry = make(map[uint64]*NetworkChangeDebouncer)
)

//export goMailoNetworkPathUpdate
func goMailoNetworkPathUpdate(handleID C.uint64_t, satisfied C.int, sig *C.char) {
	id := uint64(handleID)
	netWatchMu.RLock()
	deb := netWatchRegistry[id]
	netWatchMu.RUnlock()
	if deb == nil {
		return
	}
	var sigStr string
	if sig != nil {
		sigStr = C.GoString(sig)
	}
	deb.Observe(satisfied != 0, sigStr)
}

// StartNetworkMonitor 启动 macOS 原生 NWPathMonitor 监听网络恢复与切网，返回幂等的停止清理函数。
func StartNetworkMonitor(debounce time.Duration, onRecover func()) func() {
	if onRecover == nil {
		return func() {}
	}
	id := netWatchSeq.Add(1)
	deb := NewNetworkChangeDebouncer(debounce, onRecover)
	netWatchMu.Lock()
	netWatchRegistry[id] = deb
	netWatchMu.Unlock()

	h := C.mailoStartNetWatch(C.uint64_t(id))
	if h == nil {
		netWatchMu.Lock()
		delete(netWatchRegistry, id)
		netWatchMu.Unlock()
		deb.Stop()
		return func() {}
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			netWatchMu.Lock()
			delete(netWatchRegistry, id)
			netWatchMu.Unlock()
			deb.Stop()
			C.mailoStopNetWatch(h)
		})
	}
}
