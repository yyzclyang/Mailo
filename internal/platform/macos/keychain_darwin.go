//go:build darwin

package macos

/*
#cgo LDFLAGS: -framework Security -framework CoreFoundation
#include <CoreFoundation/CoreFoundation.h>
#include <Security/Security.h>
#include <stdlib.h>
#include <string.h>

static OSStatus mailoKeychainSet(const char *service, const char *label, const char *account, const char *secret, int secretLen) {
	CFStringRef svcRef = CFStringCreateWithCString(kCFAllocatorDefault, service, kCFStringEncodingUTF8);
	CFStringRef lblRef = CFStringCreateWithCString(kCFAllocatorDefault, label, kCFStringEncodingUTF8);
	CFStringRef accRef = CFStringCreateWithCString(kCFAllocatorDefault, account, kCFStringEncodingUTF8);
	CFDataRef dataRef = CFDataCreate(kCFAllocatorDefault, (const UInt8 *)secret, secretLen);

	const void *queryKeys[3] = { kSecClass, kSecAttrService, kSecAttrAccount };
	const void *queryVals[3] = { kSecClassGenericPassword, svcRef, accRef };
	CFDictionaryRef query = CFDictionaryCreate(kCFAllocatorDefault, queryKeys, queryVals, 3,
		&kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);

	// Delete existing entry first to avoid duplicate item errors and keep updates atomic.
	SecItemDelete(query);

	const void *addKeys[5] = { kSecClass, kSecAttrService, kSecAttrLabel, kSecAttrAccount, kSecValueData };
	const void *addVals[5] = { kSecClassGenericPassword, svcRef, lblRef, accRef, dataRef };
	CFDictionaryRef addDict = CFDictionaryCreate(kCFAllocatorDefault, addKeys, addVals, 5,
		&kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);

	OSStatus status = SecItemAdd(addDict, NULL);

	CFRelease(addDict);
	CFRelease(query);
	CFRelease(dataRef);
	CFRelease(accRef);
	CFRelease(lblRef);
	CFRelease(svcRef);
	return status;
}

static OSStatus mailoKeychainGet(const char *service, const char *account, char **outBuf, int *outLen) {
	*outBuf = NULL;
	*outLen = 0;

	CFStringRef svcRef = CFStringCreateWithCString(kCFAllocatorDefault, service, kCFStringEncodingUTF8);
	CFStringRef accRef = CFStringCreateWithCString(kCFAllocatorDefault, account, kCFStringEncodingUTF8);

	const void *keys[5] = { kSecClass, kSecAttrService, kSecAttrAccount, kSecReturnData, kSecMatchLimit };
	const void *vals[5] = { kSecClassGenericPassword, svcRef, accRef, kCFBooleanTrue, kSecMatchLimitOne };
	CFDictionaryRef query = CFDictionaryCreate(kCFAllocatorDefault, keys, vals, 5,
		&kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);

	CFTypeRef result = NULL;
	OSStatus status = SecItemCopyMatching(query, &result);
	if (status == errSecSuccess && result != NULL) {
		CFDataRef data = (CFDataRef)result;
		CFIndex len = CFDataGetLength(data);
		char *buf = (char *)malloc((size_t)len + 1);
		if (buf != NULL) {
			if (len > 0) {
				memcpy(buf, CFDataGetBytePtr(data), (size_t)len);
			}
			buf[len] = '\0';
			*outBuf = buf;
			*outLen = (int)len;
		} else {
			status = errSecAllocate;
		}
		CFRelease(result);
	}

	CFRelease(query);
	CFRelease(accRef);
	CFRelease(svcRef);
	return status;
}

static OSStatus mailoKeychainDelete(const char *service, const char *account) {
	CFStringRef svcRef = CFStringCreateWithCString(kCFAllocatorDefault, service, kCFStringEncodingUTF8);
	CFStringRef accRef = CFStringCreateWithCString(kCFAllocatorDefault, account, kCFStringEncodingUTF8);

	const void *keys[3] = { kSecClass, kSecAttrService, kSecAttrAccount };
	const void *vals[3] = { kSecClassGenericPassword, svcRef, accRef };
	CFDictionaryRef query = CFDictionaryCreate(kCFAllocatorDefault, keys, vals, 3,
		&kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);

	OSStatus status = SecItemDelete(query);
	CFRelease(query);
	CFRelease(accRef);
	CFRelease(svcRef);
	return status;
}
*/
import "C"

import (
	"fmt"
	"sync"
	"unsafe"
)

const (
	defaultKeychainService = "io.github.yyzclyang.mailo"
	defaultKeychainLabel   = "Mailo"
)

// KeychainStore persists sensitive credentials in the macOS Keychain via Security.framework
// (never passing secrets through command-line arguments). Successfully read/written secrets
// are cached in process memory to avoid repeated Keychain prompts within the same session.
type KeychainStore struct {
	service string
	mu      sync.RWMutex
	cache   map[string]string
}

// NewKeychainStore creates a KeychainStore scoped to the given service name.
func NewKeychainStore(service string) *KeychainStore {
	if service == "" {
		service = defaultKeychainService
	}
	return &KeychainStore{
		service: service,
		cache:   make(map[string]string),
	}
}

func (k *KeychainStore) Set(account, secret string) error {
	cSvc := C.CString(k.service)
	defer C.free(unsafe.Pointer(cSvc))
	cLbl := C.CString(defaultKeychainLabel)
	defer C.free(unsafe.Pointer(cLbl))
	cAcc := C.CString(account)
	defer C.free(unsafe.Pointer(cAcc))
	cSec := C.CString(secret)
	defer C.free(unsafe.Pointer(cSec))

	status := C.mailoKeychainSet(cSvc, cLbl, cAcc, cSec, C.int(len(secret)))
	if status != C.errSecSuccess {
		return fmt.Errorf("keychain set failed (OSStatus=%d)", int(status))
	}
	k.mu.Lock()
	k.cache[account] = secret
	k.mu.Unlock()
	return nil
}

func (k *KeychainStore) Get(account string) (string, error) {
	k.mu.RLock()
	if cached, ok := k.cache[account]; ok {
		k.mu.RUnlock()
		return cached, nil
	}
	k.mu.RUnlock()

	cSvc := C.CString(k.service)
	defer C.free(unsafe.Pointer(cSvc))
	cAcc := C.CString(account)
	defer C.free(unsafe.Pointer(cAcc))

	var outBuf *C.char
	var outLen C.int
	status := C.mailoKeychainGet(cSvc, cAcc, &outBuf, &outLen)
	if outBuf != nil {
		defer C.free(unsafe.Pointer(outBuf))
	}
	if status == C.errSecItemNotFound {
		return "", ErrSecretNotFound
	}
	if status != C.errSecSuccess {
		return "", fmt.Errorf("keychain get failed (OSStatus=%d)", int(status))
	}
	val := C.GoStringN(outBuf, outLen)
	k.mu.Lock()
	k.cache[account] = val
	k.mu.Unlock()
	return val, nil
}

func (k *KeychainStore) Delete(account string) error {
	cSvc := C.CString(k.service)
	defer C.free(unsafe.Pointer(cSvc))
	cAcc := C.CString(account)
	defer C.free(unsafe.Pointer(cAcc))

	status := C.mailoKeychainDelete(cSvc, cAcc)
	k.mu.Lock()
	delete(k.cache, account)
	k.mu.Unlock()
	if status != C.errSecSuccess && status != C.errSecItemNotFound {
		return fmt.Errorf("keychain delete failed (OSStatus=%d)", int(status))
	}
	return nil
}
