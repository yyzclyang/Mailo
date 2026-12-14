//go:build darwin

package macos

/*
#cgo LDFLAGS: -framework CFNetwork -framework CoreFoundation
#include <CoreFoundation/CoreFoundation.h>
#include <CFNetwork/CFNetwork.h>
#include <stdlib.h>
#include <string.h>

typedef struct {
	int kind; // 0=none/direct, 1=http, 2=https, 3=socks, 4=pac, 5=unknown
	char host[256];
	int port;
} MailoProxyResult;

static void copyCFString(CFStringRef ref, char *dst, size_t cap) {
	if (ref == NULL || cap == 0) {
		if (cap > 0) dst[0] = '\0';
		return;
	}
	if (!CFStringGetCString(ref, dst, (CFIndex)cap, kCFStringEncodingUTF8)) {
		dst[0] = '\0';
	}
}

static int mailoResolveSystemProxy(const char *urlStr, MailoProxyResult *out) {
	memset(out, 0, sizeof(*out));
	out->kind = 5; // unknown by default

	CFDictionaryRef settings = CFNetworkCopySystemProxySettings();
	if (settings == NULL) {
		out->kind = 0;
		return 0;
	}

	CFStringRef cfURLStr = CFStringCreateWithCString(kCFAllocatorDefault, urlStr, kCFStringEncodingUTF8);
	if (cfURLStr == NULL) {
		CFRelease(settings);
		return -1;
	}
	CFURLRef cfURL = CFURLCreateWithString(kCFAllocatorDefault, cfURLStr, NULL);
	CFRelease(cfURLStr);
	if (cfURL == NULL) {
		CFRelease(settings);
		return -1;
	}

	CFArrayRef proxies = CFNetworkCopyProxiesForURL(cfURL, settings);
	CFRelease(cfURL);
	CFRelease(settings);
	if (proxies == NULL) {
		out->kind = 5;
		return 0;
	}

	CFIndex count = CFArrayGetCount(proxies);
	if (count == 0) {
		out->kind = 0;
		CFRelease(proxies);
		return 0;
	}

	// Inspect entries in priority order: if PAC/auto-config is encountered, report PAC
	// rather than silently treating it as direct (design 0003).
	for (CFIndex i = 0; i < count; i++) {
		CFDictionaryRef entry = (CFDictionaryRef)CFArrayGetValueAtIndex(proxies, i);
		if (entry == NULL) continue;
		CFStringRef ptype = (CFStringRef)CFDictionaryGetValue(entry, kCFProxyTypeKey);
		if (ptype == NULL) continue;

		if (CFEqual(ptype, kCFProxyTypeAutoConfigurationURL) || CFEqual(ptype, kCFProxyTypeAutoConfigurationJavaScript)) {
			out->kind = 4;
			CFRelease(proxies);
			return 0;
		}
		if (CFEqual(ptype, kCFProxyTypeNone)) {
			out->kind = 0;
			CFRelease(proxies);
			return 0;
		}
		if (CFEqual(ptype, kCFProxyTypeHTTP) || CFEqual(ptype, kCFProxyTypeHTTPS) || CFEqual(ptype, kCFProxyTypeSOCKS)) {
			CFStringRef hostRef = (CFStringRef)CFDictionaryGetValue(entry, kCFProxyHostNameKey);
			CFNumberRef portRef = (CFNumberRef)CFDictionaryGetValue(entry, kCFProxyPortNumberKey);
			int port = 0;
			if (portRef != NULL) {
				CFNumberGetValue(portRef, kCFNumberIntType, &port);
			}
			copyCFString(hostRef, out->host, sizeof(out->host));
			out->port = port;
			if (CFEqual(ptype, kCFProxyTypeHTTP)) {
				out->kind = 1;
			} else if (CFEqual(ptype, kCFProxyTypeHTTPS)) {
				out->kind = 2;
			} else {
				out->kind = 3;
			}
			CFRelease(proxies);
			return 0;
		}
	}

	CFRelease(proxies);
	out->kind = 5;
	return 0;
}
*/
import "C"

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"unsafe"
)

// SystemProxyKind identifies the route resolved from macOS system proxy settings.
type SystemProxyKind int

const (
	SystemProxyDirect  SystemProxyKind = 0
	SystemProxyHTTP    SystemProxyKind = 1
	SystemProxyHTTPS   SystemProxyKind = 2
	SystemProxySOCKS   SystemProxyKind = 3
	SystemProxyPAC     SystemProxyKind = 4
	SystemProxyUnknown SystemProxyKind = 5
)

// ErrSystemProxyPAC is returned when macOS has an automatic proxy script (PAC) enabled,
// which design 0003 explicitly refuses to silently treat as direct.
var ErrSystemProxyPAC = errors.New("系统已启用自动代理脚本（PAC），请改用全局代理、自定义代理或直连模式")

// ErrSystemProxyIndeterminate is returned when system proxy rules cannot be determined.
var ErrSystemProxyIndeterminate = errors.New("无法确定系统代理路由，已暂停连接")

// SystemProxyRoute describes the macOS system proxy resolution for a target URL.
type SystemProxyRoute struct {
	Kind SystemProxyKind
	Host string
	Port int
}

// Address returns host:port for proxy routes.
func (r SystemProxyRoute) Address() string {
	return net.JoinHostPort(r.Host, strconv.Itoa(r.Port))
}

// ResolveSystemProxy queries macOS CFNetworkCopyProxiesForURL for targetURL.
// For IMAP targets, callers should pass an https://host:port URL (or both socks/https)
// because macOS manual proxy settings associate HTTP/HTTPS/SOCKS with those schemes.
func ResolveSystemProxy(targetURL string) (SystemProxyRoute, error) {
	cURL := C.CString(targetURL)
	defer C.free(unsafe.Pointer(cURL))

	var res C.MailoProxyResult
	if rc := C.mailoResolveSystemProxy(cURL, &res); rc != 0 {
		return SystemProxyRoute{}, fmt.Errorf("%w: invalid target URL", ErrSystemProxyIndeterminate)
	}

	route := SystemProxyRoute{
		Kind: SystemProxyKind(res.kind),
		Host: C.GoString(&res.host[0]),
		Port: int(res.port),
	}

	switch route.Kind {
	case SystemProxyDirect:
		return route, nil
	case SystemProxyHTTP, SystemProxyHTTPS, SystemProxySOCKS:
		if route.Host == "" || route.Port <= 0 || route.Port > 65535 {
			return SystemProxyRoute{}, fmt.Errorf("%w: empty proxy host/port", ErrSystemProxyIndeterminate)
		}
		return route, nil
	case SystemProxyPAC:
		return route, ErrSystemProxyPAC
	default:
		return route, ErrSystemProxyIndeterminate
	}
}
