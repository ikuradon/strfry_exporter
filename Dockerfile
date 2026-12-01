# syntax=docker/dockerfile:1
FROM golang:1.27.4-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG VERSION=dev
ARG REVISION=
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -buildvcs=false -trimpath -ldflags "-s -w -X main.version=${VERSION} -X main.buildRevision=${REVISION}" -o /out/strfry_exporter .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/strfry_exporter /strfry_exporter
USER nonroot:nonroot
EXPOSE 9777
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 CMD ["/strfry_exporter", "-healthcheck"]
ENTRYPOINT ["/strfry_exporter"]
CMD ["-db-dir=/strfry-db", "-listen=:9777"]
