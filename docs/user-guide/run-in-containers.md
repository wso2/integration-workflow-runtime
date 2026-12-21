---
title: Run in containers
description: Run the Workflow Runtime's container image with Docker, Docker Compose, Amazon ECS or Kubernetes.
keywords: [wso2 integrator, workflow runtime, docker, container, compose, kubernetes, ecs]
---

# Run in containers

One image serves every profile, for linux/amd64 and linux/arm64. It runs as a non-root user from
`/opt/wso2-workflow-runtime`, and its entry point, `workflow-runtime`, starts the engine with
`/opt/wso2-workflow-runtime/conf/runtime.toml`. Mount your configuration there.

:::info
Until the first release, test images are at `ghcr.io/wso2/integration-workflow-runtime:nightly`. Releases are
published to WSO2's registry.
:::

## In a container, set the addresses

The container's IP address is known only at start, so let the engine find it:

```toml
[engine]
bindAddress = "0.0.0.0"
broadcastAddress = "auto"
```

`auto` picks the container's first non-loopback address.

## Run it

Keep the database password in a file only you can read, not on the command line, where it would show in your
shell history and in `ps`. Docker still copies every `--env-file` value into the container's configuration, so
`docker inspect` shows the password to anyone with Docker access on the host. In production, let your platform's
secret store inject it, or write it into the mounted `runtime.toml` and make that file readable by the image's user
only. Create `workflow.env` with mode 600 and the line
`WORKFLOW_DB_PASSWORD=<password>`:

```bash
install -m 600 /dev/null workflow.env
"${EDITOR:-vi}" workflow.env
```

```bash
docker run -d --name workflow-runtime -p 7233:7233 \
  --env-file workflow.env \
  -v "$PWD/runtime.toml:/opt/wso2-workflow-runtime/conf/runtime.toml:ro" \
  -v "$PWD/certs:/opt/wso2-workflow-runtime/conf/certs:ro" \
  <image>:<version>
```

The image runs as the distroless `nonroot` user (UID 65532), so it must be able to read the mounted private key. Give
the key to that user rather than making it readable by everyone, for example
`sudo chown 65532 certs/engine.key && sudo chmod 600 certs/engine.key`, or use your platform's secret store.
That user cannot write inside `/opt/wso2-workflow-runtime`, so leave `logFile` unset: the engine logs to standard
output, which `docker logs` and your platform collect.

Arguments after the image are passed to `workflow-runtime`, for example `--allow-no-auth` when trying it out. An
engine without authentication must not be reachable from other machines, so publish its port on loopback only:
`-p 127.0.0.1:7233:7233`.

For a throwaway development engine with no configuration at all:

```bash
docker run --rm -p 127.0.0.1:7233:7233 <image>:<version> dev --ip 0.0.0.0
```

## Try it with Docker Compose

The source repository's `distribution/docker/compose.yml` runs the runtime with PostgreSQL on one machine, without
TLS or authentication:

```bash
WORKFLOW_RUNTIME_IMAGE=<image>:<version> docker compose -f distribution/docker/compose.yml up
```

Its `setup` service creates the `default` namespace, with the `WorkflowKind` search attribute, once the engine is
healthy; then point an integration at `localhost:7233` ([Connect an integration](connect-an-integration.md)).

## Health checks

The image includes `workflow-cli`, and the image has no shell, so give the health check its path:

```yaml
healthcheck:
  test: ["CMD", "/opt/wso2-workflow-runtime/bin/workflow-cli", "operator", "cluster", "health"]
```

On a node that runs another profile, check its own service and port, for example
`--service history --address 127.0.0.1:7234`, adding the internode certificate flags when internode TLS is on, and
`--tls-server-name` with the name in the internode certificate, since it does not hold `127.0.0.1`
([Manage the engine with workflow-cli](manage-with-workflow-cli.md#check-the-engine)). In Kubernetes, use the same
command as the readiness probe.

## Amazon ECS and Kubernetes

- Store `runtime.toml` in a config map (Kubernetes) or a mounted file (ECS) and the database password in a
  secret passed as `WORKFLOW_DB_PASSWORD`.
- Run one deployment or service per profile when splitting the engine ([Run across several nodes](scale-across-nodes.md)),
  each with its own `runtime.toml` differing only in `[runtime] profiles`.
- Expose port 7233 of the frontend tasks or pods through a TCP load balancer. The other ports are only for traffic
  between the engine's tasks or pods.
