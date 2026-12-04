# syntax=docker/dockerfile:1
# Build natively on the runner platform and cross-compile for the target (no QEMU).
FROM --platform=$BUILDPLATFORM golang:1.27.4-trixie AS build
WORKDIR /src
COPY go.mod go.su[m] ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/archiver ./cmd/archiver

FROM gcr.io/distroless/static-debian13:nonroot
ARG VERSION=dev
LABEL org.opencontainers.image.title="caldav-carddav-archiver" \
      org.opencontainers.image.description="One-way CalDAV/CardDAV archive" \
      org.opencontainers.image.licenses="AGPL-3.0-only" \
      org.opencontainers.image.source="https://github.com/virtualben89/caldav-carddav-archiver" \
      org.opencontainers.image.version="${VERSION}"
COPY --from=build /out/archiver /archiver
EXPOSE 8080
USER nonroot
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 CMD ["/archiver", "healthcheck"]
ENTRYPOINT ["/archiver"]
CMD ["serve"]
