# <img src="web/public/icons/icon-192.png" alt="Shturval Alert Wall — blue pixel fox with a warning indicator" width="96" height="96"> Shturval Alert Wall

Live multi-cluster **firing** alert dashboard for Shturval (VictoriaMetrics / Alertmanager). One Go binary embeds the React wall UI; no database.

## Architecture

- Discovers `VMAlertmanager` CRs (plus optional static URLs) and polls `GET /api/v2/alerts?active=true&silenced=true&inhibited=false` per cluster. Silenced firing alerts stay on the cluster board and stay out of tile counts, the fox, push, and the add-on badge.
- Fallback mode `SOURCE_MODE=vmselect` queries `ALERTS{alertstate="firing"}` on VMSelect.
- Browser uses SSE (`/api/stream`) for snapshots and diff events.

Image: `ghcr.io/vutratenko/shturval-alert-wall`.

## GitOps (Argo CD)

- Overlay: `charts/shturval-alert-wall/values-cluster.yaml` (CI bumps `image.tag` on push to `main`).
- Application manifest: [deploy/application.yaml](deploy/application.yaml) (project `default`, namespace `shturval-alert-wall`).
- Private repo: deploy key + Secret `deploy/argocd-repo-secret.example.yaml` in `shturval-cd`.
- The image is a public GHCR package, so the namespace does not need a registry pull secret.

## Local development

Requires Go 1.24+, Node 22+.

```sh
make test
SOURCE_MODE=fake SILENCE_ENABLED=true FAKE_ALERTS_PATH=config/samples/fake-alerts.json make run
```

