<div align="center">

<img src="internal/web/static/favicon.svg" alt="" width="128">

# noroshi

**Health checks, a public status page, and incident updates from one Go binary**

Runs as one container with docker compose, or on Kubernetes with its Helm chart.<br>
The UI is in English with a full Korean translation.

[![build](https://github.com/dor1a/noroshi/actions/workflows/build.yml/badge.svg)](https://github.com/dor1a/noroshi/actions/workflows/build.yml)
[![Go](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white)](go.mod)
[![image](https://img.shields.io/badge/image-ghcr.io%2Fdor1a%2Fnoroshi-2496ED?logo=docker&logoColor=white)](https://github.com/dor1a/noroshi/pkgs/container/noroshi)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue)](LICENSE)

</div>

> [!NOTE]
> Phases 1, 2 and 4 of [the plan](docs/PLAN.md) are done: checks, the status page, incidents, and the Helm chart. The config format may still change before 1.0. See [docs/architecture.md](docs/architecture.md) for how the pieces fit.

## What it does

- Runs `http`, `tcp`, `tls`, `domain_expiry` (RDAP), and `docker` checks defined in a YAML file.
- Debounces results: by default a check goes down after 3 failures in a row and comes back after 2 successes in a row.
- Rolls check states up into a component status and shows 90 days of daily uptime bars. A day's tooltip says how long each outage or maintenance status lasted and when, and links the incidents that set a status that day.
- Exports Prometheus metrics. noroshi sends no check alerts itself; Prometheus and Alertmanager do (see [Alerting](#alerting)).
- Puts the admin pages behind any OIDC provider. Admin rights come from a group in the ID token.
- Lets admins write incidents with a timeline (investigating, identified, monitoring, resolved). A status set on a component in an open incident replaces what its checks say and counts toward uptime. An incident can also be recorded after the fact with its start and resolve times, and its statuses then apply to that period only. Its title, times, and components can be corrected later. One incident can name components on several pages; each page lists it with its own components only, and the title and text are the same on all of them. Each update can be announced to Discord or Microsoft Teams. An update's text can be corrected later; the page marks it as edited and the correction is not announced. Any update but the latest can be deleted. Scripts can do all of this through a token-protected API.
- Schedules maintenance ahead of time. Its components show as under maintenance during the window and are left out of uptime, the window starts and ends on its own, and the page lists what is coming.
- Lets several replicas share one database. A Postgres advisory lock picks the one instance that runs checks, and another takes over within about 10 seconds if it stops.

## Quick look

```sh
docker build -t noroshi:dev .
docker run --rm -i noroshi:dev validate /dev/stdin < deploy/config.example.yaml
```

To run it, you need Postgres and a config file. [deploy/compose/compose.yaml](deploy/compose/compose.yaml) shows a full setup with secrets read from files. On Kubernetes, use the [Helm chart](#kubernetes).

For a local trial without an identity provider, set `NOROSHI_DEV_NO_AUTH=1`. The admin pages are then open to anyone who can reach the admin port, so never set it on a shared network.

## Configuration

Settings come from environment variables. For secrets, set `NAME_FILE` to a file path instead of `NAME`; the file wins when both are set.

| Variable | Default | Notes |
| -- | -- | -- |
| `NOROSHI_CONFIG` | `/etc/noroshi/config.yaml` | Pages, components, and checks |
| `NOROSHI_DATABASE_URL` | | Required. Postgres connection string |
| `NOROSHI_PUBLIC_ADDR` | `:8080` | Status pages, no authentication |
| `NOROSHI_ADMIN_ADDR` | `:8081` | Admin pages and login. Safe to publish: every page needs a session |
| `NOROSHI_OPS_ADDR` | `:8082` | `/healthz`, `/readyz`, `/metrics`. Keep it internal, metrics name every check target |
| `NOROSHI_ADMIN_URL` | | Public URL of the admin listener, used for the OIDC redirect |
| `NOROSHI_OIDC_ISSUER` | | |
| `NOROSHI_OIDC_CLIENT_ID` | | |
| `NOROSHI_OIDC_CLIENT_SECRET` | | |
| `NOROSHI_OIDC_ADMIN_GROUP` | `noroshi-admins` | Required group for admin access |
| `NOROSHI_OIDC_GROUPS_CLAIM` | `groups` | Claim that lists the user's groups |
| `NOROSHI_OIDC_SCOPES` | `openid profile email` | Add a scope here if your provider only sends groups for it |
| `NOROSHI_SESSION_KEY` | | At least 32 bytes, signs the session cookie |
| `NOROSHI_DEFAULT_LOCALE` | `en` | `en` or `ko`. Used when neither `?lang=`, a cookie, nor the browser's `Accept-Language` picks one |
| `NOROSHI_THEME` | `tokyonight` | Colour theme: `tokyonight` (Catppuccin Latte when the system is in light mode), `ink` (also follows the system), `dancheong`, or `klein`. Visitors can switch with `?theme=` |
| `NOROSHI_MODE` | `system` | `light` or `dark` starts visitors in that mode until they pick one with the toggle; `system` follows the device setting |
| `NOROSHI_DEV_NO_AUTH` | `false` | Turns off admin authentication |
| `NOROSHI_DEV_EMAIL` | | Email of the dev-mode user, to try `admin.gravatar` without a provider |
| `NOROSHI_LOG_LEVEL` | `info` | |
| `NOROSHI_RESULT_RETENTION` | `14d` | How long raw check results are kept, and so how far back the check pages reach. At least `1d` |
| `TZ` | `UTC` | Time zone for times on the admin pages. Pages use their own `timezone` |

The OIDC redirect URI to register with your provider is `<NOROSHI_ADMIN_URL>/oauth/callback`. The admin group is matched with or without a leading `/`, so Keycloak's full group paths work.

Signing out sends the browser to the provider's `end_session_endpoint` when discovery lists one, so the provider session ends too and the next visit asks for a login again. Register `<NOROSHI_ADMIN_URL>/signed-out` as a post-logout redirect URI to come back to noroshi afterwards. Whether the provider ends its own session depends on its logout settings: in authentik, give the provider an invalidation flow with a User Logout stage, such as `default-invalidation-flow`.

The sign-out link in the admin masthead carries a token tied to the session, so a link to `/logout` from another page does not sign an admin out.

Outbound HTTPS checks use the system CA bundle. To trust a private CA, mount a bundle and set `SSL_CERT_FILE`.

### Config file

See [deploy/config.example.yaml](deploy/config.example.yaml). Every `key` is a stable ID that links the YAML to stored history, so renaming a component keeps its uptime as long as the key stays the same. Removing an item from the file archives it instead of deleting its history. noroshi reads the file at startup; restart it to apply changes.

| Check type | Fields |
| -- | -- |
| `http` | `url`, `method`, `expect_status` (codes or ranges such as `200-299`), `keyword`, `follow_redirects`, `slow_after`, `headers`, `insecure_skip_verify` |
| `tcp` | `address` (`host:port`) |
| `tls` | `address`, `server_name`, `insecure_skip_verify` |
| `domain_expiry` | `domain` |
| `docker` | `container` (name or ID), `docker_host` (`unix:///path` or `tcp://host:port`, default from `defaults.docker_host`, then `unix:///var/run/docker.sock`) |

All types accept `interval`, `timeout`, `fail_threshold`, `recover_threshold`, and `warn_before`. Durations take Go syntax plus days, for example `90s`, `12h`, or `30d`. `domain_expiry` checks default to a 12 hour interval.

On the admin pages, a check that answers slower than `slow_after` shows as degraded and its latency turns amber. Without `slow_after`, latency turns amber past half the timeout. It turns red from 80% of the timeout.

The admin check list is split by status page, each marked public or private, and lists each component's checks under it by type and key. A check's own page shows its runs of failed results, with how long each run lasted and whether it was long enough to mark the check down, a latency chart with columns where it failed, and its results, newest first. All of it covers a period picked from presets or typed in, within the time raw results are kept. The results can be cut down to failures.

The check list starts with the component outages of the last 24 hours, each with the failure that set it off. An outage that an incident already names on its component is left out, and the list says how many. From there, or from a run on a check's page, an outage opens the new incident form already filled in with the component, its status, and its times.

An expiring certificate or domain only shows up in metrics until it actually expires. A failed RDAP lookup leaves the check's state unchanged.

A `docker` check asks the Docker Engine API about one container: running is up, and when the container has a health check it must also be healthy (`starting` decides nothing). Point it at a read-only socket proxy that allows only `CONTAINERS`, not at the raw socket.

### Pages, logos, and alerts

Everything that shapes a page, and the admin pages, lives in the config file:

```yaml
admin:
  title: Example
  logo: https://cdn.example.com/logo.png
  gravatar: true
pages:
  - key: default
    title: Internal page
    logo: https://cdn.example.com/logo.png   # fetched once at startup; also the favicon
    visibility: private     # only on the admin listener, after sign-in
  - key: public
    title: Example
    logo: logo.png          # a file works too, relative to the config file
    description: What is up and what is down   # shown under the title in link previews
    og_image: https://cdn.example.com/card.png  # the picture in link previews
    alert: false            # already covered by container alerts elsewhere
    groups:
      - key: game
        name: Game
        components:
          - key: game-server
            name: Game server
            alert: true     # inner levels win, so this one pages again
            checks:
              - key: container
                type: docker
                container: game-server
```

| Field | Where | Effect |
| -- | -- | -- |
| `logo` | page, `admin` | An http(s) URL, fetched once at startup, or a file path relative to the config file. svg, png, jpg, webp, gif, or ico, up to 1 MiB. Shown next to the title and used as the favicon. If it cannot be loaded, noroshi logs a warning and shows its own mark |
| `wordmark` | page, `admin` | A wide logo drawn in the title's place, at about the title's height. Loaded like `logo`. With a wordmark, `logo` is only the favicon. If the wordmark cannot be loaded, the logo and title text show instead. In the admin masthead it replaces both the logo and the title |
| `wordmark_dark` | page, `admin` | The wordmark's version for the dark mode, such as a white one. Needs `wordmark` |
| `description` | page | One line that link previews in chat apps and search engines show under the title. Text or one per locale, like `title` |
| `og_image` | page | The http(s) URL of the picture link previews show, best at 1200x630. Previews fetch it themselves, so it is not loaded at startup |
| `show_title` | page | `false` hides the title text in the masthead, for a wordmark that already says it. The browser tab and the image's alt text keep the title. On by default |
| `title` | `admin` | Name in the admin masthead and browser tabs. Defaults to `noroshi` |
| `gravatar` | `admin` | `true` shows each admin's Gravatar, found by a SHA-256 hash of the email in the ID token. Browsers then load those images from gravatar.com. Off by default |
| `powered_by` | `footer` | `false` hides "Powered by noroshi" and the source link at the bottom of every page. On by default |
| `visibility` | page | `public` (default) or `private`. A private page returns 404 on the public listener and is listed at `/pages` on the admin listener |
| `alert` | page, group, component, check | `false` keeps the check on the page but sets `alert="false"` on its metrics, so the example rules do not page for it. Inner levels override outer ones |

### Incident announcements

Channels are declared once under `notifiers` and picked per page with `notify`. The webhook URL is a credential, so the file only names the variable that holds it; `NAME_FILE` works as for other secrets. noroshi refuses to start when a named variable is missing.

```yaml
notifiers:
  - key: teams
    type: teams            # or discord
    url_env: NOROSHI_WEBHOOK_TEAMS
    locale: ko             # labels in the message; defaults to NOROSHI_DEFAULT_LOCALE
pages:
  - key: home
    notify:
      - teams
```

| Type | Webhook | Notes |
| -- | -- | -- |
| `discord` | Channel settings, Integrations, Webhooks | Sent as an embed with `@` mentions turned off |
| `teams` | Channel, Workflows, "Send webhook alerts to a channel" | Sent as an Adaptive Card. A workflow belongs to the person who made it, so add a co-owner |

Delivery is retried on network errors, 429, and 5xx, three tries in all, and each result shows on the incident's admin page. Requests follow `HTTPS_PROXY`. Set `NOROSHI_BASE_URL` so messages link to the incident; link previews of public pages take their address from it too.

An incident that names components on several pages goes to the channels of each of those pages, once per channel. Each message has the title, link, and components of the page the channel belongs to, so a public page's channel never lists a private page's components.

Announcements are optional. Without `notifiers`, incidents only show on the pages.

### Incident API

Scripts write incidents on the admin listener with a bearer token, under the same rules as the admin pages. Tokens are listed by name and read from the environment like webhook URLs. noroshi refuses to start when a named variable is missing or shorter than 32 characters.

```yaml
api_tokens:
  - key: ops
    token_env: NOROSHI_API_TOKEN_OPS
```

```sh
curl -X POST https://status-admin.example.com/api/v1/admin/incidents \
  -H "Authorization: Bearer $NOROSHI_API_TOKEN_OPS" \
  -H "Content-Type: application/json" \
  -d '{"page":"home","title":"Database maintenance","stage":"identified","body":"Patching the database.","components":{"db":"under_maintenance"},"notify":true}'
```

| Request | Body and behaviour |
| -- | -- |
| `POST /api/v1/admin/incidents` | `page`, `title`, `stage` (default `investigating`, or `resolved` when `resolved_at` is given), `body`, `components`, `notify`, `started_at`, `resolved_at`, `kind`. The two RFC 3339 times record an incident after the fact: neither may be in the future, `resolved_at` needs the resolved stage, and the component statuses apply from `started_at` to `resolved_at`. A resolved incident without `started_at` links its components to the day without changing uptime. `"kind": "maintenance"` schedules one from `started_at` to `resolved_at`, which may lie ahead; its components go under maintenance for that window and `stage` is ignored |
| `PATCH /api/v1/admin/incidents/{id}` | `title`, `started_at`, `resolved_at`, `components`. Fields left out stay. Moving the start moves the statuses that began with it. On a resolved incident or a maintenance, a new period or `components` stores the statuses again for the whole period, and `{}` removes them. An open incident's resolve time and components change with an update (422). Nothing is announced |
| `POST /api/v1/admin/incidents/{id}/updates` | `stage`, `body`, `components`, `notify`. Leaving out `stage` or `components` keeps the current ones. On a resolved incident the update is a note |
| `PATCH /api/v1/admin/incidents/{id}/updates/{uid}` | `body`. The page marks the update as edited, and it is not announced again |
| `DELETE /api/v1/admin/incidents/{id}/updates/{uid}` | Any update but the newest, which carries the stage (409) |
| `DELETE /api/v1/admin/incidents/{id}` | The incident and its timeline |
| `GET /api/v1/admin/incidents`, `GET …/{id}` | Open incidents and those resolved in the last 30 days (`?page=` filters, and also finds incidents from other pages that name one of its components), or one incident. `kind` tells an incident from a maintenance, whose `resolved_at` is its planned end |
| `GET /api/v1/admin/pages` | Every page, private ones included, with its groups, component keys, and the status each shows now |

Components are named by their key in the config. A bare key names one on the incident's page, and `page/key` names one on any page, for an incident that spans pages. Responses give each component's `page`. Updates written with a token show `api:<key>` as the author. Errors come back as JSON `{"error": "..."}`.

## Alerting

Check alerts and incident announcements take different paths. noroshi only reports check states; Prometheus decides what is an alert and Alertmanager decides where it goes.

```mermaid
flowchart LR
  cfg["config.yaml<br/>alert: true / false"] --> noroshi
  noroshi -- "/metrics" --> prom["Prometheus<br/>alert rules"]
  prom --> am["Alertmanager<br/>routes"]
  am --> ops["operators' channel"]
  am --> other["a channel for one page<br/>or component"]
  admin["incident written<br/>on the admin pages"] --> noroshi
  noroshi -- "notifiers" --> chat["Discord / Teams"]
```

| Step | Decides | Where |
| -- | -- | -- |
| `alert` in the config | Whether a check may page anyone, not where to | Page, group, component, or check; inner levels win |
| Prometheus rule | Turns a down check into an alert, skipping `alert="false"` | [deploy/prometheus/rules.yaml](deploy/prometheus/rules.yaml) |
| Alertmanager route | Which channel gets it, usually by `page` or `component` | Your Alertmanager config |

The example rules give `NoroshiCheckDown` these annotations: `name` (the component's display name), `target` (what the check probes), `reason` (the latest failure, such as `502 Bad Gateway` or `timeout`), and `page_title` and `page_url` (the page's title and address). They come from the `_info` series through `query`, so the alert still fires, with empty fields, when those series are missing. A reason that changes during an outage does not fire the alert again.

[deploy/alertmanager/](deploy/alertmanager/) has example routes and one template file for Discord and Microsoft Teams. It sends one message per check, because Discord colours a whole message red while anything in it is down. It marks checks 🔴 down and ✅ up, shows when a check went down, says how long it was down once it recovers, and links the page by its title. A recovered `http` check reads `200 OK` and any other check `OK`. That text is fixed: Prometheus sends a resolved alert with the annotations it had while firing, so the response the check recovered with never reaches the template. A single check is named once, in the title. Discord shows the times in each reader's time zone; Teams uses the zone set at the top of the template, next to the status page and admin addresses. The example also routes one component to a channel its players read, with `noroshi.public.message`: names, times and the page link, but no check names, targets, failure reasons or admin link.

## Kubernetes

The Helm chart lives in [charts/noroshi](charts/noroshi) and is published to GHCR as an OCI chart.

```sh
kubectl create secret generic noroshi \
  --from-literal=database-url='postgres://noroshi:...@postgres:5432/noroshi' \
  --from-literal=oidc-client-secret='...' \
  --from-literal=session-key="$(openssl rand -hex 32)"
helm install noroshi oci://ghcr.io/dor1a/charts/noroshi --set secret.name=noroshi -f values.yaml
```

The [chart README](charts/noroshi/README.md) covers the values. The chart has its own version: a `chart-X.Y.Z` tag publishes chart X.Y.Z, and its `appVersion` is the image it installs unless you set one.

## Endpoints

| Listener | Path | Purpose |
| -- | -- | -- |
| public | `/` | The page, or a list when there are several |
| public | `/p/{key}` | One status page |
| public | `/p/{key}/incidents/{id}` | One incident and its timeline |
| public | `/api/v1/pages/{key}` | JSON summary with open incidents and scheduled maintenance |
| admin | `/admin` | Outages of the last day and check states by page |
| admin | `/admin/incidents` | Write and update incidents |
| admin | `/api/v1/admin/incidents` | Incident API for scripts, with a bearer token |
| admin | `/pages`, `/p/{key}` | Every page, private ones included |
| ops | `/healthz` | Process is up (also on public and admin) |
| ops | `/readyz` | Database is reachable |
| ops | `/metrics` | Prometheus metrics |

## Metrics

| Name | Labels |
| -- | -- |
| `noroshi_page_info` | page, title, url |
| `noroshi_check_up` | page, component, check, type, alert |
| `noroshi_check_info` | page, component, check, name, target |
| `noroshi_check_failure_info` | page, component, check, reason |
| `noroshi_check_duration_seconds` | page, component, check |
| `noroshi_check_last_run_timestamp_seconds` | page, component, check |
| `noroshi_check_interval_seconds` | page, component, check |
| `noroshi_cert_expiry_timestamp_seconds` | page, component, check, alert |
| `noroshi_domain_expiry_timestamp_seconds` | page, component, check, alert |
| `noroshi_component_status` | page, component, status |
| `noroshi_prober_leader` | |

Only the leader reports check and component series. With several replicas, aggregate across instances in your alert rules.

The `_info` series are always 1. Names and titles follow `NOROSHI_DEFAULT_LOCALE`. A failure reason stays until the check is up again, so it is still there while a down check recovers. `noroshi_page_info` comes from the config, so every instance reports it; its `url` is `NOROSHI_BASE_URL/p/<key>`, or `NOROSHI_ADMIN_URL/p/<key>` for a private page.

## Development

Go runs in a container, so the host needs only Docker.

```sh
make test         # go test ./...
make vet
make validate     # check deploy/config.example.yaml
make image        # local architecture
make image-amd64  # for x86_64 hosts
make rules-check  # promtool check and unit tests for deploy/prometheus/rules.yaml
make chart-check  # helm lint and kubeconform for charts/noroshi
```

Two local stacks run the demo config in [deploy/config.demo.yaml](deploy/config.demo.yaml):

| Command | What runs | URLs |
| -- | -- | -- |
| `make dev` | Postgres and noroshi, admin sign-in off | public `localhost:18080`, admin `localhost:18081`, ops `localhost:18082` |
| `make e2e` | Postgres, authentik, noroshi with OIDC, Prometheus with the alert rules | public `localhost:28080`, admin `localhost:28081`, ops `localhost:28082`, authentik `localhost:9000`, Prometheus `localhost:29090` |

Both stacks also run a webhook sink that lists received announcements as JSON at `localhost:18090` (dev) or `localhost:28090` (e2e). To try a real channel, start the stack with `NOROSHI_DEV_DISCORD_URL` / `NOROSHI_DEV_TEAMS_URL` (or the `NOROSHI_E2E_` ones) set to a webhook URL. A sink path ending in `/fail` answers 400.

In the e2e stack, sign in as `e2e-admin` (member of `noroshi-admins`) or `e2e-viewer` (not a member, gets 403). Both use the password `e2e-password`. authentik takes about a minute to start. `make dev-down` and `make e2e-down` remove the containers and their data.

Work happens on `dev`, the default branch. `main` holds the latest release, and release tags are cut from it.

CI runs the tests on `main` and `dev` and builds images only for version tags. `vX.Y.Z` publishes `X.Y.Z`, `X.Y`, and `latest`; a pre-release such as `vX.Y.Z-rc.1` publishes only its own tag, which is handy for trying a build on a real host before releasing it. A `chart-X.Y.Z` tag publishes the chart, and only when it matches `version` in Chart.yaml.

Layout: `internal/judge` (state rules), `internal/uptime` (daily buckets), `internal/probe` (check runners), `internal/prober` (leader loop), `internal/store` (Postgres), `internal/web` (pages), `internal/auth` (OIDC).

## License

MIT. See [LICENSE](LICENSE).
