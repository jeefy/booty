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

## Enrolling devices

Booty's flightctl identity is in the `flightctl-operator` and
`flightctl-installer` groups, so it can approve enrollment requests and
sign enrollment certificates (CSR signer `flightctl.io/enrollment`).

1. Create a bundle: web **Fleet → Enroll a device**, or
   `bootyctl fleet bundle --ttl 7d -l site=home [--format config|ignition|shell|install|qr]`.
   The bundle is `/etc/flightctl/config.yaml` with an enrollment certificate
   valid for the TTL (default 7d, 1h–365d). The `install` form and the QR
   code are a single-use `curl -fsSL <booty>/fleet/bundle/<id> | sudo sh`
   valid 15 minutes (ids are in memory; a Booty restart drops them).
2. The agent starts, sends an enrollment request, and it appears in the
   queue (live over `/api/fleet/stream`).
3. Approve with labels and an optional fleet:
   `bootyctl fleet enrollments approve <name> --fleet bluefin --ring canary --gpu nvidia`.
   `--fleet` adds the fleet's selector labels and `fleet=<name>`; a label
   that conflicts with the selector is refused. Deny with
   `bootyctl fleet enrollments deny <name>`.

### Agent on Bluefin / bootc hosts

The agent ships as the `flightctl-agent` RPM from rpm.flightctl.io. On
bootc images (Bluefin, Fedora bootc) add it at image build time:

```Dockerfile
RUN dnf -y copr enable @redhat-et/flightctl && \
    dnf -y install flightctl-agent && \
    systemctl enable flightctl-agent.service
```

then drop the bundle's config.yaml into `/etc/flightctl/` (Ignition, the
install command, or by hand, mode 0600) and restart `flightctl-agent`.
On package-mode Fedora the install script runs `dnf install` itself.
Booty does not build images.

## API

| Method | Path | Role |
| --- | --- | --- |
| GET | `/api/fleet/enrollmentrequests?state=pending\|approved\|denied` | viewer |
| GET | `/api/fleet/enrollmentrequests/<name>` | viewer |
| POST | `/api/fleet/enrollmentrequests/<name>/approve` `{labels, fleet, replaceLabels}` | operator |
| POST | `/api/fleet/enrollmentrequests/<name>/deny` | operator |
| POST | `/api/fleet/enrollment-bundles` `{ttl, labels}` | operator |
| GET | `/api/fleet/devices?labelSelector=&status=&updated=&fleet=` | viewer |
| GET | `/api/fleet/devices/<name>` | viewer |
| PUT | `/api/fleet/devices/<name>/labels` `{labels}` | operator |
| GET | `/api/fleet/fleets` | viewer |
| GET | `/api/fleet/events?device=&fleet=&reason=&since=&limit=` | viewer |
| GET | `/api/fleet/stream` (SSE: enrollments, devices, error, ready; 5 s) | viewer |
| GET | `/fleet/bundle/<id>` (public, single use) | — |

Deciding a request that is no longer pending returns 409. Mutations are
written to the audit log with the logged-in user.
