[![main](https://github.com/flowerinthenight/hedge-cb/actions/workflows/main.yml/badge.svg)](https://github.com/flowerinthenight/hedge-cb/actions/workflows/main.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/flowerinthenight/hedge-cb.svg)](https://pkg.go.dev/github.com/flowerinthenight/hedge-cb)

> [!IMPORTANT]
> The `v3` branch (default) aligns with [hedge v3](https://github.com/flowerinthenight/hedge) and targets [spindle-cb v3](https://github.com/flowerinthenight/spindle-cb) + ClockBound v3 (`main` / `3.0.0-rc.0`+). For the legacy ClockBound 2.0 / spindle v2 version, see the `main` branch.

## hedge-cb

An AWS-native cluster membership and fleet orchestration [Go](https://go.dev/) library built on [spindle-cb](https://github.com/flowerinthenight/spindle-cb), [aws/clock-bound](https://github.com/aws/clock-bound), and PostgreSQL / Aurora DSQL. It is the recommended variant for **AWS environments** (EC2 Auto Scaling Groups and EKS); for GCP environments (GKE and MIGs), use the Cloud Spanner-based [hedge](https://github.com/flowerinthenight/hedge) instead.

For fleet orchestration, prefer using `hedge-cb` over calling `spindle-cb` directly: `hedge-cb` embeds `spindle-cb` for leader election and adds membership tracking, leader-routed messaging, and pooled broadcasts in one package.

Features:

* **Cluster membership tracking:** Tracks dynamic member nodes across scaling events with `Members()` and `WithMembersChangedHandler`.
* **Leader election (`spindle-cb` v3):** Elects and maintains a single leader with monotonic `BIGINT` fencing tokens, cancellable leader `context.Context` via `WithLeaderCallback`, `HasLock()`, and `Leader()`.
* **Send & Streaming Send:** Any member node can send unary (`Send()`, `SendToLeader()`) or gRPC streaming (`StreamToLeader()`) messages to the current leader.
* **Pooled Broadcast & Streaming Broadcast:** Any node can broadcast to all members (or a subset via `BroadcastArgs.OnlySendTo`) using a per-peer TCP connection pool (`WithBroadcastPoolSize`, `WithBroadcastTimeout`) or gRPC streaming (`StreamBroadcast()`).

## Requirements

* A PostgreSQL-compatible database with synchronous/RPO=0 replication for leader safety: **Amazon Aurora DSQL** (serverless, active-active across 3 AZs, with no idle instances to pay for), **Amazon Aurora PostgreSQL**, or **Amazon RDS for PostgreSQL (Multi-AZ)**.
* The [ClockBound 3.0 daemon](https://github.com/aws/clock-bound) on each AWS host.
* TCP connectivity between cluster nodes on the configured `host:port` (and gRPC port, defaulting to `port+1`).

## Usage

```go
op := hedge.New(
    db,
    ":8080",
    "locktable",
    "my-cluster-lock",
    hedge.WithDuration(10), // seconds (minimum 5s)
    hedge.WithGroupSyncInterval(5*time.Second),
    hedge.WithEnsureTable(true),
    hedge.WithLeaderCallback(nil, func(ctx context.Context, state hedge.LeaderState) {
        log.Printf("leader=%v token=%d", state.Leader, state.Token)
    }),
    hedge.WithLeaderHandler(nil, func(data any, msg []byte) ([]byte, error) {
        return []byte("hello " + string(msg)), nil
    }),
    hedge.WithBroadcastHandler(nil, func(data any, msg []byte) ([]byte, error) {
        return []byte("broadcast " + string(msg)), nil
    }),
)

done := make(chan error, 1)
go op.Run(ctx, done)
```

## Testing

### Unit tests (no ClockBound or PostgreSQL required)

Covers options, membership management, TCP broadcast connection pooling (`pool_test.go`), and wire protocol handlers (`protocol_test.go`):

```sh
# macOS (or Linux with libclockbound installed):
go test -race -v ./...

# Linux without libclockbound installed:
CGO_ENABLED=0 go test -v ./...
```

### PostgreSQL and Aurora DSQL integration tests

Start a local PostgreSQL 16 container and set `POSTGRES_DSN` to also run `TestPostgresCluster` (uses an injected test clock via `WithClock`):

```sh
docker run --rm -d --name hedge-pg \
  -e POSTGRES_PASSWORD=postgres \
  -e POSTGRES_DB=spindle \
  -p 5432:5432 postgres:16

# macOS (or Linux with libclockbound installed):
POSTGRES_DSN="postgres://postgres:postgres@localhost:5432/spindle?sslmode=disable" \
  go test -race -v ./...

# Linux without libclockbound installed:
POSTGRES_DSN="postgres://postgres:postgres@localhost:5432/spindle?sslmode=disable" \
  CGO_ENABLED=0 go test -v ./...
```

**Using Amazon Aurora DSQL:** Works unmodified against Aurora DSQL. Configure your `*sql.DB` with IAM token refresh (for example, `awslabs/aurora-dsql-connectors/go/pgx` or a `pgx` `BeforeConnect` hook) and `db.SetConnMaxLifetime(45 * time.Minute)` to stay within Aurora DSQL's 1-hour connection limit. For quick CLI testing:

```sh
HOST="<cluster-id>.dsql.<region>.on.aws"
TOKEN=$(aws dsql generate-db-connect-admin-auth-token --region <region> --hostname "$HOST")
POSTGRES_DSN="postgres://admin:$(python3 -c 'import sys,urllib.parse; print(urllib.parse.quote(sys.argv[1], safe=""))' "$TOKEN")@${HOST}:5432/postgres?sslmode=require" \
  go test -race -v -run 'TestPostgresCluster' ./...
```

## Running a multi-node cluster on AWS

An Amazon Linux 2023 cloud-init [startup script](./startup-aws-asg.sh) is provided for spinning up an EC2 [Auto Scaling Group](https://docs.aws.amazon.com/autoscaling/ec2/userguide/auto-scaling-groups.html) with ClockBound 3.0 and `hedge`. Update the `ExecStart` database DSN (or switch to IAM auth / Secrets Manager) before launching, and ensure the security group allows intra-cluster TCP traffic on ports `8080` (hedge TCP), `8081` (hedge gRPC), and `5432` (PostgreSQL).

```sh
# Look up the latest Amazon Linux 2023 x86_64 AMI in your region:
$ AL2023_AMI=$(aws ssm get-parameter \
  --name /aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-x86_64 \
  --query 'Parameter.Value' --output text)

# Create a launch template (remove KeyName if using SSM Session Manager):
$ aws ec2 create-launch-template \
  --launch-template-name hedge-lt \
  --version-description version1 \
  --launch-template-data '{
    "UserData":"'"$(base64 -w 0 startup-aws-asg.sh)"'",
    "ImageId":"'"$AL2023_AMI"'",
    "InstanceType":"c6i.large",
    "KeyName":"keyName"
  }'

# Create a 3-node multi-AZ ASG (replace subnet IDs with your VPC subnets):
$ aws autoscaling create-auto-scaling-group \
  --auto-scaling-group-name hedge-asg \
  --launch-template LaunchTemplateName=hedge-lt,Version='1' \
  --min-size 3 \
  --max-size 3 \
  --tags Key=Name,Value=hedge-asg \
  --vpc-zone-identifier "{subnet1,subnet2,subnet3}"

# On any instance, verify ClockBound 3.0, cluster membership, and RPCs:
$ systemctl status clockbound hedge
$ curl -s localhost:9090/members
$ curl -s -X POST localhost:9090/send -d "hello-leader"
$ curl -s -X POST localhost:9090/broadcast -d "hello-all"
$ curl -s localhost:9090/streamsend
$ curl -s localhost:9090/streambroadcast

# Failover and rejoin smoke checks:
# - Ungraceful crash: kill -9 $(pidof hedge) on the leader; another node takes over
#   after lease expiry (~10s) and prunes the dead node from /members.
# - Graceful stop: systemctl stop hedge on the leader; another node takes over cleanly.
# - Rejoin: systemctl start hedge on stopped nodes; /members converges back to 3 nodes.
```

<p align="left">
  <img src="./assets/hedge-cb.png" title="hedge">
</p>

## License

This library is licensed under the [Apache 2.0 License](./LICENSE).
