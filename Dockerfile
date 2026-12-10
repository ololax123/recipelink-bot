# ---- build ----
FROM --platform=$BUILDPLATFORM golang:1.24-alpine AS build
RUN apk add --no-cache ca-certificates
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
ARG TARGETOS TARGETARCH TARGETVARIANT
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GOARM=${TARGETVARIANT#v} \
    go build -trimpath -ldflags="-s -w" -o /out/recipelink-bot .

# ---- runtime: the binary, CA certs, and yt-dlp + ffmpeg for the video-frame step ----
# (set FRAME_FALLBACK=0 if you do not want it; the bot also skips that step by
# itself when yt-dlp or ffmpeg are missing)
FROM alpine:3.21
RUN apk add --no-cache ca-certificates ffmpeg yt-dlp
COPY --from=build /out/recipelink-bot /recipelink-bot
ENV HOME=/tmp XDG_CACHE_HOME=/tmp
USER 10001:10001
ENTRYPOINT ["/recipelink-bot"]
