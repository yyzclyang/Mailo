//go:build darwin

package macos

/*
#cgo LDFLAGS: -framework Security -framework CoreFoundation
#define __STDC_WANT_LIB_EXT1__ 1
#include <CoreFoundation/CoreFoundation.h>
#include <Security/Security.h>
#include <stdlib.h>
#include <string.h>

static void mailoZeroAndFree(void *ptr, size_t n) {
	if (ptr == NULL) return;
	if (n > 0) {
		memset_s(ptr, n, 0, n);
	}
	free(ptr);
}

static OSStatus mailoKeychainAdd(const char *service, const char *label, const char *account, const char *secret, int secretLen) {
	CFStringRef svcRef = CFStringCreateWithCString(kCFAllocatorDefault, service, kCFStringEncodingUTF8);
	CFStringRef lblRef = CFStringCreateWithCString(kCFAllocatorDefault, label, kCFStringEncodingUTF8);
	CFStringRef accRef = CFStringCreateWithCString(kCFAllocatorDefault, account, kCFStringEncodingUTF8);
	CFDataRef dataRef = CFDataCreate(kCFAllocatorDefault, (const UInt8 *)secret, secretLen);

	OSStatus status = errSecParam;
	CFDictionaryRef addDict = NULL;
	if (svcRef != NULL && lblRef != NULL && accRef != NULL && dataRef != NULL) {
		const void *addKeys[6] = {
			kSecClass, kSecAttrService, kSecAttrLabel, kSecAttrAccount, kSecValueData, kSecAttrAccessible
		};
		const void *addVals[6] = {
			kSecClassGenericPassword, svcRef, lblRef, accRef, dataRef, kSecAttrAccessibleWhenUnlockedThisDeviceOnly
		};
		addDict = CFDictionaryCreate(kCFAllocatorDefault, addKeys, addVals, 6,
			&kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
		if (addDict != NULL) {
			status = SecItemAdd(addDict, NULL);
		} else {
			status = errSecAllocate;
		}
	}

	if (addDict != NULL) CFRelease(addDict);
	if (dataRef != NULL) CFRelease(dataRef);
	if (accRef != NULL) CFRelease(accRef);
	if (lblRef != NULL) CFRelease(lblRef);
	if (svcRef != NULL) CFRelease(svcRef);
	return status;
}

static OSStatus mailoKeychainGet(const char *service, const char *account, char **outBuf, int *outLen) {
	*outBuf = NULL;
	*outLen = 0;

	CFStringRef svcRef = CFStringCreateWithCString(kCFAllocatorDefault, service, kCFStringEncodingUTF8);
	CFStringRef accRef = CFStringCreateWithCString(kCFAllocatorDefault, account, kCFStringEncodingUTF8);

	OSStatus status = errSecParam;
	CFDictionaryRef query = NULL;
	if (svcRef != NULL && accRef != NULL) {
		const void *keys[5] = { kSecClass, kSecAttrService, kSecAttrAccount, kSecReturnData, kSecMatchLimit };
		const void *vals[5] = { kSecClassGenericPassword, svcRef, accRef, kCFBooleanTrue, kSecMatchLimitOne };
		query = CFDictionaryCreate(kCFAllocatorDefault, keys, vals, 5,
			&kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
		if (query != NULL) {
			CFTypeRef result = NULL;
			status = SecItemCopyMatching(query, &result);
			if (status == errSecSuccess && result != NULL) {
				if (CFGetTypeID(result) == CFDataGetTypeID()) {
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
				} else {
					status = errSecInternalError;
				}
				CFRelease(result);
			}
		} else {
			status = errSecAllocate;
		}
	}

	if (query != NULL) CFRelease(query);
	if (accRef != NULL) CFRelease(accRef);
	if (svcRef != NULL) CFRelease(svcRef);
	return status;
}

*/
import "C"

import (
	"errors"
	"fmt"
	"unsafe"
)

const (
	defaultKeychainService = "io.github.yyzclyang.mailo"
	defaultKeychainLabel   = "Mailo"
)

// 主密钥只允许新增，避免并发初始化时覆盖已有密钥。
type KeychainStore struct {
	service string
}

// NewKeychainStore creates a KeychainStore scoped to the given service name.
func NewKeychainStore(service string) *KeychainStore {
	if service == "" {
		service = defaultKeychainService
	}
	return &KeychainStore{
		service: service,
	}
}

func (k *KeychainStore) Add(account, secret string) error {
	cSvc := C.CString(k.service)
	defer C.free(unsafe.Pointer(cSvc))
	cLbl := C.CString(defaultKeychainLabel)
	defer C.free(unsafe.Pointer(cLbl))
	cAcc := C.CString(account)
	defer C.free(unsafe.Pointer(cAcc))
	cSec := C.CString(secret)
	defer C.mailoZeroAndFree(unsafe.Pointer(cSec), C.size_t(len(secret)))

	status := C.mailoKeychainAdd(cSvc, cLbl, cAcc, cSec, C.int(len(secret)))
	return keychainError(status)
}

func keychainError(status C.OSStatus) error {
	switch status {
	case C.errSecSuccess:
		return nil
	case C.errSecDuplicateItem:
		return ErrDuplicateSecret
	case C.errSecUserCanceled, C.errSecAuthFailed:
		return errors.New("钥匙串访问被拒绝，请手动刷新或重新保存")
	case C.errSecInteractionNotAllowed:
		return errors.New("暂时无法请求钥匙串授权，请解锁后手动重试")
	default:
		return fmt.Errorf("访问钥匙串失败（状态码 %d）", int(status))
	}
}

func (k *KeychainStore) Get(account string) (string, error) {
	cSvc := C.CString(k.service)
	defer C.free(unsafe.Pointer(cSvc))
	cAcc := C.CString(account)
	defer C.free(unsafe.Pointer(cAcc))

	var outBuf *C.char
	var outLen C.int
	status := C.mailoKeychainGet(cSvc, cAcc, &outBuf, &outLen)
	if outBuf != nil {
		defer C.mailoZeroAndFree(unsafe.Pointer(outBuf), C.size_t(outLen))
	}
	if status == C.errSecItemNotFound {
		return "", ErrSecretNotFound
	}
	if err := keychainError(status); err != nil {
		return "", err
	}
	val := C.GoStringN(outBuf, outLen)
	return val, nil
}
