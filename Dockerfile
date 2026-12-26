# Kitz Print : programme compilé à part, puis posé sur Alpine avec Poppler (conversion des PDF)
FROM --platform=$BUILDPLATFORM golang:1-alpine AS build
WORKDIR /src
COPY . .
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w" -o /kitzprint .

FROM alpine:3
# Les PDF de Dolibarr utilisent Helvetica sans l'inclure : Liberation la remplace
RUN apk add --no-cache poppler-utils fontconfig font-liberation ca-certificates tzdata \
 && addgroup -g 1000 kitz && adduser -D -H -u 1000 -G kitz kitz \
 && mkdir /data && chown kitz:kitz /data && chmod 700 /data && fc-cache -f
COPY --from=build /kitzprint /usr/local/bin/kitzprint
USER kitz
RUN kitzprint selftest
ENV KITZPRINT_DATA=/data KITZPRINT_PORT=8632 HOME=/tmp
VOLUME /data
EXPOSE 8632
HEALTHCHECK --interval=60s --timeout=5s CMD ["kitzprint", "health"]
ENTRYPOINT ["kitzprint"]
