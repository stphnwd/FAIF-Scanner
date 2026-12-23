FROM docker.io/library/golang:1.26-alpine AS build
WORKDIR /src
COPY server/. .
RUN CGO_ENABLED=0 go build -trimpath -o /rdio-scanner .

FROM docker.io/library/alpine:latest
LABEL maintainer="Chrystian Huot <chrystian.huot@saubeo.solutions>"
WORKDIR /app
ENV DOCKER=1
RUN mkdir -p /app/data && \
    apk --no-cache --no-progress add ffmpeg mailcap tzdata
COPY --from=build /rdio-scanner ./rdio-scanner
VOLUME [ "/app/data" ]
EXPOSE 3000
ENTRYPOINT [ "./rdio-scanner", "-base_dir", "/app/data" ]
