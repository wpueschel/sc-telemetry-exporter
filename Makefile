BIN       := sc-telemetry-exporter
VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS   := -s -w -X main.version=$(VERSION)
PLATFORMS := windows/amd64 linux/amd64
SDK       := third_party/starcitizen-sdk

.PHONY: build test proto dist licenses clean

# Binary for this machine.
build:
	go build -trimpath -ldflags '$(LDFLAGS)' -o dist/$(BIN) .

test:
	go vet ./...
	go test -race ./...

# Go code from the vendored SDK protos, after copying in a new SDK release. buf compiles them without protoc.
proto:
	go run github.com/bufbuild/buf/cmd/buf@v1.76.0 generate --template $(SDK)/buf.gen.yaml

# Release binaries and checksums, as published by the release workflow.
# The nowindow build uses the Windows GUI subsystem, so Windows opens no console window for it (autostart).
dist: clean
	@for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; ext=; \
		if [ "$$os" = windows ]; then ext=.exe; fi; \
		out=dist/$(BIN)_$(VERSION)_$${os}_$${arch}$$ext; \
		echo "build $$out"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags '$(LDFLAGS)' -o $$out . || exit 1; \
	done
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags '$(LDFLAGS) -H=windowsgui' -o dist/$(BIN)_$(VERSION)_windows_amd64_nowindow.exe .
	cd dist && shasum -a 256 $(BIN)_* > SHA256SUMS
	@$(MAKE) --no-print-directory licenses

# License texts of everything compiled into the release binaries: required to ship Apache-2.0 and BSD code,
# and CIG's licence for the SDK schema.
licenses:
	@mkdir -p dist
	@{ \
		printf '%s\n' "This file lists the licenses of third-party code in the sc-telemetry-exporter binaries." ""; \
		printf '==== Go standard library %s\n\n' "$$(go env GOVERSION)"; \
		root=$$(go env GOROOT); \
		cat "$$root/LICENSE" 2>/dev/null || cat "$$root/../LICENSE" || exit 1; echo; \
		for p in $(PLATFORMS); do \
			GOOS=$${p%/*} GOARCH=$${p#*/} go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' . || exit 1; \
		done | sort -u | while read -r path version dir; do \
			printf '==== %s %s\n\n' "$$path" "$$version"; found=; \
			for f in "$$dir"/LICENSE* "$$dir"/LICENCE* "$$dir"/COPYING* "$$dir"/NOTICE* "$$dir"/PATENTS*; do \
				if [ -f "$$f" ]; then cat "$$f"; echo; found=1; fi; \
			done; \
			if [ -z "$$found" ]; then echo "no license file in $$dir" >&2; exit 1; fi; \
		done; \
		printf '==== Star Citizen SDK telemetry schema, compiled from the unmodified protos (see %s/README.md)\n\n' "$(SDK)"; \
		cat $(SDK)/LICENSE $(SDK)/NOTICE || exit 1; \
	} > dist/THIRD_PARTY_LICENSES

clean:
	rm -rf dist
