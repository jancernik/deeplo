# dev environment

A local deeplo setup that runs the real flow end to end: a daemon built from this checkout, a git forge, and deploy targets with OpenSSH and Docker Engine. Everything runs in containers on your Docker Engine.

Tests come first (`make check`, `make test-integration`). Use this to see a change working like a production install.

## Requirements

Linux, Docker Engine with Compose v2 and cgroup v2, Go, git, curl, ssh and ssh-keygen.

## Start

```bash
dev/dev up        # or: make dev
dev/dev open      # dashboard URL and token, repo and config paths
```

`up` builds the images, starts two VMs, seeds the sample apps into the forge and starts the daemon. The first run takes about a minute, later runs a few seconds.

| Port (localhost) | Service                                       |
| ---------------- | --------------------------------------------- |
| `18471`          | Dashboard                                     |
| `18470`          | Webhooks and health                           |
| `18480`          | Forge: the webhooks sent and GitHub API calls |
| `18422`          | Forge SSH, used by the clones in `dev/.state` |
| `18501`, `18502` | The `web` app on vm-1 and vm-2                |

Set `DEEPLO_DEV_PORT_BASE` before the first `up` to move them all.

## Modes

```bash
dev/dev up --mode dev      # the binary built on the host, as a plain process (default)
dev/dev up --mode image    # the image from the repo Dockerfile, like the Docker guide
dev/dev up --mode native   # scripts/install.sh and systemd, like a server install
```

The topology is the same in every mode. Image mode needs uid 1000, like the Docker image guide.

## Everyday loop

```bash
dev/dev reload       # rebuild deeplo from this checkout and restart it
dev/dev watch        # reload on every save
dev/dev push web     # bump the web app and push it, the webhook deploys it
dev/dev cli deploys history
dev/dev logs
```

The sample apps are cloned in `dev/.state/apps`: edit, commit and `git push` there. The config is `dev/.state/config.yml` and reloads on save. With `up --config repo` it lives in a repo on the forge instead, cloned in `dev/.state/deeplo-config`.

## Scenarios

```bash
dev/dev break web          # an image tag that does not exist
dev/dev unhealthy web      # a healthcheck that always fails
dev/dev slow web 20        # a 20s start
dev/dev fix web            # back to the defaults
dev/dev offline vm-2       # freeze a VM, SSH to it times out
dev/dev online vm-2
dev/dev rotate-hostkey vm-1
dev/dev trust vm-1         # accept the new host key
```

## Smoke test

```bash
dev/dev e2e                # dev mode, or: make e2e
dev/dev e2e --mode native
```

Resets the environment, starts it in the mode and checks pushes, webhooks, reporting, failures, config reloads and host keys. It takes about a minute and a half, and leaves the environment up.

## Isolation

Only Docker objects of the `deeplo-dev` project, the built images and build caches are created outside `dev/.state`. Nothing touches the host's systemd, `/etc`, `~/.ssh` or git config, and git and ssh run without your agent. Ports bind to `127.0.0.1`.

The VMs run privileged, which Docker in Docker needs. Units that would touch the host kernel or devices are masked. The native orchestrator only gets `SYS_ADMIN`.

```bash
dev/dev down            # stop, keep the state
dev/dev reset           # remove containers, volumes and state
dev/dev reset --hard    # also remove the images
```
