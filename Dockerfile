FROM --platform=$BUILDPLATFORM golang:alpine AS builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -trimpath -ldflags="-s -w" -o /out/ebay-hunter ./cmd/ebay-hunter

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=builder /out/ebay-hunter /usr/local/bin/ebay-hunter
ENTRYPOINT ["/usr/local/bin/ebay-hunter"]
CMD ["run", "-config", "/config/watches.yaml"]
