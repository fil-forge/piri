# server

HTTP server configuration.

| Key                    | Default   | Env                         | Dynamic |
|------------------------|-----------|-----------------------------|---------|
| `server.port`          | `3000`    | `PIRI_SERVER_PORT`          | No      |
| `server.host`          | `0.0.0.0` | `PIRI_SERVER_HOST`          | No      |
| `server.public_url`    | -         | `PIRI_SERVER_PUBLIC_URL`    | No      |
| `server.pprof_address` | -         | `PIRI_SERVER_PPROF_ADDRESS` | No      |

## Fields

### `port`

HTTP listening port (1-65535).

### `host`

HTTP listening host/interface.

### `public_url`

Externally accessible URL. Required: the node does not start without it.

The node's [DID](identity.md#the-nodes-did) is derived from this URL, so it has
to be the root of a host, such as `https://piri.example.com`. A URL with a path,
query or fragment is refused, as is a host that is an IP address. A port other
than the scheme's default becomes part of the DID.

The URL has to be `https`. Other services fetch the node's DID document over
HTTPS, so a node at an `http` URL could not be identified. Development stacks
that resolve DIDs over HTTP set `ucan.insecure_did_resolution`, which allows an
`http` URL.

### `pprof_address`

Address of a separate listener serving Go's runtime profiles under
`/debug/pprof/`, such as `127.0.0.1:6060`. Empty, the default, disables it.
[High Memory Usage](../operator-guide/monitoring.md#high-memory-usage) shows how
to capture a heap profile.

Profiles contain stack traces and fragments of the node's memory, so the host
must be `localhost` or a loopback IP address. The node does not start when the
address has any other host, is malformed or already in use, or when its port is
missing, zero or the same as `server.port`. In a container, fetch profiles from
inside it, for example with `docker exec`.

`piri init` does not copy this key from a base config into the config it
generates. Set it through the environment variable, or add it to the
generated config by hand.

## TOML

```toml
[server]
port = 3000
host = "0.0.0.0"
public_url = "https://piri.example.com"
```
