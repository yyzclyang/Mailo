APP_NAME := Mailo
BUNDLE_ID := com.mailo.desktop
BIN_DIR := dist
APP_BUNDLE := $(BIN_DIR)/$(APP_NAME).app
ICONSET_DIR := $(BIN_DIR)/AppIcon.iconset
# Prefer a persistent local Code Signing identity (e.g. "Mailo Local Dev" or Apple Development)
# so macOS Keychain "Always Allow" survives rebuilds; fall back to ad-hoc ("-") when unavailable.
SIGN_IDENTITY ?= $(shell security find-identity -v -p codesigning 2>/dev/null | awk -F'"' '/Mailo Local Dev|Apple Development|Developer ID Application/{print $$2; exit}')
EFFECTIVE_SIGN := $(if $(strip $(SIGN_IDENTITY)),$(SIGN_IDENTITY),-)

.PHONY: test build run app verify-bundle clean

test:
	go test -race ./...

build:
	mkdir -p $(BIN_DIR)
	go build -o $(BIN_DIR)/mailo ./cmd/mailo

run:
	go run ./cmd/mailo

app: build
	rm -rf $(APP_BUNDLE)
	mkdir -p $(APP_BUNDLE)/Contents/MacOS $(APP_BUNDLE)/Contents/Resources
	cp $(BIN_DIR)/mailo $(APP_BUNDLE)/Contents/MacOS/$(APP_NAME)
	go run ./cmd/genicon docs/assets/mailo.png $(APP_BUNDLE)/Contents/Resources/AppIcon.icns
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
		'  <key>CFBundleVersion</key><string>0.1.0</string>' \
		'  <key>CFBundleShortVersionString</key><string>0.1.0</string>' \
		'  <key>NSHighResolutionCapable</key><true/>' \
		'  <key>LSMinimumSystemVersion</key><string>13.0</string>' \
		'</dict>' \
		'</plist>' > $(APP_BUNDLE)/Contents/Info.plist
	codesign --force --deep --sign "$(EFFECTIVE_SIGN)" $(APP_BUNDLE)

verify-bundle: app
	test -f $(APP_BUNDLE)/Contents/MacOS/$(APP_NAME)
	test -f $(APP_BUNDLE)/Contents/Resources/AppIcon.icns
	test -f $(APP_BUNDLE)/Contents/Info.plist
	codesign --verify --deep --strict $(APP_BUNDLE)
	! find $(APP_BUNDLE) -type f \( -name '*.db' -o -name '*.sqlite*' -o -name '*.json' -o -name '*.env' -o -name '*.key' -o -name '*.pem' -o -name '*.log' \) | grep -q .
	@echo "Bundle verified clean: $(APP_BUNDLE)"

clean:
	rm -rf $(BIN_DIR)
