# folder-apply, GitOps Reverser's own applier (cmd/folder-apply), an image of its own beside the
# operator's. Build from the repository root: docker build -f cmd/folder-apply/Dockerfile .
# Base images are pinned by digest, as the operator's are.
FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:6db9523eb7ed8157357b9730693b4f860d7b087b22b3beda68c31f222a90f3c4 AS builder

# Automatic platform arguments provided by Docker BuildKit: the build runs on the builder's
# platform and cross-compiles, so no emulation is needed for another architecture.
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspaces

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

# The applier imports the API types and its own packages, with the render they build with; the
# operator's packages are copied only because internal/ is one tree, and depguard keeps them out.
COPY cmd/folder-apply/ cmd/folder-apply/
COPY api/ api/
COPY internal/ internal/

RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags "-s -w" \
    -o folder-apply ./cmd/folder-apply

FROM gcr.io/distroless/static:debug@sha256:a97e59debfbb00f104068c1de7d9c6d4163abc117d437d97797ba31b14e9ce9f
WORKDIR /
COPY --from=builder /workspaces/folder-apply .
USER 65532:65532

ENTRYPOINT ["/folder-apply"]
