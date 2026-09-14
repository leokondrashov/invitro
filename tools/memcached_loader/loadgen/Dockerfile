FROM golang:1.22-bookworm AS build
WORKDIR /src
COPY go.mod ./
COPY main.go ./
RUN CGO_ENABLED=0 go build -o /loadgen .

FROM gcr.io/distroless/static-debian12
COPY --from=build /loadgen /loadgen
ENTRYPOINT ["/loadgen"]
