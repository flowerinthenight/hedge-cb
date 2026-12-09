[![main](https://github.com/flowerinthenight/hedge-cb/actions/workflows/main.yml/badge.svg)](https://github.com/flowerinthenight/hedge-cb/actions/workflows/main.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/flowerinthenight/hedge-cb.svg)](https://pkg.go.dev/github.com/flowerinthenight/hedge-cb)

> [!IMPORTANT]
> The `v3` branch (default) aligns with [hedge v3](https://github.com/flowerinthenight/hedge) and targets [spindle-cb v3](https://github.com/flowerinthenight/spindle-cb) + ClockBound v3 (`main` / `3.0.0-rc.0`+). For the legacy ClockBound 2.0 / spindle v2 version, see the `main` branch.

## hedge-cb

An AWS-native cluster membership and coordination [Go](https://go.dev/) library built on [spindle-cb](https://github.com/flowerinthenight/spindle-cb), [aws/clock-bound](https://github.com/aws/clock-bound), and PostgreSQL. It is a focused port of [hedge v3](https://github.com/flowerinthenight/hedge) for AWS Auto Scaling Groups and clusters.

Features:

* **Cluster membership tracking:** Tracks dynamic member nodes across scaling events with `Members()` and `WithMembersChangedHandler`.
* **Leader election (`spindle-cb` v3):** Elects and maintains a single leader with monotonic `BIGINT` fencing tokens, cancellable leader `context.Context` via `WithLeaderCallback`, `HasLock()`, and `Leader()`.
* **Send & Streaming Send:** Any member node can send unary (`Send()`, `SendToLeader()`) or gRPC streaming (`StreamToLeader()`) messages to the current leader.
* **Pooled Broadcast & Streaming Broadcast:** Any node can broadcast to all members (or a subset via `BroadcastArgs.OnlySendTo`) using a per-peer TCP connection pool (`WithBroadcastPoolSize`, `WithBroadcastTimeout`) or gRPC streaming (`StreamBroadcast()`).

## Requirements

* A PostgreSQL database (Amazon Aurora PostgreSQL or Amazon RDS Multi-AZ recommended for synchronous/RPO=0 leader safety).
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

```sh
# Unit tests (no ClockBound or Postgres required):
go test -race -v ./...

# Include PostgreSQL integration tests:
POSTGRES_DSN="postgres://postgres:postgres@localhost:5432/spindle?sslmode=disable" \
  go test -race -v ./...
```

## Running the sample on AWS

An Amazon Linux 2023 cloud-init [startup script](./startup-aws-asg.sh) is provided for spinning up an EC2 [Auto Scaling Group](https://docs.aws.amazon.com/autoscaling/ec2/userguide/auto-scaling-groups.html) with ClockBound 3.0 and `hedge`. Update the `ExecStart` database DSN (or switch to IAM auth / Secrets Manager) before launching.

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

# Test the Send and Broadcast APIs on any instance:
$ curl -v localhost:9090/send -d "hello-leader"
$ curl -v localhost:9090/broadcast -d "hello-all"
$ curl -v localhost:9090/members
```

<p align="left">
  <img src="./assets/hedge-cb.png" title="hedge">
</p>

## License

This library is licensed under the [Apache 2.0 License](./LICENSE).
