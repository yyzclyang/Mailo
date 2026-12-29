export APP_VERSION MIN_MACOS_VERSION SIGN_IDENTITY DMG_SUFFIX CGO_CFLAGS CGO_LDFLAGS

.NOTPARALLEL:
.PHONY: test build run app verify-bundle dmg clean

test:
	go test -race ./...

build:
	go run ./cmd/build build

run: build
	dist/mailo

app: build
	go run ./cmd/build app

verify-bundle: app
	go run ./cmd/build verify-bundle

dmg: verify-bundle
	go run ./cmd/build dmg

clean:
	rm -rf dist
