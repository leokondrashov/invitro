FROM golang:1.23.0 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
RUN CGO_ENABLED=0 go build -trimpath -o /page-probe .

FROM scratch
COPY --from=build /page-probe /page-probe
EXPOSE 50051
ENTRYPOINT ["/page-probe"]
