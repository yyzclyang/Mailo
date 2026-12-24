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

static int cfDictBoolEnabled(CFDictionaryRef dict, CFStringRef key) {
	if (dict == NULL || key == NULL) return 0;
	CFNumberRef num = (CFNumberRef)CFDictionaryGetValue(dict, key);
	if (num == NULL || CFGetTypeID(num) != CFNumberGetTypeID()) return 0;
	int val = 0;
	if (!CFNumberGetValue(num, kCFNumberIntType, &val)) return 0;
	return val != 0;
}

static int mailoResolveSystemProxy(const char *urlStr, MailoProxyResult *out) {
	memset(out, 0, sizeof(*out));
	out->kind = 5; // unknown by default

	CFDictionaryRef settings = CFNetworkCopySystemProxySettings();
	if (settings == NULL) {
		// 无法读取系统代理配置时绝不静默回退直连，返回不可确定由上层阻断。
		out->kind = 5;
		return 0;
	}
	// 启用 PAC 时直接核查 PAC URL 或 JavaScript 是否有效：
	// 若配置残缺（两者皆空/无效）则标记 pacMisconfigured，无论默认 ExceptionsList 为何均禁止静默直连；
	// 若配置有效，则未命中排除列表的公网目标会被 CFNetworkCopyProxiesForURL 直接返回 PAC 类型拦截，仅命中 ExceptionsList 才直连。
	int pacMisconfigured = 0;
	if (cfDictBoolEnabled(settings, kCFNetworkProxiesProxyAutoConfigEnable)) {
		int hasValidPAC = 0;
		CFTypeRef pacURLVal = CFDictionaryGetValue(settings, kCFNetworkProxiesProxyAutoConfigURLString);
		if (pacURLVal != NULL && CFGetTypeID(pacURLVal) == CFStringGetTypeID() && CFStringGetLength((CFStringRef)pacURLVal) > 0) {
			CFURLRef parsed = CFURLCreateWithString(kCFAllocatorDefault, (CFStringRef)pacURLVal, NULL);
			if (parsed != NULL) {
				hasValidPAC = 1;
				CFRelease(parsed);
			}
		}
		if (!hasValidPAC) {
			CFTypeRef pacJSVal = CFDictionaryGetValue(settings, kCFNetworkProxiesProxyAutoConfigJavaScript);
			if (pacJSVal != NULL && CFGetTypeID(pacJSVal) == CFStringGetTypeID() && CFStringGetLength((CFStringRef)pacJSVal) > 0) {
				hasValidPAC = 1;
			}
		}
		if (!hasValidPAC) {
			pacMisconfigured = 1;
		}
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
		out->kind = pacMisconfigured ? 4 : 0;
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
			out->kind = pacMisconfigured ? 4 : 0;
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