Open [http://localhost:8080/wall](http://localhost:8080/wall).

### API

| Method | Path | Description |
|--------|------|-------------|
| GET | `/api/healthz` | Liveness (`status`, `service: shturval-alert-wall`) |
| GET | `/api/snapshot` | Current aggregated state |
| GET | `/api/stream` | SSE (snapshot + events) |
| POST | `/api/silences` | Silence one alert (`source`, `fingerprint`, `duration` `1h`/`4h`/`24h`, `comment`). Matchers come from that alert's labels |
| DELETE | `/api/silences/{id}?source=` | Expire a silence that is attached to a visible alert |
| GET | `/metrics` | Prometheus metrics |

### Environment

| Variable | Default | Description |
|----------|---------|-------------|
| `SOURCE_MODE` | `alertmanager` | `alertmanager`, `vmselect`, or `fake` |
| `VMSELECT_URL` | | Required for `vmselect` mode. In `alertmanager` mode the episode card uses it for a short metric range. Empty hides that block |
| `RUNBOOK_BASE_URL` | | When an alert has no `runbook_url`, the card links to this base plus the alert name. Empty leaves the link off |
| `STATIC_SOURCES` | | `cluster1=http://...;cluster2=http://...` |
| `POLL_INTERVAL` | `1s` | Poll period |
| `GROUP_WINDOW` | `15m` | Cascade window. Alerts that share a node, pod, or workload and start within this window count as one episode. `0s` counts every alert |
| `FAKE_ALERTS_PATH` | | JSON file for `fake` mode |
| `PUSH_STORE_PATH` | | Directory for VAPID keys and device subscriptions. Empty keeps them in memory |
| `PUSH_SUBJECT` | `mailto:alerts@sion2k.ru` | Contact URI sent in the VAPID token |
| `AUTH_ENABLED` | `false` | Shturval OIDC. The process exits without a Kubernetes client and `AUTH_REDIRECT_URL` |
| `SILENCE_ENABLED` | `false` | Allow silence without OIDC. With OIDC on, silence is already available. `vmselect` never silences |

## Helm

Shturval install uses the cluster overlay: OIDC, `VMAlertmanager` discovery, and the gateway route.

```sh
helm upgrade --install alert-wall charts/shturval-alert-wall \
  --namespace shturval-alert-wall --create-namespace \
  -f charts/shturval-alert-wall/values.yaml \
  -f charts/shturval-alert-wall/values-cluster.yaml
kubectl port-forward -n shturval-alert-wall svc/shturval-alert-wall 8080:8080
```

`--set auth.enabled=false` leaves discovery and RBAC unchanged and skips `AuthOidcClient`. The wall and API are then open; alert sources stay the same.

```sh
helm upgrade --install alert-wall charts/shturval-alert-wall \
  --namespace shturval-alert-wall --create-namespace \
  -f charts/shturval-alert-wall/values.yaml \
  -f charts/shturval-alert-wall/values-cluster.yaml \
  --set auth.enabled=false
```

## Shturval authorization

Enable `authorization.shturval.enabled` together with `auth.enabled` on a
single replica. Set `authorization.shturval.permissionsNamespace` to the
Shturval backend namespace and list the trusted management namespaces
containing cluster and namespace role assignments under
`authorization.shturval.scopeNamespaces` (normally the Shturval cluster IDs).
The chart installs namespace-scoped, read-only bindings for these objects.

A Shturval role grants visibility to alerts in its scope when one associated
Permission grants unrestricted `list` on core `pods` in
`spec.granted_cluster_rules`. Wildcard rules are supported. Namespace roles
cover only the namespaces listed in their scope in the assigned cluster. Existing `alert-wall-*-get`
assignments no longer grant visibility.

To allow managing silences, install [the optional silence Permission
definitions](deploy/alert-permissions.yaml) in the permissions namespace and
assign the matching scope variant through Shturval in addition to pod read access.

Verify that the wall's OIDC client receives the same `sub` and `claims` values
used by Shturval. Configure the monitoring pipeline to supply authoritative
`cluster` and `namespace` labels and prevent tenant-controlled alert rules or
clients from spoofing them. The cluster label must be the canonical Shturval
cluster ID. Missing cluster labels are visible only to platform readers, and
those alerts have no silence or metric context in RBAC mode.

The policy refreshes every 15 seconds. The API fails closed before initial
sync and after 60 seconds without a successful refresh. `/api/readyz` checks
policy freshness and `/api/healthz` remains a liveness check. The public
`/metrics` endpoint is disabled in this mode because it includes global
source names. Log in again after enabling RBAC or restarting the process.
Existing devices can re-register push by opening the wall after login.

Without Helm, set `SHTURVAL_RBAC_ENABLED=true`,
`SHTURVAL_PERMISSIONS_NAMESPACE=shturval-backend` and
`SHTURVAL_SCOPE_NAMESPACES=cluster-a,cluster-b`. The base and cluster
overlay values allow the policy to be configured independently of OIDC.

For standalone operation without a Kubernetes API, use
`AUTH_ENABLED=false SHTURVAL_RBAC_ENABLED=false DISCOVERY_ENABLED=false`
with `STATIC_SOURCES`, or choose fake mode for local development. The wall
and data endpoints are open in this configuration, so restrict network
access or place an authenticating reverse proxy in front of them as needed.

## Smoke test

```sh
MODE=local ./scripts/smoke-test.sh
```

## UI

Design tokens from Shturval ML webinar deck (Montserrat, `#1cf2de`, glass cards). Fox mascot states: calm / worried / panic driven by aggregate alert counts.

## PWA and Web Push

The wall is an installable PWA. Open [https://alerts.sion2k-cluster.sion2k.ru/wall](https://alerts.sion2k-cluster.sion2k.ru/wall) over HTTPS (`localhost` is enough for a local check). The installed app caches the UI shell only. Alert data still comes from the live SSE stream, and an offline reload shows an empty wall with the offline badge.

The header toggle enables Web Push for this browser only. Turning it on asks for notification permission and registers this device. Turning it off unsubscribes this device and leaves every other device as it was. A tap on a notification opens `/wall`. On iPhone, push works after the PWA is added to the Home Screen (iOS 16.4+).

`npm run build` emits the manifest and service worker. CI checks those files, and the image build runs the same command, so a push to `main` ships them inside the image. Argo CD rolls that image out as before. Subscriptions and the VAPID key pair live on a ReadWriteOnce PVC (`push.persistence` in the cluster values, mounted at `/data`) so a new image tag does not drop devices. Keep `replicas: 1` while that volume is in use.

## Browser add-on

`addon/` is one Manifest V3 extension for Chrome and Firefox. It polls each wall you add and shows a toolbar badge plus local notifications. Sign-in stays on that wall: the add-on sends the existing `alertwall_session` cookie and does not start its own OIDC client. With authentication disabled there is no session cookie, and the add-on reads the open `/api/snapshot`. Web Push is unchanged. The server image does not include the add-on.

```sh
cd addon && npm ci && npm test && npm run build
```

CI attaches `shturval-alert-wall.crx` and a Mozilla-signed `shturval-alert-wall.xpi` to the [addon release](https://github.com/vutratenko/shturval-alert-wall/releases/tag/addon). The XPI is signed for self-distribution and is not listed on addons.mozilla.org. The Chrome Web Store is separate.

- [shturval-alert-wall.crx](https://github.com/vutratenko/shturval-alert-wall/releases/download/addon/shturval-alert-wall.crx)
- [shturval-alert-wall.xpi](https://github.com/vutratenko/shturval-alert-wall/releases/download/addon/shturval-alert-wall.xpi)

Drag the CRX onto `browser://tune` in Yandex Browser, or onto `chrome://extensions` in Chrome. Open the XPI in Firefox 142 or newer. For development, load `addon/dist` as an unpacked extension.

In the add-on options, paste the wall origin (`https://alerts.example.com` or a `/wall` URL). The browser asks for that origin only. `http://` is accepted for `localhost` and `127.0.0.1`, including a non-default port. The options page checks `GET /api/healthz` and keeps the address only when `service` is `shturval-alert-wall`.

The background alarm is 20 seconds. Chrome may delay packed-extension alarms to one minute. A click on a notification opens `/wall` for that installation.
