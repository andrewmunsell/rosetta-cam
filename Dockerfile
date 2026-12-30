ARG ALPINE=alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2
FROM --platform=$BUILDPLATFORM golang:1.26-alpine@sha256:4d2cf55d41880773be5cf6ad35fbdd53d3555d44e476a7892594482eac973bbe AS toolchain

FROM ${ALPINE} AS native
RUN apk add --no-cache build-base pkgconf ffmpeg-dev
WORKDIR /native
COPY native/media/ ./
RUN make rosetta-media

# Run tests natively with the same Alpine and FFmpeg packages as the runtime.
FROM --platform=$BUILDPLATFORM ${ALPINE} AS build
RUN apk add --no-cache ffmpeg nodejs npm build-base pkgconf ffmpeg-dev python3
COPY --from=toolchain /usr/local/go /usr/local/go
ENV PATH="/usr/local/go/bin:${PATH}" GOTOOLCHAIN=local CGO_ENABLED=0
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY adapters/camera/eufy/package*.json adapters/camera/eufy/
RUN cd adapters/camera/eufy && npm ci --ignore-scripts --no-fund --no-audit
COPY . .
ENV GOPROXY=off
RUN --network=none make -C native/media test && cp native/media/rosetta-media /usr/local/bin/
RUN --network=none cd adapters/camera/eufy && npm run check && npm test
RUN --network=none ROSETTA_EUFY_TEST=1 ROSETTA_MEDIA_TEST=1 go test ./...
# The bundled SDK and its dependencies are pure JS. Never ship test code,
# development dependencies, npm, installation scripts or writable source.
RUN cd adapters/camera/eufy && npm prune --ignore-scripts --omit=dev --offline --no-fund --no-audit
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

FROM ${ALPINE} AS runtime
RUN apk add --no-cache ffmpeg nodejs
COPY --from=native /native/rosetta-media /usr/local/bin/rosetta-media
COPY --from=build /src/adapters/camera/eufy/node_modules/ /opt/rosetta/adapters/camera/eufy/node_modules/
COPY adapters/camera/eufy/package.json /opt/rosetta/adapters/camera/eufy/
COPY adapters/camera/eufy/src/ /opt/rosetta/adapters/camera/eufy/src/
COPY adapters/camera/shared/ /opt/rosetta/adapters/camera/shared/
COPY internal/worker/wire/worker.proto /opt/rosetta/internal/worker/wire/
RUN mkdir -p /licenses/ffmpeg && \
    ffmpeg -version > /licenses/ffmpeg/version.txt && \
    ffmpeg -hide_banner -L > /licenses/ffmpeg/NOTICE
USER 10001:10001
RUN --network=none node --input-type=module -e 'import "/opt/rosetta/adapters/camera/eufy/src/worker.ts"'
RUN test "$(id -u)" -ne 0 && rosetta-media 320 180 10 750 software - </dev/null && ffmpeg -nostdin -loglevel error -f lavfi \
    -i color=size=16x16 -frames:v 1 -c:v libx264 -f h264 pipe:1 > /dev/null
COPY --from=build /rosetta /rosetta
COPY LICENSE /LICENSE
COPY --from=build /licenses/ /licenses/
ENTRYPOINT ["/rosetta"]
CMD ["simulate"]

# GPU access is granted only at run time, with an explicit render node.
FROM runtime AS intel
USER root
RUN test "$(apk --print-arch)" = x86_64 && apk add --no-cache intel-media-driver libva-utils && \
    test -f /usr/lib/dri/iHD_drv_video.so && ffmpeg -hide_banner -encoders | grep -q h264_vaapi
USER 10001:10001

FROM runtime AS cpu
