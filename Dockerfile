FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/buzzsaw ./cmd/buzzsaw

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/buzzsaw /buzzsaw
EXPOSE 8088
ENTRYPOINT ["/buzzsaw"]
CMD ["serve", "--addr", "0.0.0.0:8088", "--cache-dir", "/cache"]
