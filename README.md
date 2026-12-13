# ContainerNetwork AutoFix (CNAF)

![GitHub Release](https://img.shields.io/github/v/release/ProphetSe7en/containernetwork-autofix?label=latest) ![GitHub last commit](https://img.shields.io/github/last-commit/ProphetSe7en/containernetwork-autofix/main?label=last%20commit)

Recreates containers that use another container's network, like a VPN, when that container restarts or updates.

Containers that run with `--net=container:<name>` share the network of that container, the master. When the master restarts or is updated, the containers that depend on it lose their network until they are recreated. CNAF watches the master and recreates them for you, from the same Unraid template you created them with.

```
vpn-gateway started
Waiting up to 300 seconds for vpn-gateway to report healthy...
✓ vpn-gateway is healthy (after 15 seconds)
Found broken containers: qBittorrent Prowlarr
Processing qBittorrent...
  verify: qBittorrent is running and attached to the current vpn-gateway
✓ qBittorrent recreated successfully!
Processing Prowlarr...
⊘ Prowlarr is already running on the current vpn-gateway, left as is
All dependent containers processed.
```

## Features

- **Finds the dependents itself.** Every container that uses the master's network is picked up. There is no list to keep up to date.
- **Waits for the master to be ready.** If the master has a healthcheck, CNAF waits until it reports healthy. Without one, it waits a fixed number of seconds.
- **One pass per update.** An update that starts the master several times in a row is handled once.
- **Leaves working containers alone.** A dependent that already runs in the master's current network, for example because Unraid recreated it itself, is skipped.
- **Never loses a container.** The old container is kept until the new one exists, and put back if the recreate fails.
- **Keeps running and stopped as they were.** A stopped dependent stays stopped, unless you ask CNAF to start it.
- **Several masters.** One CNAF can watch more than one master, for example two VPN containers. Give the names comma-separated.
- **Repairs at startup.** Dependents that lost their network while CNAF was not running are fixed when it starts.
- **Docker compose dependents.** Optional: containers created by docker compose are recreated with docker compose.
- **Keeps your template intact.** Healthchecks, Unraid WebUI labels and passed-through devices (GPU, USB, DVB) carry over to the new container.
- **Passwords stay out of the log.** The values of a dependent's environment variables are masked in the log, so passwords and API keys never end up there.

## Quick start

### Unraid

1. Go to **Apps** and search for **ContainerNetwork AutoFix**.
2. Pick your master container in **Master Container Name**, or type its name.
3. Click **Apply**.

That's it. CNAF now recreates the master's dependents every time the master restarts.

### docker run

```bash
docker run -d \
  --name=ContainerNetwork-AutoFix \
  --restart=unless-stopped \
  -e MASTER_CONTAINER=GluetunVPN \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v /boot/config/plugins/dockerMan/templates-user:/templates:ro \
  -v /mnt/user/appdata/containernetwork-autofix:/var/log \
  ghcr.io/prophetse7en/containernetwork-autofix:latest
```

### Docker Compose

```yaml
services:
  cnaf:
    image: ghcr.io/prophetse7en/containernetwork-autofix:latest
    container_name: ContainerNetwork-AutoFix
    restart: unless-stopped
    environment:
      - MASTER_CONTAINER=GluetunVPN
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - /boot/config/plugins/dockerMan/templates-user:/templates:ro
      - /mnt/user/appdata/containernetwork-autofix:/var/log
```

### Switching from upstream

Already running `buxxdev/containernetwork-autofix`? Change **Repository** in your Unraid template to `ghcr.io/prophetse7en/containernetwork-autofix:latest` and click **Apply**. All variables and paths stay the same.

Also switch to **Advanced View** and point the links at this fork, or Unraid and update tools such as ShipLog keep showing the original project and its release notes:

- **Project Page:** `https://github.com/prophetse7en/containernetwork-autofix`
- **Support Thread:** `https://github.com/prophetse7en/containernetwork-autofix/issues`
- **Registry URL:** `https://github.com/prophetse7en/containernetwork-autofix/pkgs/container/containernetwork-autofix`

Installing CNAF fresh from **Apps** sets all of these for you.

## Configuration

### Environment variables

| Variable | Default | Description |
|----------|---------|-------------|
| `MASTER_CONTAINER` | `GluetunVPN` | Name of the master container. Case-sensitive. For several masters, separate the names with commas, for example `GluetunVPN,GluetunVPN-slskd`. |
| `MASTER_HEALTH_TIMEOUT` | `300` | When the master has a healthcheck, CNAF waits until it reports healthy, for at most this many seconds. If it is still not healthy by then, CNAF goes ahead anyway. |
| `RESTART_WAIT_TIME` | `15` | Seconds to wait after the master starts. Only used when the master has no healthcheck. |
| `RESTART_STOPPED_DEPENDENTS` | `false` | Set to `true` to also start dependents that were stopped when the master restarted. Only happens when the master restarts; CNAF never restarts a container that stops on its own. |
| `FIX_STALE_ON_START` | `true` | When CNAF starts, repair dependents that lost their network while it was not running. Set to `false` to only list them in the log. |
| `RECREATE_COMPOSE_DEPENDENTS` | `false` | Set to `true` to recreate docker compose dependents with docker compose. See [Docker compose dependents](#docker-compose-dependents). |
| `SKIP_COMPOSE_DEPENDENTS` | `true` | With `RECREATE_COMPOSE_DEPENDENTS=false`, leave docker compose dependents alone and log which project to bring up. Set to `false` only if your Unraid templates for those containers are accurate. |
| `MAX_RETRIES` | `10` | How many times CNAF looks for the masters at startup. After that it goes on with the ones it found, and stops only if it found none. |
| `RETRY_DELAY` | `10` | Seconds between those attempts. |
| `MAX_LOG_LINES` | `1000` | Lines kept in the log file. Older lines are removed. |

### Volumes

| Host path | Container path | Required | Description |
|-----------|---------------|----------|-------------|
| `/var/run/docker.sock` | `/var/run/docker.sock` | Yes | Lets CNAF see and recreate containers. |
| `/boot/config/plugins/dockerMan/templates-user` | `/templates` (read-only) | Yes, on Unraid | The Unraid templates the dependents are recreated from. |
| `/mnt/user/appdata/containernetwork-autofix` | `/var/log` | No | Keeps the log file across restarts. |

The container has a healthcheck that checks that CNAF can reach Docker and is watching for events.

## How it works

1. At startup CNAF finds the master and its dependents, and repairs any that lost their network while it was not running.
2. It then watches Docker for the master starting.
3. When the master starts, CNAF waits until it is healthy (or `RESTART_WAIT_TIME` without a healthcheck). Further starts during the wait are handled in the same pass.
4. For each dependent that is not already in the master's current network, CNAF:
   - stops it and renames it to `<name>-cnaf-old`;
   - creates the new container from its Unraid template;
   - checks that the new container is running and attached to the master;
   - removes the old one, or puts it back if the recreate failed.
5. A dependent that was stopped before is stopped again afterwards. One that could not start because the master was off is started.

A container without an Unraid template is left alone, and the log says it needs to be recreated by hand.

## Docker compose dependents

If the master and its dependents are in the same compose project, compose can do the job on its own: `network_mode: service:<master>` with `depends_on`, and `docker compose up -d`. CNAF covers mixed setups, where the master is an Unraid container and the dependents are compose services.

Set `RECREATE_COMPOSE_DEPENDENTS=true` and mount the compose project folders read-only at the **same path** as on the host. CNAF reads the paths from the container's compose labels, so they must exist inside CNAF too. With the Compose Manager plugin on Unraid:

```
-v /boot/config/plugins/compose.manager/projects:/boot/config/plugins/compose.manager/projects:ro
```

Some plugins add generated override files (Compose Manager writes one under `/var/tmp/compose-icon-normalize`). Mount those too, or CNAF logs that the file was skipped and recreates the service without it.

For a compose dependent, CNAF runs `docker compose up -d --no-deps --force-recreate <service>` for its project and checks that the new container runs in the master's network. The container is not stopped or removed first, and it is never recreated from an Unraid template.

## Troubleshooting

**"Master container not found"**
- `MASTER_CONTAINER` must match the container name exactly, including upper and lower case.
- Check that the master runs: `docker ps | grep <name>`.
- If the master starts slowly at boot, raise `MAX_RETRIES` or `RETRY_DELAY`.
- With several masters, CNAF starts with the ones it finds and handles the others when they start.

**"No template found"**
- On Unraid, check that the templates folder is mounted at `/templates`.
- Check that the template exists: `ls /boot/config/plugins/dockerMan/templates-user/my-<name>.xml`.

**Reading the log**
- Live: `docker logs -f ContainerNetwork-AutoFix`
- File, with the log volume mounted: `tail -f /mnt/user/appdata/containernetwork-autofix/containernetwork-autofix.log`

## Limitations

- Containers are recreated from Unraid templates. Outside Unraid, only docker compose dependents can be recreated; others are left alone.

## About this fork

This is a fork of [buxxdev/containernetwork-autofix](https://github.com/buxxdev/containernetwork-autofix). It reads Unraid templates with a real XML parser (`xmlstarlet`), which is why healthchecks, WebUI labels and passed-through devices survive the recreate. It uses the same variables and paths as the original, so you can switch by changing the image.

## Support

- **Bugs and feature requests:** [GitHub issues](https://github.com/prophetse7en/containernetwork-autofix/issues). See [SUPPORT.md](.github/SUPPORT.md) for what to include.
- **Security issues:** see [SECURITY.md](SECURITY.md).

## Acknowledgments

- **[@buxxdev](https://github.com/buxxdev):** created the original ContainerNetwork AutoFix.
- **[@mr-orange](https://github.com/mr-orange):** docker compose dependents.
- **[@conFrituur](https://github.com/conFrituur):** the idea behind `RESTART_STOPPED_DEPENDENTS`.

See [CREDITS.md](CREDITS.md) for the rest.

## Development

CNAF is developed with active AI assistance (Claude, Anthropic) under human direction. Design decisions, code review, testing on a real Unraid server, and releases are done by ProphetSe7en. Issues and pull requests are reviewed by a person.

## Sponsoring

CNAF is free and open source. If you like it and want to support the development of this fork, you can sponsor it on [GitHub Sponsors](https://github.com/sponsors/ProphetSe7en) or [Ko-fi](https://ko-fi.com/prophetse7en), once or monthly. Thank you either way.

## License

[MIT](LICENSE). Original copyright buxxdev, fork copyright ProphetSe7en.
