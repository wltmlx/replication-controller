FROM golang:1.22 as builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /out/controller ./main.go

FROM gcr.io/distroless/base-debian12:nonroot
USER nonroot:nonroot
COPY --from=builder /out/controller /controller
ENTRYPOINT ["/controller"]
