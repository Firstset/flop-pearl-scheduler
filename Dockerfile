# flop-pearl-scheduler as a container image. How to run it: deploy/docker/docker-compose.yml
# and docs/deployment.md. The image holds the static binary and the run script; nvidia-smi is
# not in it: the NVIDIA Container Toolkit puts the host's own into the container.
FROM golang:1.23-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/flop-pearl-scheduler .

FROM debian:bookworm-slim
COPY --from=build /out/flop-pearl-scheduler /usr/local/bin/flop-pearl-scheduler
COPY deploy/script/run.sh /usr/local/bin/flop-pearl-scheduler-run
# The run script removes the Pearl container when the scheduler exits. Docker does the restart.
ENV RESTART=0
ENTRYPOINT ["/usr/local/bin/flop-pearl-scheduler-run"]
