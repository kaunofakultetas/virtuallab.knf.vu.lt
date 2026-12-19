# labnet's binary, built without a Go toolchain on the host. labnet runs as a
# systemd service (deploy/labnet.service), not in a container; this only
# builds it:
#
#   docker build --target bin --output type=local,dest=<dir> labnet
#
# leaves <dir>/labnet. install.sh and runUpdateThisStack.sh do this.

FROM golang:1.27.3-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/labnet ./cmd/labnet

FROM scratch AS bin
COPY --from=build /out/labnet /labnet
