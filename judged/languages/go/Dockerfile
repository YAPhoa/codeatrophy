# The Go language of judged: the toolchain from the official image, with
# the standard library already compiled into /judge/gocache so that a
# program does not rebuild it, and the contract under /judge (see
# docs/judge-engine.md).
FROM golang:1.27.4-bookworm
COPY judge/ /judge/
RUN GOCACHE=/judge/gocache CGO_ENABLED=0 GOFLAGS=-trimpath GOTOOLCHAIN=local go build std
