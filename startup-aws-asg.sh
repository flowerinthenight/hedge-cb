#!/bin/bash
set -euo pipefail

dnf install -y gcc git jq

export HOME=/root
export CARGO_HOME=/root/.cargo
export RUSTUP_HOME=/root/.rustup
curl --proto '=https' --tlsv1.2 -sSf https://sh.rustup.rs | sh -s -- -y --profile minimal
export PATH="/root/.cargo/bin:$PATH"

git clone --depth 1 --branch 3.0.0 https://github.com/aws/clock-bound /opt/clock-bound
cd /opt/clock-bound

cargo build --release -p clock-bound --features daemon --bin clockbound --bin cbctl
cargo build --release -p clock-bound-ffi

install -m 755 target/release/clockbound /usr/bin/clockbound
install -m 755 target/release/cbctl /usr/bin/cbctl
install -m 755 clock-bound/assets/configure_phc /usr/sbin/configure_phc
install -m 644 clock-bound/assets/clockbound.service /usr/lib/systemd/system/clockbound.service
install -m 644 clock-bound-ffi/include/clockbound.h /usr/include/clockbound.h
install -m 644 target/release/libclockbound.a /usr/lib/libclockbound.a
install -m 755 target/release/libclockbound.so /usr/lib/libclockbound.so
ldconfig

mkdir -p /var/log/clockbound /var/run/clockbound
install -m 644 clock-bound/assets/example-config-logging-only.toml /etc/clockbound.toml

/usr/sbin/configure_phc || true

# ClockBound 3.0 replaces chronyd/ntpd/systemd-timesyncd directly.
systemctl disable --now chronyd 2>/dev/null || true
systemctl daemon-reload
systemctl enable --now clockbound
systemctl status clockbound --no-pager

METADATA_TOKEN=$(curl -sS -X PUT "http://169.254.169.254/latest/api/token" -H "X-aws-ec2-metadata-token-ttl-seconds: 21600")
INTERNAL_IP=$(curl -sS -H "X-aws-ec2-metadata-token: $METADATA_TOKEN" http://169.254.169.254/latest/meta-data/local-ipv4)
mkdir -p /etc/hedge && echo -n "$INTERNAL_IP" > /etc/hedge/internal-ip

SAMPLE_VERSION=$(curl -sS https://api.github.com/repos/flowerinthenight/hedge-cb/releases | jq -r '.[0].tag_name')
cd /tmp && curl -sSL -O "https://github.com/flowerinthenight/hedge-cb/releases/download/${SAMPLE_VERSION}/hedge-${SAMPLE_VERSION}-x86_64-linux.tar.gz"
tar xzf "hedge-${SAMPLE_VERSION}-x86_64-linux.tar.gz"
install -m 755 example /usr/local/bin/hedge

# NOTE: Passing DB credentials on the command line is NOT recommended for production.
# Use an IAM role with RDS IAM auth or AWS Secrets Manager instead.
cat >/usr/lib/systemd/system/hedge.service <<EOL
[Unit]
Description=Hedge
After=network-online.target clockbound.service
Requires=clockbound.service

[Service]
Type=simple
Restart=always
RestartSec=10
ExecStart=/usr/local/bin/hedge -db postgres://postgres:pass@location.rds.amazonaws.com:5432/dbname

[Install]
WantedBy=multi-user.target
EOL

systemctl daemon-reload
systemctl enable --now hedge
systemctl status hedge --no-pager
