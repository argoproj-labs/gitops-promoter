# Build the dashboard UI
FROM node:24.19.0-bullseye-slim@sha256:7af27dbbe7d3e4512b83a49b8831463d5cbfdd2dce22675af73558f5ad66e8ef AS dashboard-builder
WORKDIR /workspace

# Copy package files first for better layer caching
COPY ui/components-lib/package*.json ./ui/components-lib/
COPY ui/dashboard/package*.json ./ui/dashboard/

# Copy all UI source files
COPY ui/ ./ui/

# Install components-lib dependencies first (use ci for reproducible install from lock file)
WORKDIR /workspace/ui/components-lib
RUN npm ci

# Install dashboard dependencies (application - has lock file)
WORKDIR /workspace/ui/dashboard
RUN npm ci

# Build the dashboard
WORKDIR /workspace/ui/dashboard
RUN npx vite build
RUN mkdir -p ../web/static && cp -r dist/* ../web/static/

# Build the gitops-promoter binary
FROM golang:1.26.11@sha256:6e59e17a20f13c102e49d82dffab66d41cffe6c266b225d82794328aea859ab5 AS builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace
# Copy the Go Modules manifests
COPY go.mod go.mod
COPY go.sum go.sum
# cache deps before building and copying source so that we don't need to re-download as much
# and so that source changes don't invalidate our downloaded layer
RUN go mod download

# Copy the go source
COPY cmd/ cmd/
COPY api/ api/
COPY applyconfiguration/ applyconfiguration/
COPY internal/ internal/
COPY hack/git/promoter_askpass.sh hack/git/promoter_askpass.sh
COPY ui/web/ ./ui/web/

# Copy the built static files from dashboard-builder for embedding
COPY --from=dashboard-builder /workspace/ui/web/static ./ui/web/static

# Build
# the GOARCH has not a default value to allow the binary be built according to the host where the command
# was called. For example, if we call make docker-build in a local env which has the Apple Silicon M1 SO
# the docker BUILDPLATFORM arg will be linux/arm64 when for Apple x86 it will be linux/amd64. Therefore,
# by leaving it empty we can ensure that the container and binary shipped on it will have the same platform.
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -o gitops-promoter cmd/main.go

# Use distroless as minimal base image to package the gitops-promoter binary
# Refer to https://github.com/GoogleContainerTools/distroless for more details
#FROM gcr.io/distroless/static:nonroot #TODO: figure out smallest/safest way to get git installed
FROM golang:1.26.11@sha256:63f132d58c1f589f0dcda584933a9bb44bfda1150f1506377f5a902f34d86033
WORKDIR /

# Install tini to handle process management and prevent process leaks
RUN apt-get update && apt-get install -y tini && apt-get clean && rm -rf /var/lib/apt/lists/*

RUN mkdir /git
COPY --from=builder /workspace/gitops-promoter .
COPY --from=builder /workspace/hack/git/promoter_askpass.sh /git/promoter_askpass.sh
ENV PATH="${PATH}:/git"
RUN echo "${PATH}" >> /etc/bash.bashrc
USER 65532:65532

ENTRYPOINT ["/usr/bin/tini", "--", "/gitops-promoter"]
