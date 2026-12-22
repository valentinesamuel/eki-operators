FROM golang:1.27 AS build

ARG PROG

WORKDIR /src

COPY . .

WORKDIR /src/${PROG}

RUN CGO_ENABLED=0 go build -o /app .

FROM gcr.io/distroless/static:nonroot

COPY --from=build /app /app

USER 65532:65532

ENTRYPOINT ["/app"]
