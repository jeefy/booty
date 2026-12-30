# Authentication and roles

Booty can require an OIDC login for its API and web UI. Without it
(`--auth=none`, the default when `--oidcIssuer` is unset) anyone who reaches
the port is admin, and Booty logs `!!! API AUTHENTICATION IS DISABLED` at startup.

## Enabling OIDC

```sh
booty --oidcIssuer=https://dex.home.lan --oidcClientID=booty \
  --oidcClientSecretFile=/run/secrets/oidc --oidcCLIClientID=bootyctl \
  --authPublicURL=https://booty.home.lan \
  --authAdmins=homelab-admins --authOperators=homelab-ops --authViewers='*'
```

On a host set up with `bootyctl up`, put these settings in
`/etc/booty/booty.env` as `BOOTY_<FLAGNAME>` keys
(`BOOTY_OIDCISSUER=https://dex.home.lan`); a re-run of `bootyctl up` keeps them.

* Web UI: authorization code + PKCE; redirect URI `<authPublicURL>/auth/callback`.
  The session lives in the signed `booty_session` cookie (`--authSessionTTL`, 12h).
  Mutations must carry `X-CSRF-Token` matching the `booty_csrf` cookie (also in `/auth/me`).
  Log out sends `POST /auth/logout` with `X-CSRF-Token` (a cross-origin
  request gets 403) and lands on `/ui/?loggedOut=1`, which offers a new login
  instead of starting one. It ends Booty's session only, not the IdP's: with
  a single upstream connector such as GitHub, "Log in again" may sign you
  straight back in.
* CLI: `bootyctl login` runs the device flow against the public client
  `--oidcCLIClientID`, caches the ID and refresh tokens 0600 in
  `<user config dir>/booty/tokens.json` (override with `BOOTY_TOKEN_CACHE`)
  and refreshes them before they expire. `bootyctl whoami` and `bootyctl logout`.
  For CI, `BOOTY_TOKEN=<id token>` sends a bearer token directly.
* Bearer ID tokens are accepted when issued to either client ID.
* Booty checks the issuer's certificate against the system roots plus
  `--oidcCAFile` (`BOOTY_OIDCCAFILE`), a PEM file of extra CA certificates,
  for an issuer behind a private CA. When discovery fails Booty logs
  `OIDC discovery failed` with the reason, once per reason, and `/auth/config`
  offers no device endpoint. `bootyctl` uses the workstation's own trust store.

## Roles

