# Flight Control (fleet addon)

Booty can deploy [Flight Control](https://github.com/flightctl/flightctl)
(flightctl) for device management. Enable it with:

```sh
bootyctl platform fleet --enable [--domain fleet.home.lan] [--db-size 20Gi]
```

## What gets deployed

- `argocd-apps/flightctl.yaml`: the `oci://quay.io/flightctl/charts/flightctl`
  chart (pinned in `FleetChartVersion`, Renovate bumps it) into namespace
  `flightctl`, with values in `flightctl/values.yaml`. The UI, CLI artifacts,
  image builder and alerting components are off.
- `envoy-gateway/routes/flightctl.yaml`: TLS passthrough `TLSRoute`s for
  `api.<domain>` (port 3443) and `agent-api.<domain>` (port 7443, mTLS from
  devices), and a `fleet-tls` passthrough listener for `*.<domain>` on
  `homelab-gateway`. The default domain is `fleet.<platform domain>`.
- Certificates: the chart builds its own CA (`flightctl-ca`) with
  cert-manager.
- Database and KV passwords live in `booty-fleet-db-*` and `booty-fleet-kv`
  Secrets. Booty creates them once when the addon is enabled, because the chart's
  `lookup()` does not work under Argo CD and would otherwise rotate them on every sync.

## Authentication

flightctl uses OIDC. Group names `flightctl-admin|operator|viewer|installer`
in the `groups` claim become roles, and everything goes into the `default` organization.

- **Bundled Dex** (default when `addons.dex` is on). Booty adds a `flightctl` static
  client to Dex. The client has the `client_credentials` grant (Dex ≥ 2.46, chart 0.26.0),
  and its service tokens carry the group `flightctl-operator`. The secret is generated,
  then stored as `flightctl/booty-fleet-client` and `dex/flightctl-oidc-client`. Booty records the local CA in
  `addons.fleet.issuerCA`, so flightctl can verify Dex.
- **External issuer**. Pass `--issuer https://idp... --client-id ...
  --client-secret ...`. The client must allow `client_credentials`.

## Status

`GET /api/fleet/status` (viewer) returns the endpoints, the server version and the
device count, as seen by Booty's service identity. The home page shows the result.
