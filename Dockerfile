ARG ALPINE=alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2
FROM --platform=$BUILDPLATFORM golang:1.26-alpine@sha256:4d2cf55d41880773be5cf6ad35fbdd53d3555d44e476a7892594482eac973bbe AS toolchain

# Run tests natively with the same Alpine and FFmpeg packages as the runtime.
FROM --platform=$BUILDPLATFORM ${ALPINE} AS build
RUN apk add --no-cache ffmpeg
COPY --from=toolchain /usr/local/go /usr/local/go
ENV PATH="/usr/local/go/bin:${PATH}" GOTOOLCHAIN=local CGO_ENABLED=0
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY . .
ENV GOPROXY=off
RUN go test ./...
ARG TARGETOS TARGETARCH
ENV GOOS=${TARGETOS} GOARCH=${TARGETARCH}
RUN go build -trimpath -ldflags="-s -w" -o /rosetta ./cmd/rosetta
# Include notices for the modules linked into this target's binary.
RUN set -eu; \
    mkdir /licenses; \
    cp "$(go env GOROOT)/LICENSE" /licenses/go.LICENSE; \
    go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}}@{{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/rosetta > /modules; \
    sort -u /modules | while read -r name src; do \
        mkdir -p "/licenses/$name"; \
        cp "$src/LICENSE" "/licenses/$name/"; \
        for file in NOTICE PATENTS LICENSES; do \
            if [ -e "$src/$file" ]; then cp -R "$src/$file" "/licenses/$name/"; fi; \
        done; \
    done

FROM ${ALPINE}
RUN apk add --no-cache ffmpeg
RUN mkdir -p /licenses/ffmpeg && \
    ffmpeg -version > /licenses/ffmpeg/version.txt && \
    ffmpeg -hide_banner -L > /licenses/ffmpeg/NOTICE
USER 10001:10001
RUN test "$(id -u)" -ne 0 && ffmpeg -nostdin -loglevel error -f lavfi \
    -i color=size=16x16 -frames:v 1 -c:v libx264 -f h264 pipe:1 > /dev/null
COPY --from=build /rosetta /rosetta
COPY LICENSE /LICENSE
COPY --from=build /licenses/ /licenses/
ENTRYPOINT ["/rosetta"]
CMD ["simulate"]
