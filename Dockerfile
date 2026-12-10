# meta arg for final base image
ARG FINAL_IMAGE=docker.io/moby/buildkit:v0.34.1

# Build on the build host's platform; Go cross-compiles for TARGETARCH.
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build-base

ARG GIT_TAG
ENV VERSION=${GIT_TAG:-dev}

WORKDIR /src

# Install build dependencies 
RUN apk update && \
	apk add --no-cache ca-certificates && \
	update-ca-certificates

# Copy dependency manifests and vendor directory first for better caching
COPY go.mod go.sum ./
COPY vendor vendor

# Copy the rest of the application source code
COPY *.go .
COPY ./pkg ./pkg

# Declared here so that only this step depends on the target platform.
ARG TARGETOS
ARG TARGETARCH
RUN GOARCH=${TARGETARCH} GOOS=${TARGETOS:-linux} CGO_ENABLED=0 go build \
	-v \
	-ldflags "-w -s -extldflags '-static' -X main.VERSION=${VERSION}" \
	-tags "osusergo netgo static_build seccomp" \
	-o /usr/local/bin/container-builder-shim

# Final Image
FROM ${FINAL_IMAGE} AS final
LABEL org.opencontainers.image.source=https://github.com/apple/container-builder-shim
RUN apk add --no-cache ca-certificates
COPY --from=build-base /usr/local/bin/container-builder-shim /usr/local/bin/container-builder-shim
COPY LICENSE NOTICE.md /licenses/

ENTRYPOINT ["/usr/local/bin/container-builder-shim"]
