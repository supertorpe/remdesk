# One build contract across sibling repos: no host Go toolchain is assumed.
IMAGE         := remdesk-build
UID_GID       := $(shell id -u):$(shell id -g)
CACHE         := $(CURDIR)/.cache
GOMOD_CACHE   := $(CACHE)/gomod
GOBUILD_CACHE := $(CACHE)/gobuild

CGO_ENABLED ?= 1
export CGO_ENABLED

GO ?= docker run --rm -u $(UID_GID) -e HOME=/tmp \
      -e GOTOOLCHAIN=auto \
      -e GOCACHE=/src/.cache/gobuild -e GOMODCACHE=/src/.cache/gomod \
      -e CGO_ENABLED=$(CGO_ENABLED) \
      -v $(CURDIR):/src -w /src $(IMAGE) go
GOFMT ?= docker run --rm -u $(UID_GID) -e HOME=/tmp \
      -e GOTOOLCHAIN=auto \
      -e GOCACHE=/src/.cache/gobuild -e GOMODCACHE=/src/.cache/gomod \
      -v $(CURDIR):/src -w /src $(IMAGE) gofmt

# Cross-compilation must pass GOOS/GOARCH and CGO_ENABLED into the container:
# a shell prefix on `docker run` is not visible to the container's `go`.
define GO_CROSS
docker run --rm -u $(UID_GID) -e HOME=/tmp \
  -e GOTOOLCHAIN=auto \
  -e GOCACHE=/src/.cache/gobuild -e GOMODCACHE=/src/.cache/gomod \
  -e CGO_ENABLED=0 -e GOOS=linux -e GOARCH=$(1) \
  -v $(CURDIR):/src -w /src $(IMAGE) go
endef

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)

JWM_VERSION    := 2.4.6
NOVNC_VERSION  := 1.7.0
RUNTIME_DIR    := $(CURDIR)/server/internal/runtime
WEB_DIR        := $(CURDIR)/server/internal/webui/web

GO_SOURCES = $$(find . -name .git -prune -o -name .cache -prune -o -name '*.go' -print)

$(GOMOD_CACHE) $(GOBUILD_CACHE):
	mkdir -p $@

.PHONY: image go-version mod test vet fmt fmt-check build clean

image:
	docker build -t $(IMAGE) -f Dockerfile.build .

go-version: image
	$(GO) version

mod: image | $(GOMOD_CACHE) $(GOBUILD_CACHE)
	$(GO) mod tidy

test: image | $(GOMOD_CACHE) $(GOBUILD_CACHE)
	$(GO) test ./server/... -race -count=1

vet: image | $(GOMOD_CACHE) $(GOBUILD_CACHE)
	$(GO) vet ./server/...

fmt: image
	$(GOFMT) -l -w $(GO_SOURCES)

fmt-check: image
	@out=$$($(GOFMT) -l $(GO_SOURCES)); test -z "$$out" || { echo "gofmt needed: $$out"; exit 1; }

build: image | $(GOMOD_CACHE) $(GOBUILD_CACHE)
	mkdir -p dist
	$(call GO_CROSS,amd64) build -trimpath -buildvcs=false -ldflags "$(LDFLAGS)" -o dist/remdesk-server-linux-amd64 ./server/cmd/remdesk-server
	$(call GO_CROSS,arm64) build -trimpath -buildvcs=false -ldflags "$(LDFLAGS)" -o dist/remdesk-server-linux-arm64 ./server/cmd/remdesk-server

.PHONY: release release-package

release: build
	$(MAKE) release-package

# Independently runnable so the test harness can verify packaging without Docker.
release-package:
	@test -n "$(VERSION)" || { echo "usage: make release VERSION=x.y.z"; exit 1; }
	@case "$(VERSION)" in [0-9]*.[0-9]*.[0-9]*) ;; *) echo "VERSION must look like x.y.z, got: $(VERSION)"; exit 1 ;; esac
	rm -rf dist/release
	mkdir -p dist/release/remdesk-$(VERSION)/dist
	cp remdesk dist/release/remdesk-$(VERSION)/remdesk
	echo "$(VERSION)" > dist/release/remdesk-$(VERSION)/VERSION
	cp dist/remdesk-server-linux-amd64 dist/remdesk-server-linux-arm64 dist/release/remdesk-$(VERSION)/dist/
	cd dist/release/remdesk-$(VERSION) && sha256sum remdesk VERSION dist/remdesk-server-linux-amd64 dist/remdesk-server-linux-arm64 > sha256sums.txt
	cp install.sh dist/release/
	tar -czf dist/remdesk-$(VERSION).tar.gz -C dist/release install.sh remdesk-$(VERSION)

