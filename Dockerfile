FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /forgejo-runner-controller .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /forgejo-runner-controller /forgejo-runner-controller
USER 65532:65532
ENTRYPOINT ["/forgejo-runner-controller"]
