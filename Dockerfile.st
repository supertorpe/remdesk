# Built against alpine:3.22 (Dockerfile.jwm pins 3.21; the tags are independent).
FROM alpine:3.22 AS build

# st @ fdaadd5b1e1bc900769b3c38031c0a658e5cd4da from git://git.suckless.org/st,
# vendored verbatim under third_party/st/ (no build-time fetch) plus ONE
# recorded patch: third_party/st-scrollback.patch (#7 scrollback), applied
# below with --fuzz=0. The CI guard re-checks it applies to the committed
# tree on every build.
# Alpine has no libxft-static/libxrender-static/libXau-static/libXdmcp-static,
# so the Xft chain is built from source at pinned versions (same trust model
# as Dockerfile.jwm fetching JWM from GitHub).
RUN apk add --no-cache \
      build-base pkgconf curl tar file patch \
      libx11-dev libx11-static xorgproto \
      fontconfig-dev fontconfig-static freetype-dev freetype-static \
      expat-static bzip2-static zlib-static libpng-static zstd-static \
      brotli-static libxcb-static

WORKDIR /work
RUN for lib in libXau-1.0.12 libXdmcp-1.1.5 libXrender-0.9.13 libXft-2.3.9; do \
      curl -fsSL "https://www.x.org/releases/individual/lib/$lib.tar.gz" -o /tmp/x.tgz && \
      tar xzf /tmp/x.tgz -C /tmp && \
      (cd "/tmp/$lib" && ./configure --prefix=/usr/local --disable-shared && \
       make -j"$(nproc)" && make install) || exit 1; \
    done

COPY third_party/st /work
# The one recorded deviation from the pinned upstream tree (#7 scrollback):
# applied with --fuzz=0 so a stale patch fails the build loudly instead of
# silently mis-hunking. Paths are st-root-relative (a/st.c), matching the
# repo's `git apply --check --directory=third_party/st` CI guard.
COPY third_party/st-scrollback.patch /work/st-scrollback.patch
RUN cd /work && patch -p1 --fuzz=0 < st-scrollback.patch
RUN cd /work && \
    LIBS="-static -Wl,--start-group -lX11 -lXrender -lXau -lXdmcp -lxcb -lpng -lz -lbz2 -lzstd -lbrotlidec -lbrotlicommon -lexpat -lX11 -Wl,--end-group" && \
    make LDFLAGS="$LIBS" && \
    strip st && \
    file st | grep -q 'statically linked' && \
    test "$(wc -c < st)" -le 4194304 && \
    mkdir -p /out/bin && \
    install -m755 st /out/bin/st

FROM scratch AS export
COPY --from=build /out /
