APP_NAME := Mailo
BUNDLE_ID := io.github.yyzclyang.mailo
BIN_DIR := dist
APP_BUNDLE := $(BIN_DIR)/$(APP_NAME).app
APP_VERSION ?= 0.1.1
MIN_MACOS_VERSION ?= 13.0
EFFECTIVE_MIN_MACOS := $(if $(strip $(MIN_MACOS_VERSION)),$(strip $(MIN_MACOS_VERSION)),13.0)
BASE_CGO_CFLAGS := $(if $(strip $(CGO_CFLAGS)),$(CGO_CFLAGS),-O2 -g)
BASE_CGO_LDFLAGS := $(if $(strip $(CGO_LDFLAGS)),$(CGO_LDFLAGS),-O2 -g)
MACOS_BUILD_ENV := MACOSX_DEPLOYMENT_TARGET=$(EFFECTIVE_MIN_MACOS) CGO_CFLAGS="$(strip $(BASE_CGO_CFLAGS) -mmacosx-version-min=$(EFFECTIVE_MIN_MACOS))" CGO_LDFLAGS="$(strip $(BASE_CGO_LDFLAGS) -mmacosx-version-min=$(EFFECTIVE_MIN_MACOS))"
VERSION_FLAGS := -ldflags "-X mailo/internal/mail.clientVersion=$(APP_VERSION)"
DMG_SUFFIX ?= $(shell git rev-parse --verify HEAD | cut -c1-6)
DMG = $(BIN_DIR)/$(APP_NAME)-$(DMG_SUFFIX).dmg
ICONSET_DIR := $(BIN_DIR)/AppIcon.iconset
# Prefer a persistent local Code Signing identity (e.g. "Mailo Local Dev" or Apple Development)
# so macOS Keychain "Always Allow" survives rebuilds; fall back to ad-hoc ("-") when unavailable.
SIGN_IDENTITY ?= $(shell security find-identity -v -p codesigning 2>/dev/null | awk -F'"' '/Mailo Local Dev|Apple Development|Developer ID Application/{print $$2; exit}')
EFFECTIVE_SIGN := $(if $(strip $(SIGN_IDENTITY)),$(SIGN_IDENTITY),-)

.PHONY: test build run app verify-bundle dmg clean

test:
	go test -race ./...

build:
	mkdir -p $(BIN_DIR)
	$(MACOS_BUILD_ENV) go build $(VERSION_FLAGS) -o $(BIN_DIR)/mailo ./cmd/mailo

run:
	$(MACOS_BUILD_ENV) go run $(VERSION_FLAGS) ./cmd/mailo

app: build
	rm -rf $(APP_BUNDLE)
	mkdir -p $(APP_BUNDLE)/Contents/MacOS $(APP_BUNDLE)/Contents/Resources
	cp $(BIN_DIR)/mailo $(APP_BUNDLE)/Contents/MacOS/$(APP_NAME)
	go run ./cmd/genicon assets/images/mailo.png $(APP_BUNDLE)/Contents/Resources/AppIcon.icns
	printf '%s\n' \
		'<?xml version="1.0" encoding="UTF-8"?>' \
		'<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">' \
		'<plist version="1.0">' \
		'<dict>' \
		'  <key>CFBundleName</key><string>$(APP_NAME)</string>' \
		'  <key>CFBundleDisplayName</key><string>$(APP_NAME)</string>' \
		'  <key>CFBundleIdentifier</key><string>$(BUNDLE_ID)</string>' \
		'  <key>CFBundleExecutable</key><string>$(APP_NAME)</string>' \
		'  <key>CFBundleIconFile</key><string>AppIcon</string>' \
		'  <key>CFBundlePackageType</key><string>APPL</string>' \
		'  <key>CFBundleVersion</key><string>$(APP_VERSION)</string>' \
		'  <key>CFBundleShortVersionString</key><string>$(APP_VERSION)</string>' \
		'  <key>NSHighResolutionCapable</key><true/>' \
		'  <key>LSMinimumSystemVersion</key><string>$(EFFECTIVE_MIN_MACOS)</string>' \
		'</dict>' \
		'</plist>' > $(APP_BUNDLE)/Contents/Info.plist
	codesign --force --deep --sign "$(EFFECTIVE_SIGN)" $(APP_BUNDLE)

verify-bundle: app
	test -f $(APP_BUNDLE)/Contents/MacOS/$(APP_NAME)
	test -f $(APP_BUNDLE)/Contents/Resources/AppIcon.icns
	test -f $(APP_BUNDLE)/Contents/Info.plist
	codesign --verify --deep --strict $(APP_BUNDLE)
	@set -eu; \
	expected="$(EFFECTIVE_MIN_MACOS)"; \
	plist_min=$$(plutil -extract LSMinimumSystemVersion raw -o - "$(APP_BUNDLE)/Contents/Info.plist"); \
	if [ "$$plist_min" != "$$expected" ]; then \
		echo "Info.plist LSMinimumSystemVersion ($$plist_min) 与预期 ($$expected) 不一致" >&2; \
		exit 1; \
	fi; \
	load_cmds=$$(otool -l "$(APP_BUNDLE)/Contents/MacOS/$(APP_NAME)"); \
	minos_list=$$(printf '%s\n' "$$load_cmds" | awk '$$1 == "cmd" { in_bv = ($$2 == "LC_BUILD_VERSION") } in_bv && $$1 == "minos" { print $$2 }'); \
	if [ -z "$$minos_list" ]; then \
		echo "无法从 $(APP_BUNDLE)/Contents/MacOS/$(APP_NAME) 读取 Mach-O LC_BUILD_VERSION minos" >&2; \
		exit 1; \
	fi; \
	for actual in $$minos_list; do \
		if [ "$$actual" != "$$expected" ]; then \
			echo "可执行文件最低系统版本 ($$actual) 与预期 ($$expected) 不一致" >&2; \
			exit 1; \
		fi; \
	done
	! find $(APP_BUNDLE) -type f \( -name '*.db' -o -name '*.sqlite*' -o -name '*.json' -o -name '*.env' -o -name '*.key' -o -name '*.pem' -o -name '*.log' \) | grep -q .
	@echo "Bundle verified clean: $(APP_BUNDLE)"

dmg: verify-bundle
	@set -eu; \
	tmp=$$(mktemp -d "$(BIN_DIR)/dmg.XXXXXX"); \
	trap 'rm -rf "$$tmp"' EXIT; \
	mkdir "$$tmp/volume"; \
	ditto "$(APP_BUNDLE)" "$$tmp/volume/$(APP_NAME).app"; \
	ln -s /Applications "$$tmp/volume/Applications"; \
	hdiutil create -volname "$(APP_NAME)" -srcfolder "$$tmp/volume" -format UDZO "$$tmp/image.dmg"; \
	hdiutil verify "$$tmp/image.dmg"; \
	mv -f "$$tmp/image.dmg" "$(DMG)"
	@echo "已生成 $(DMG)"

clean:
	rm -rf $(BIN_DIR)
