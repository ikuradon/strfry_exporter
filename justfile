go := env("GO", "go")

build:
    CGO_ENABLED=0 {{go}} build -trimpath -o ./strfry_exporter .

test:
    {{go}} test -race ./...

lint:
    test -z "$(gofmt -l .)" || (gofmt -l . && false)
    {{go}} vet ./...
    {{go}} run honnef.co/go/tools/cmd/staticcheck@latest ./...

image:
    docker build -t local/strfry-exporter:v2 \
      --build-arg VERSION="$(git describe --tags --always --dirty)" \
      --build-arg REVISION="$(git rev-parse HEAD)" .

# Regenerate LMDB fixtures with Debian bookworm's liblmdb0 (same as production strfry).
fixtures:
    docker run --rm -v "$PWD/internal/lmdbfile/testdata:/out" debian:bookworm-slim sh -c '\
      apt-get update -qq >/dev/null && \
      apt-get install -y -qq --no-install-recommends python3-lmdb lmdb-utils >/dev/null && \
      python3 /out/gen.py /out && \
      chown -R "$(stat -c %u:%g /out)" /out'