| Role | Can |
|---|---|
| viewer | every GET, `/config/template/validate`, ZFS reads and previews |
| operator | everything that changes state (hosts, power, apps, alerts, platform, ZFS jobs, fleet enrollment, device labels/resume/decommission, remote console) |
| admin | `/cluster/kubeconfig`, `/auth/audit`, `/auth/settings`, the Dex login settings of `POST /platform/config` (`addons.dex` admin email, password hash, connector and secrets), the values of `authAdmins`, `authOperators` and `authViewers` in `GET /config`, and, in the platform state, the Dex static user's email and password hash and the values of the Dex connector's `config` ([Bundled Dex](#bundled-dex)) |

Groups come from `--oidcGroupsClaim` (default `groups`). `--authAdmins`,
`--authOperators`, `--authViewers` take groups, `user:<name>` or `*`; the
highest match wins. Users matching nothing get `--authDefaultRole` (default
`none`: rejected with 403). The web UI hides actions the role cannot perform;
the server enforces it regardless.

Through the environment (for example `/etc/booty/booty.env`) the lists are
split on commas and spaces:

```sh
BOOTY_AUTHADMINS=user:me@home.lan,homelab-admins
BOOTY_AUTHVIEWERS='*'
```

Booty logs the parsed lists at startup:
`API authentication enabled issuer=... clientID=booty caFile="" admins="[user:me@home.lan homelab-admins]" operators=[] viewers=[*] defaultRole=none scopes="[openid profile email groups]"`.

`/auth/settings`, which returns the role mapping, needs the admin role.
For a viewer or an operator, `GET /config` and the web UI's Config page
show each of `authAdmins`, `authOperators` and `authViewers` as `••••`
when it is set. With `--auth=none` every caller is an admin.

Session key: `<dataDir>/auth/session.key` (deleting it logs everyone out).

Notify token: `<dataDir>/auth/notify.token`, the bearer token the
platform's in-cluster jobs send to `/alerts/notify`. Booty mirrors it to the
`renovate/booty-notify-token` Secret. It is created at the first start with
`--platform=solo` or `fleet`. With `--platform=off` Booty neither creates
nor reads it and writes no Secret; a token an earlier start created stays
in place and is used again once the platform is on. To rotate it, delete
the file and restart Booty: the Secret is rewritten at start.

## Audit log

Every mutating request and every denial is appended as JSON to
`<dataDir>/auth/audit.jsonl` (rotated to `.1` at 8 MB): time, user, role,
method, path, target, status. Admins read it at `GET /auth/audit`.
WebSocket upgrades get the CSRF (`booty.csrf.<token>` subprotocol for
cookie sessions) and same-origin checks of a mutation. Remote console
sessions add `console.start`/`console.stop` entries with `event`,
`session`, `reason`, `tty`, `command` (only without a terminal),
`bytesIn`, `bytesOut`, `durationSeconds` and `end`.
ZFS requests record the user as `storage.bluefin.io/requested-by`.
The log is written in every mode, `--platform=off` and `--auth=none`
included, where it records anonymous mutations such as `POST /register`.
The Bluefin install report (`POST /bluefin/<mac>/installed`) is a machine
endpoint, but its handler records every report too, as `anonymous`, with
the status it got.
With `--platform=off` and `--auth=none` the log (`auth/audit.jsonl`, and
`auth/audit.jsonl.1` once it rotates) is all Booty writes under `auth/`,
and only once a request is audited (with OIDC, `auth/session.key` is
there too).

## Machine endpoints

Booting hosts, node scripts, in-cluster jobs and `bootyctl join` carry no
user credentials, so these stay open (kept in sync with `machinePaths` /
`machinePrefixes` in `pkg/server/authz.go`):

| Path | Caller |
|---|---|
| `/`, `/healthz` | redirect to the UI; probes |
| `/ignition.json`, `/ignition/user.json`, `/ignition/builtin.json` | booting hosts |
| `/booty.ipxe`, `/data/`, boot and Bluefin prefixes | iPXE and boot artifacts, and the Bluefin install report (`POST /bluefin/<mac>/installed`, audited) |
| `/update-check`, `/version.txt`, `/version.json` | node update timer, scripts |
| `/booted`, `/health`, `/cluster/ready` | install, health and control-plane callbacks |
| `/fleet/enroll`, `/fleet/k0s`, `/fleet/join.sh` | `bootyctl join` (enrollment token checked) |
| `/fleet/bundle/<id>` | Flight Control enrollment bundle: single use, random 128-bit id, 15 min |
| `/alerts/notify`, `/alerts/webhook/`, `/monitor/apps` | in-cluster jobs, Alertmanager, deploy-watchdog |
| `/monitor/apps/<app>/history` | deploy-watchdog with the notify token; a viewer login also works |
| `/ui/` | static UI assets (its API calls are protected) |
| `/auth/login`, `/auth/callback`, `/auth/logout`, `/auth/me`, `/auth/config` | the login flow |

`/register` is special: below operator (no credentials, a viewer, or role
`none`) it may only add a **new** MAC as a worker (`role` empty or `worker`,
no `ignitionFile`), which is all a machine registering itself needs.
Registering a control-plane host, setting `ignitionFile` or changing an
existing host needs operator and gets 403 otherwise: with
`--controlPlane=managed`, a control-plane host's Ignition carries the
cluster CA key to anyone who knows its MAC
([cluster.md](cluster.md#trust-model-and-the-cluster-ca)).

These endpoints are still unauthenticated, so the boot-VLAN trust model in
[trust-model.md](trust-model.md) still applies to them.

## Bundled Dex

`bootyctl platform dex` deploys Dex (upstream Helm chart, pinned and bumped by
Renovate like the other addons) at `https://dex.<domain>` with the `booty`
(confidential) and `bootyctl` (public, device flow) clients:

```sh
export BOOTY_OIDC_CLIENT_SECRET=$(openssl rand -hex 24)   # also give Booty this via --oidcClientSecretFile
bootyctl platform dex --enable --booty-url https://booty.home.lan \
  --admin-email me@home.lan --admin-password-hash "$(htpasswd -nbBC 10 '' 'pw' | cut -d: -f2)"
```

Then start Booty with `--oidcIssuer=https://dex.<domain> --authAdmins=user:me@home.lan`.
Dex's certificate comes from the platform's local CA. Unless the host
already trusts it, save it and add `--oidcCAFile`:

```sh
kubectl -n cert-manager get secret booty-local-ca-secret -o jsonpath='{.data.ca\.crt}' | base64 -d > /etc/booty/platform-ca.pem
```

Static Dex users have no groups. An upstream connector (GitHub, Google, LDAP,
...) is set with `POST /platform/config` `addons.dex.connector`. Its `config`
takes the connector's [Dex settings](https://dexidp.io/docs/connectors/) with
their JSON types, lists and bools included. `redirectURI` is Dex's issuer
followed by `/callback`:

```json
{"addons": {"dex": {"connector": {
  "type": "github", "id": "github", "name": "GitHub",
  "config": {
    "clientID": "Iv1.0123456789abcdef",
    "redirectURI": "https://dex.home.lan/callback",
    "orgs": [{"name": "my-org", "teams": ["admins"]}],
    "loadAllGroups": false
  }
}}}}
```

Only the connector's `clientSecret` stays out of `config`: it comes from
`BOOTY_DEX_CONNECTOR_SECRET` and lives only in Secret `dex/dex-connector`.
Other secret settings, such as LDAP's `bindPW`, are stored with the rest of
the config in Booty's state and in Git. Only an admin reads the values in
`config` back through the API. For a viewer or an operator, the platform
state in `GET /platform/status` and in the replies of `/platform/config`,
`/platform/bootstrap` and `/platform/promote` keeps the connector's type,
id and name and the keys, lists and objects of `config`, and shows every
other value in `config` as `••••`. The static user's email and password
hash read `••••` there too, when they are set, so a viewer still sees
whether Dex has a static user. With `--auth=none` every caller is an
admin. Dex expands environment variables
(`$NAME`) in every string of the connector config, which is how it reads
`clientSecret`, so a value with a literal `$`, such as an LDAP filter, is
changed too.

A Dex login can be an admin login, so under OIDC only an admin may set the
static user, the connector and the two secrets. An operator may still enable
or disable Dex and set `--issuer` and `--booty-url`.

## Migrating

1. Deploy an IdP (or the Dex addon) and create the two clients.
2. Restart Booty with the OIDC flags; machine endpoints keep working.
3. Run `bootyctl login` on each workstation; scripts use `BOOTY_TOKEN`.
4. `X-Booty-User` is no longer read; the actor is the logged-in user.
