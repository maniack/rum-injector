# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM node:24-alpine AS web
WORKDIR /web
COPY web/package.json web/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY web/rum-mini.js ./
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.27 AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /rum-injector ./cmd/rum-injector

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /rum-injector /rum-injector
COPY --from=web /web/dist /assets
EXPOSE 9001 8080 8081
# numeric, so runAsNonRoot can verify it (distroless nonroot = 65532)
USER 65532:65532
ENTRYPOINT ["/rum-injector"]
