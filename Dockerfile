# Release image. It ignores go.work, so payment-shared comes from its tag.
FROM golang:1.27.5-alpine AS build
WORKDIR /src
COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build \
	GOWORK=off CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /provider-service .

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /provider-service /provider-service
USER 65532:65532
ENTRYPOINT ["/provider-service"]
