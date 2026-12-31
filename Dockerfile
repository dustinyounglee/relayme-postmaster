# docker build -t relayme-postmaster-v2:dev .
FROM --platform=$BUILDPLATFORM golang:1.26.1 AS build
ARG TARGETOS TARGETARCH
ENV CGO_ENABLED=0 GOWORK=off
WORKDIR /src/postmaster-v2
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN mkdir -m 0700 /empty-smtp && touch /empty-smtp/.keep && mkdir /empty-data /empty-status && touch /empty-status/.keep

FROM build AS ingress-build
RUN GOOS=$TARGETOS GOARCH=$TARGETARCH go build -mod=readonly -trimpath -o /out/ingress ./cmd/ingress

FROM scratch AS ingress
COPY LICENSE /LICENSE
COPY THIRD_PARTY_NOTICES.txt /THIRD_PARTY_NOTICES.txt
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=ingress-build /out/ingress /ingress
COPY --from=build --chown=1000:1000 /empty-data /data
COPY --from=build --chown=1000:1000 /empty-status /run/postmaster-status
USER 1000:1000
ENTRYPOINT ["/ingress", "/config/ingress.json"]

FROM build AS postmaster-build
RUN GOOS=$TARGETOS GOARCH=$TARGETARCH go build -mod=readonly -trimpath -o /out/postmaster-v2 ./cmd/postmaster

FROM scratch
LABEL org.opencontainers.image.source="https://github.com/dustinyounglee/relayme-postmaster" org.opencontainers.image.licenses="AGPL-3.0-only"
COPY LICENSE /LICENSE
COPY internal/moximap/LICENSE.MIT /MOX-IMAP-LICENSE.MIT
COPY THIRD_PARTY_NOTICES.txt /THIRD_PARTY_NOTICES.txt
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=postmaster-build /out/postmaster-v2 /postmaster-v2
COPY --from=build --chown=1000:1000 --chmod=0700 /empty-smtp /run/managed-smtp
COPY --from=build --chown=1000:1000 /empty-data /data
COPY --from=build --chown=1000:1000 /empty-status /run/postmaster-status
USER 1000:1000
ENV PM_DATA=/data PM_IMAPS=:1993 PM_SMTPS=:1465 PM_SUBMISSION=:1587 TMPDIR=/data
EXPOSE 1993 1465 1587
ENTRYPOINT ["/postmaster-v2"]
CMD ["serve"]
