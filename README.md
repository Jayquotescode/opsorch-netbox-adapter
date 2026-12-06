# OpsOrch NetBox Adapter

Exposes [NetBox](https://netboxlabs.com/) inventory to [OpsOrch Core](https://github.com/OpsOrch/opsorch-core)
as the **service** capability (`POST /services/query`). It is read-only: OpsOrch never writes to NetBox.

You choose which NetBox objects count as "services":

| `objectType`         | NetBox endpoint                          |
|----------------------|------------------------------------------|
| `devices` (default)  | `/api/dcim/devices/`                     |
| `virtual-machines`   | `/api/virtualization/virtual-machines/`  |
| `services`           | `/api/ipam/services/`                    |

## Configuration (`OPSORCH_SERVICE_CONFIG`)

| Field               | Required | Default   | Description |
|---------------------|----------|-----------|-------------|
| `apiURL`            | yes      |           | NetBox base URL, e.g. `https://netbox.example.com` |
| `token`             | yes      |           | NetBox API token (read-only is enough). `nbt_…` v2 tokens are sent as `Bearer`, older tokens as `Token` |
| `objectType`        | no       | `devices` | See table above |
| `teamFilter`        | no       | `tenant`  | NetBox filter that `scope.team` maps to (e.g. `tenant_group`) |
| `environmentFilter` | no       | `tag`     | NetBox filter that `scope.environment` maps to (e.g. `cf_environment`) |
| `maxResults`        | no       | `1000`    | Upper bound on results per query |
| `timeoutSeconds`    | no       | `15`      | Per-request HTTP timeout |
| `caCertFile`        | no       |           | PEM bundle if NetBox uses a private CA |

## Query mapping

| OpsOrch query field          | NetBox filter |
|------------------------------|---------------|
| `ids`                        | `id=` (numeric NetBox IDs) |
| `name`                       | `name__ic=` (case-insensitive contains) |
| `scope.service` (if no name) | `name__ie=` (case-insensitive exact) |
| `scope.team`                 | `<teamFilter>=` |
| `scope.environment`          | `<environmentFilter>=` |
| `tags` with key `site`, `site_group`, `region`, `tenant`, `tenant_group`, `role`, `status`, `platform`, `cluster`, `location` | same-named filter (slug value) |
| `tags` with value `"true"` or `""` | `tag=<key>` |
| any other `tags` entry       | `cf_<key>=<value>` (custom field) |
| `metadata.filters`           | passed through as raw NetBox filters, e.g. `{"manufacturer":"cisco"}` |
| `limit`                      | `limit=`; pages are followed via `next` until the limit is reached |

## Result mapping

- `id`: NetBox numeric ID
- `name`: `name`, or `display` for unnamed devices
- `url`: `display_url` (NetBox 4.0+), otherwise built from `apiURL`
- `tags`: `site`, `tenant`, `role`, `platform`, `cluster` slugs, `status` value, and each NetBox tag as `<slug>: "true"`
- `metadata`: `source`, `objectType`, `netboxId`, display names, `primaryIP`, `serial`, `description`, `protocol`/`ports` (IPAM services), `device`/`virtualMachine`/`parent`, `customFields`

## Build and run

```bash
make test     # unit tests (fake NetBox via httptest)
make plugin   # -> bin/serviceplugin

OPSORCH_SERVICE_PLUGIN=$(pwd)/bin/serviceplugin \
OPSORCH_SERVICE_CONFIG='{"apiURL":"https://netbox.example.com","token":"..."}' \
OPSORCH_BEARER_TOKEN=change-me \
go run github.com/opsorch/opsorch-core/cmd/opsorch@v0.5.1

curl -s -H 'Authorization: Bearer change-me' -X POST localhost:8080/services/query \
  -d '{"name":"core","tags":{"site":"lon1","status":"active"},"limit":20}'
```

In-process mode instead of a plugin: import `_ "github.com/Jayquotescode/opsorch-netbox-adapter/service"`
into your core build and set `OPSORCH_SERVICE_PROVIDER=netbox`.

Docker:

```dockerfile
FROM golang:1.22 AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -o /serviceplugin ./cmd/serviceplugin

FROM ghcr.io/opsorch/opsorch-core:latest
COPY --from=build /serviceplugin /opt/opsorch/plugins/serviceplugin
ENV OPSORCH_SERVICE_PLUGIN=/opt/opsorch/plugins/serviceplugin
```

Pass `OPSORCH_SERVICE_CONFIG` at runtime from your secret store; don't bake the token into the image.

## Limitations

- Only one object type per OpsOrch instance (core allows one service provider).
- Read-only by design; the OpsOrch service capability has no create/update.
- Tag keys that collide with built-in keys (e.g. a NetBox tag with slug `site`) are overwritten by the built-in value.
