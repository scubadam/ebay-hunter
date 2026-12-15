FROM golang:1.25-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/ebay-hunter ./cmd/ebay-hunter

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=builder /out/ebay-hunter /usr/local/bin/ebay-hunter
ENTRYPOINT ["/usr/local/bin/ebay-hunter"]
CMD ["run", "-config", "/config/watches.yaml"]
