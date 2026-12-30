FROM golang:1.25-trixie
COPY . /go/src/github.com/flowerinthenight/hedge-cb/
WORKDIR /go/src/github.com/flowerinthenight/hedge-cb/example/
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y ca-certificates xz-utils && rm -rf /var/lib/apt/lists/* && \
    curl https://sh.rustup.rs -sSf | bash -s -- -y --profile minimal
RUN . "$HOME/.cargo/env"; ROOTDIR=$PWD; cd /tmp/ && git clone --depth 1 --branch 3.0.0 https://github.com/aws/clock-bound && \
    cp -v clock-bound/clock-bound-ffi/include/clockbound.h /usr/include/ && \
    cd /tmp/clock-bound/clock-bound-ffi/ && \
    rustup target add x86_64-unknown-linux-musl && \
    cargo build --release --target=x86_64-unknown-linux-musl && \
    cd /tmp/ && curl -sSL -O https://ziglang.org/download/0.17.1/zig-x86_64-linux-0.17.1.tar.xz && \
    tar -xf zig-x86_64-linux-0.17.1.tar.xz && cd $ROOTDIR/ && \
    CC="/tmp/zig-x86_64-linux-0.17.1/zig cc -target x86_64-linux-musl -I/tmp/clock-bound/clock-bound-ffi/include -L/tmp/clock-bound/target/x86_64-unknown-linux-musl/release -lunwind" \
    GOOS=linux GOARCH=amd64 CGO_ENABLED=1 \
    go build -v --ldflags '-linkmode=external -extldflags=-static'

FROM ubuntu:24.04
WORKDIR /app/
COPY --from=0 /go/src/github.com/flowerinthenight/hedge-cb/example/example .
ENTRYPOINT ["/app/example"]
CMD ["-db", "put-dsn-here"]
