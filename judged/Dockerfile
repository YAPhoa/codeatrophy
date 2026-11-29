# judged with its languages. Build it with "make judged-image", which runs
# docker-bake.hcl: each language under languages/ is an image of its own,
# and its file system becomes that language's root here.

FROM golang:1.27.4-bookworm AS build
WORKDIR /src
COPY go.mod ./
COPY api ./api
COPY cmd ./cmd
COPY engine ./engine
COPY language ./language
COPY sandbox ./sandbox
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/judged ./cmd/judged

FROM debian:bookworm-slim AS nsjail
RUN apt-get update && apt-get install -y --no-install-recommends \
      autoconf bison ca-certificates flex g++ gcc git libnl-route-3-dev libprotobuf-dev \
      libtool make pkg-config protobuf-compiler \
 && rm -rf /var/lib/apt/lists/*
RUN git clone --depth 1 --branch 3.4 https://github.com/google/nsjail.git /nsjail \
 && make -C /nsjail -j"$(nproc)"

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends libnl-route-3-200 libprotobuf32 \
 && rm -rf /var/lib/apt/lists/*
COPY --from=nsjail /nsjail/nsjail /usr/local/bin/nsjail
COPY --from=build /out/judged /usr/local/bin/judged
COPY --from=lang-c / /opt/judged/languages/c/
COPY --from=lang-python / /opt/judged/languages/python/
COPY --from=lang-go / /opt/judged/languages/go/
# Mount points inside each language's read-only root: the work directory
# and the three devices a jail gets.
RUN for l in /opt/judged/languages/*; do \
      mkdir -p "$l/work" "$l/dev" "$l/tmp" && touch "$l/dev/null" "$l/dev/zero" "$l/dev/urandom"; \
    done
ENTRYPOINT ["/usr/local/bin/judged"]