clean:
	chmod -R u+w .cache 2>/dev/null || true
	rm -rf dist .cache server/internal/webui/web/app server/internal/webui/web/core server/internal/webui/web/vendor server/internal/webui/web/po server/internal/webui/web/vnc.html server/internal/webui/web/LICENSE.txt

.PHONY: runtime runtime-check assets

# Build the musl-free, statically linked JWM and st for both supported
# architectures. arm64 needs a native arm64 runner or binfmt/QEMU on amd64
# hosts:
#   docker run --rm --privileged tonistiigi/binfmt --install arm64
runtime:
	mkdir -p $(RUNTIME_DIR)
	@for arch in amd64 arm64; do \
	  for dockerfile in jwm st; do \
	    out=$$(mktemp -d); \
	    docker buildx build --platform linux/$$arch --output type=local,dest=$$out \
	      -f Dockerfile.$$dockerfile . || exit 1; \
	    docker run --rm -v $$out:/in -v $(CURDIR):/src -w /in alpine:3.22 \
	      sh -c 'apk add -q zstd tar && tar --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner -cf - bin | zstd -19 -T0 > /src/server/internal/runtime/'$$dockerfile'-linux-'$$arch'.tar.zst' || exit 1; \
	    rm -rf $$out; \
	  done; \
	done

# Verify the host-architecture archives contain static binaries within the
# size caps: jwm (archive < 6 MiB) and st (stripped binary <= 4 MiB,
# archive < 2 MiB).
runtime-check:
	@arch=$$(uname -m | sed -e 's/^x86_64$$/amd64/' -e 's/^aarch64$$/arm64/'); \
	  out=$$(mktemp -d); \
	  tar --zstd -xOf $(RUNTIME_DIR)/jwm-linux-$$arch.tar.zst bin/jwm > $$out/jwm; \
	  chmod +x $$out/jwm; \
	  file $$out/jwm | grep -q 'statically linked' || { echo "jwm is not static"; exit 1; }; \
	  sz=$$(wc -c < $(RUNTIME_DIR)/jwm-linux-$$arch.tar.zst); \
	  test $$sz -lt 6291456 || { echo "jwm archive too large: $$sz"; exit 1; }; \
	  tar --zstd -xOf $(RUNTIME_DIR)/st-linux-$$arch.tar.zst bin/st > $$out/st; \
	  chmod +x $$out/st; \
	  file $$out/st | grep -q 'statically linked' || { echo "st is not static"; exit 1; }; \
	  bsz=$$(wc -c < $$out/st); \
	  test $$bsz -le 4194304 || { echo "st binary too large: $$bsz"; exit 1; }; \
	  sz=$$(wc -c < $(RUNTIME_DIR)/st-linux-$$arch.tar.zst); \
	  test $$sz -lt 2097152 || { echo "st archive too large: $$sz"; exit 1; }; \
	  rm -rf $$out; \
	  echo "runtime archives OK ($$arch)"

# Vendor noVNC's ES-module assets; no npm build step is needed at v1.7.0.
assets:
	mkdir -p $(WEB_DIR)
	out=$$(mktemp -d); \
	  curl -fsSL https://github.com/novnc/noVNC/archive/refs/tags/v$(NOVNC_VERSION).tar.gz | tar xz -C $$out --strip-components=1; \
	  cp -R $$out/app $$out/core $$out/vendor $$out/po $(WEB_DIR)/; \
	  cp $$out/vnc.html $$out/LICENSE.txt $(WEB_DIR)/; \
	  rm -rf $$out

.PHONY: ci
ci: image | $(GOMOD_CACHE) $(GOBUILD_CACHE)
	$(MAKE) fmt-check
	$(MAKE) vet
	$(MAKE) test
	$(MAKE) build
	bash -n remdesk
	git apply --check --directory=third_party/st third_party/st-scrollback.patch
	./remdesk --version
	./remdesk --help >/dev/null
	tests/bash/test_launcher.sh
