FROM --platform=$BUILDPLATFORM golang:1.26-alpine@sha256:4d2cf55d41880773be5cf6ad35fbdd53d3555d44e476a7892594482eac973bbe AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download && go mod verify && \
    yaml="$(go list -m -f '{{.Dir}}' go.yaml.in/yaml/v4)" && \
    mkdir /yaml-license && cp "$yaml/LICENSE" "$yaml/NOTICE" /yaml-license/
COPY . .
ENV CGO_ENABLED=0 GOPROXY=off
RUN go test ./...
ARG TARGETOS TARGETARCH
RUN GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /rosetta ./cmd/rosetta

FROM scratch
COPY --from=build /rosetta /rosetta
COPY LICENSE /LICENSE
COPY --from=build /yaml-license/ /licenses/go-yaml/
USER 10001:10001
ENTRYPOINT ["/rosetta"]
CMD ["simulate"]
