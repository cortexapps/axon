# Cortex Axon Relay

Relay allows customers to connect their internally-visible services (such as GitHub, Gitlab, Sonarqube, etc) to the cloud-hosted Cortex without opening any firewall ports.

This allows:

* Integrating data from internally-hosted services and systems
* Configuring integrations without exposing private API keys outside of the internal network

## Running Axon Relay

## Accessing internal services with Axon Relay

With Axon you can use your internal Github installation to access your internal services. The Cortex Axon agent will contact the Cortex cloud and establish a secure connection, which will be then used to route requests from there to your internal services.

### Setting up the Cortex Relay configuration 

1. Go to your Cortex [GitHub settings page](https://app.getcortexapp.com/admin/settings/github) 
2. Choose "Add Configuration", then "Relay".  Choose your alias name, for example `github-relay` or any unused name.
3. Click "Save"
4. On your machine, create a file called `.env` with the following contents, assuming you are using the public Github API:

```
CORTEX_API_TOKEN=your_cortex_token
GITHUB_TOKEN=your_github_token
```

For a GitHub App token, you'll need to set the following, using your GitHub host name:


Now you're ready to run the agent!  Create a file called `docker-compose.yml` with the following contents:

```yaml
services:
  axon:
    image: ghcr.io/cortexapps/cortex-axon-agent:latest
    env_file: .env
    env:
      - GITHUB=https://github.com
      - GITHUB_API=https://api.github.com
      - GITHUB_GRAPHQL=https://api.github.com/graphql
    command: [
      "relay",
      "-i", "github",
      "-a", "github-relay", # this is the alias you set up in the Cortex UI

      # if you are using a Github App token, add the following line
      # "-s", "app",
    ]
```

Note if you are using a private Github App installation (subtype `app`), you'll need to set the `GITHUB_API` and `GITHUB_GRAPHQL` to your internal Github API endpoints, for example:

```
GITHUB=https://github.mycompany.com
GITHUB_API=https://github.mycompany.com/api/v3
GITHUB_GRAPHQL=https://github.mycompany.com/api/graphql
```

Now run `docker compose up` and you should see the agent start up and connect to Cortex, and be ready to handle traffic.

To test it, go to the settings page for your integration and push "Test Configurations". If you watch the logging output you should see the agent receive the request and forward it to your internal service, and the Cortex Integrations Settings page will show success.

You can see the list of built in file types [here](agent/server/snykbroker/accept_files), which will show the variables needed to execute. If an environment variable
is not found, the start will fail with an error message indicating the missing variable name.

Generally the naming works like:

* `*_API` - the root URL for the API, such as `https://api.github.com`
* `*_API` - just the host and root path for the integration such as `mycompany.github.com/api/v3`
* `*_HOST` - just the domain name, such as `mycompany.github.com`


### Environment Variables Summary

| Integration           | Environment Variables                                                                                                                                                                                                                           |
|-----------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| **GitHub**            | `GITHUB=https://github.com`, `GITHUB_API=https://api.github.com`, `GITHUB_GRAPHQL=https://api.github.com/graphql`, `GITHUB_TOKEN`                                                                                                               |
| **GitHub Hosted**     | `GITHUB=https://github.mycompany.com`, `GITHUB_API=https://github.mycompany.com/api/v3`, `GITHUB_GRAPHQL=https://github.mycompany.com/api/graphql`, `GITHUB_TOKEN`                                                                              |
| **GitHub App**        | Arg `-s app`, `GITHUB=https://github.com`, `GITHUB_API=https://api.github.com`, `GITHUB_GRAPHQL=https://api.github.com/graphql`, `GITHUB_APP_CLIENT_ID`, `GITHUB_APP_CLIENT_PEM` (either path to PEM or PEM contents), `GITHUB_INSTALLATION_ID` |
| **Prometheus**        | `PROMETHEUS_API=http://mycompany.prometheus.internal`, `PROMETHEUS_USERNAME`, `PROMETHEUS_PASSWORD`                                                                                                                                             |
| **Gitlab**            | `GITLAB_API=https://gitlab.com`, `GITLAB_TOKEN`, optional `GITLAB_USERNAME` (defaults to `oauth2`; only needed for git-over-HTTP tokens that require a specific username, e.g. deploy tokens)                                                     |
| **Sonarqube**         | `SONARQUBE_API=https://sonarqube.mycompany.com`, `SONAR_TOKEN`                                                                                                                                                                              |
| **Bitbucket Cloud**   | `BITBUCKET_API=https://api.bitbucket.org`, `BITBUCKET_TOKEN`                                                                                                                                                                                    |
| **Bitbucket Hosted**  | `BITBUCKET_API=https://bitbucket.mycompany.com`, `BITBUCKET_USERNAME`, `BITBUCKET_PASSWORD`                                                                                                                                                     |
| **Jira**              | `JIRA_API=https://jira.mycompany.com`, `JIRA_USERNAME`, `JIRA_TOKEN`                                                                                                                                                                            |
| **Jira Bearer/Cloud** | Arg `-s bearer`, `JIRA_API=https://mycompany.atlassian.com`, `JIRA_TOKEN`                                                                                                                                                                       |
| **Harness**           | `HARNESS_API=https://app.harness.io`, `HARNESS_TOKEN`                                                                                                                                                                                           |
| **Google**            | Arg `-i google`, no token variable - see [Google (Application Default Credentials)](#google-application-default-credentials) below                                                                                                            |

### Google (Application Default Credentials)

Unlike the integrations above, `google` doesn't take a token in an environment
variable. The agent gets its credential from Google's Application Default
Credentials (ADC) through a bundled plugin, `google-adc`, so it works with
whatever identity mechanism you already run - GKE Workload Identity, workload
identity federation, or a mounted service account key - without telling Cortex
which.

The alias is fixed at `gcp`, not one you pick - Cortex holds one Google
configuration per tenant, so the alias carries no information:

```bash
docker run ... cortex-axon-agent:latest relay -i google -a gcp
```

The shipped accept file authorizes `https://*.googleapis.com` and injects the
credential as a header via the plugin:

```json
{
  "private": [
    {
      "method": "any",
      "path": "/*",
      "origin": "${GOOGLE_API:https://*.googleapis.com}",
      "headers": {
        "authorization": "${plugin:google-adc}"
      }
    }
  ]
}
```

To restrict which Google APIs are reachable, replace the shipped file with your
own accept file (`-f`) that lists each host you use as a concrete origin - no
`*` - instead of the wildcard. It only narrows, it doesn't redirect: Cortex
always names the real Google API host in its request, and a request naming a
host the accept file doesn't authorize is rejected, not rerouted. Either way,
your IAM bindings are the real permission boundary; the accept file only
decides which hosts are reachable at all.

Workload identity federation needs one more thing than a mounted key: a
subject-token source that stays fresh. On Kubernetes, a projected
`serviceAccountToken` volume does that for you; on plain Docker, point
`credential_source` at an `executable` or a `url` instead of a static file.

Check the credential on its own, with no relay, tunnel, or Cortex token needed:

```bash
docker run --rm --entrypoint /agent/plugins/google-adc cortex-axon-agent:latest -probe
```

`--entrypoint` is required - without it the plugin path is read as an unknown
`cortex-axon-agent` subcommand. No output means ADC found a credential; it's
cached in a file so it isn't re-minted on every request.

## Relay transports

The relay agent supports two wire transports between your network and the
Cortex cloud, selected with the `AXON_RELAY_TRANSPORT` environment variable:

| Transport | `AXON_RELAY_TRANSPORT` | Status |
|-----------|------------------------|--------|
| Snyk Broker (WebSocket) | `snyk-broker` | Default |
| gRPC tunnel | `grpc-tunnel` | Incubating (opt-in) |

Both transports use the same accept files, the same `/register` handshake,
and the same Cortex-side configuration — the accept-file conformance suite
(`agent/test/conformance/`) pins their semantics to a single definition, so
switching transports never changes which requests are allowed or how they
are rewritten. To switch, set the environment variable and restart the
agent; to roll back, unset it and restart. No state carries between modes.

When `AXON_RELAY_TRANSPORT` is not set, Cortex can select the transport for
your tenant. The agent reads it from the `/register` response at start,
and checks it again at the auto-register interval (`AUTO_REGISTER_FREQUENCY`,
default 5 minutes). When a successful check returns a different transport,
the agent stops cleanly and starts again in the same process with the new
transport. A failed check changes nothing. The agent selects the transport
in this order:

1. `AXON_RELAY_TRANSPORT` (or `RELAY_MODE`), if set. Cortex never changes it.
2. The transport Cortex selects for your tenant.
3. The default, `snyk-broker`. The agent also uses the default if the
   `/register` call fails at start.

gRPC-tunnel-specific settings (all optional):

| Variable | Default | Meaning |
|----------|---------|---------|
| `AXON_GRPC_TUNNEL_CONNS` | `4` | Connections the agent opens outbound |
| `AXON_UPSTREAM_MAX_CONNS_PER_HOST` | `128` | Concurrent connections the tunnel opens to any one upstream host (tunnel only; calls to the Cortex API are never capped) |
| `AXON_GRPC_TUNNEL_INSECURE` | `false` | Skip TLS on the tunnel dial (dev only) |
| `AXON_GRPC_TUNNEL_MAX_REQUEST_TIMEOUT` | `5m` | Hard ceiling on any single relayed call |

There is deliberately nothing here to size the tunnel's concurrency.
Connections are a blast-radius decision — each is load-balanced round-robin
across every server instance, so losing one costs a fraction of capacity for
one redial and never all of it. Streams are opened as calls arrive and given
back as they finish, so concurrency is whatever the agent can actually serve.

A tunnel server (one `relay-grpc-tunnel` instance) dispatches only onto the
streams the agent holds on that server, and the dispatcher sends a token's
calls to one tunnel server at a time. So the agent sizes per tunnel server:

- **Grow.** A tunnel server with calls in flight and fewer idle streams than
  the reserve gets at least 8 more streams opened that tick, or as many as it
  has calls in flight, so capacity doubles each second under pressure. Streams
  carry I/O, not work, so opening is cheap; the limits are the stream caps.
- **Prune.** Streams idle for 10 minutes, and at least 2 minutes old, are given
  back down to a small resting reserve (2 per tunnel server). Every idle
  stream costs its shared tunnel server a heartbeat and a few goroutines, so
  what is not in use does not stay open.
- **Cover.** The load balancer places each new stream and does not spread them
  evenly. A tunnel server with nothing in flight that is short of the reserve
  gets streams opened toward it, within a budget; one still short after 30s is
  left, so it drops the token. A tunnel server with calls in flight is never
  left.

Per-server counts are in `grpc_tunnel_server_streams{server_id,state}` and
`/systemcheck`, and what the agent did is in
`grpc_tunnel_coverage_actions_total{action="grow"|"fill"|"evacuate"}`.

When the agent falls behind, it runs out of idle streams, the server's
dispatch blocks briefly, and the delay reaches the caller as latency. That is
the backpressure, and it needs no configuration: `dispatch.acquire_wait_ms`
and `dispatch.all_busy` on the server report it directly, and are what
distinguish a saturated tunnel from a slow upstream.

A dispatch that fails says why. The server's `Dispatch failed` log line, the
`dispatch.failures` counter, and the `X-Axon-Dispatch-Failure` response header
carry a cause:

| Cause | Meaning |
|-------|---------|
| `streams_exhausted` | Every stream for the token on that server stayed busy until the deadline. The log names the calls holding them (`holders`) and the per-instance split (`tokenInstances`). |
| `upstream_slow` | The agent sent the request upstream and no headers came back in time. `upstreamHost` and `agentStageElapsed` say where and for how long. |
| `upstream_error` | The upstream failed outright. |
| `agent_at_capacity` | The call queued for the agent's own in-flight capacity and never got it. |
| `agent_unresponsive` | The server cancelled the call and the agent did not answer within `AGENT_REPORT_GRACE`. |
| `route_rejected`, `agent_shutdown`, `tunnel_error`, `no_tunnel` | As named. |

`X-Axon-Dispatch-Phase` says whether the call ever got a stream (`acquire`) or
was with the agent (`awaiting_response`). When the server gives up on a call
the agent has, it holds the stream for up to `AGENT_REPORT_GRACE` (default
`1s`) for the agent's account of where the call was. The response goes out
first, so its header can only say `awaiting_agent`; the log line carries the
final cause.

The design, wire protocol, and rollout plan are documented in
[docs/design/grpc-tunnel-v2.md](docs/design/grpc-tunnel-v2.md).

### Network timeouts

Every outbound call the agent makes is bounded, so a hung upstream or proxy
becomes an error instead of a connection held for the life of the process.
These are fixed constants, not settings; a per-call deadline, where one
exists, takes precedence.

| Phase | Bound |
|-------|-------|
| TCP dial | 30s |
| TLS handshake | 30s |
| Waiting for response headers | 5m (matches `AXON_GRPC_TUNNEL_MAX_REQUEST_TIMEOUT`) |
| Idle connection kept in the pool | 90s |
| Relay registration (`/register`) | 30s |
| Broker `/systemcheck` proxy | 10s |
| WebSocket proxy dial, CONNECT and TLS handshake | 30s |

The agent's own HTTP servers bound how long they take to read an incoming
request, headers and body, counted from when the connection is accepted. The
relay reflector allows 30s by default, because the broker writes a request
only when its event loop gets to it, and that loop stalls for two to three
seconds while it sends a large response.

The `/cortex-api/` bound is different: it covers only the request body after
the headers, and counts from when the proxy handler starts. The wait for the
Cortex API response is not bounded by it. The `/cortex-api/` headers keep the
main server's 1s bound, which `CORTEX_API_PROXY_READ_TIMEOUT` does not change.

| Server | Read bound | Setting |
|--------|------------|---------|
| Relay reflector | 30s | `RELAY_REFLECTOR_READ_TIMEOUT` |
| Webhook server | 30s | `WEBHOOK_READ_TIMEOUT` |
| Main server, `/cortex-api/` request body | 30s | `CORTEX_API_PROXY_READ_TIMEOUT` |
| Main server, other endpoints | 1s | none |

Each setting takes a Go duration, such as `45s` or `2m`. A value that is not
a duration, or is not greater than zero, stops the agent at startup. Keep the
relay reflector value under the relay dispatcher's 60-second request timeout.

## How it works

Internally, Cortex Axon uses an open-source project published by Snyk called [Snyk Broker](https://docs.snyk.io/enterprise-setup/snyk-broker). 

Snyk Broker is a connector that uses websockets to create a secure tunnel between the internal network and the cloud-hosted Cortex. As the tunnel is initiated from the internal network, so no firewall ports need to be opened.

The flow is based on your Cortex API key, is used to authenticate the agent and secure the connection process.

1. On the Cortex side, the integration is registered in the integration configuration settings page, with an "alias" name that you choose, such as `github-relay`.
2. The Cortex Axon Docker container is started with the your Cortex API key, the integration type (e.g. `github`), and the alias name that you chose. 
3. The Cortex Axon agent connects to the Cortex service, authenticates, and registers itself with the integration type and alias name.
4. The agent starts an instance of the `snyk-broker` (client) process and uses configuration infromatio from the `/register` call to connect to the Cortex backend instance of the `snyk-broker` server.

Once this is established, it is a robust connection that allows API calls made on the Cortex side to be relayed to the internal network, and the responses to be relayed back to the Cortex service.


```mermaid
graph TD
   
    CortexAxonAgent -->|Registration| CortexService

    SnykBrokerServer -->|Github API Calls|SnykBrokerClient
    SnykBrokerClient -->|Github API Calls|InternalGithub
    CortexService -->|Github API Calls|SnykBrokerServer

    subgraph Cortex-Cloud
        CortexService["CortexService<br/>api.getcortexapp.com"]           
        SnykBrokerServer["SnykBrokerServer<br/>relay.cortex.io"]
    end

    subgraph Customer-Network
        subgraph CortexAxonAgent["CortexAxonAgent - ghcr.io"]
            SnykBrokerClient
        end
        InternalGithub
    end

    style Cortex-Cloud fill:#93f, color:white
    style CortexAxonAgent fill:#93f
    style Customer-Network fill:#070
    style SnykBrokerServer fill:#ffbf00,color:black
    style SnykBrokerClient fill:#ffbf00,color:black
    style InternalGithub fill:#39f
```


### Running the agent in Kubernetes

To run the agent in Kubernetes, you'll need to create a Deployment that runs the agent with similar configuration above. There is an experimental Helm chart available [here](examples/relay/helm-chart) that you can use to get started, it's critical variables are:

```
# Example for github
relay:
  integration: github # can be blank
  subtype:   # optional, can be blank, see table above for options
  alias: alias for configuration from Cortex
  env:
    GITHUB: "https://github.com"
    GITHUB_API: "https://api.github.com"
    GITHUB_GRAPHQL_API: "https://api.github.com/graphql"
  verbose: false # set to true to enable verbose logging
```

If you have a proxy setup you can add values like:

```
proxy:
  server:  http://proxy.example.com:8080
  noProxy: proxy.example.com # note localhost is added automatically
  certSecretName: my-proxy-ca-pem # name of the secret containing a .pem file with the CA certificate
```

## Required Outbound Connections

  You must allow outbound HTTPS (port 443) to:

  | Endpoint | Purpose |
  |----------|---------|
  | `api.getcortexapp.com` | CortexService - Agent registration and API calls |
  | `relay.cortex.io` | SnykBrokerServer - WebSocket tunnel for relayed requests |

  No inbound firewall ports need to be opened - the agent initiates all outbound connections.

  Your docker or kubernetes instance will also need to reach ghcr.io in order to pull the agent docker image.

## Understanding the Agent configuration

Agent configuration is driven with an `accept.json` file which defines which outbound routes the agent can call in your environment.  There are built-in files for all of the supported integrations [here](agent/server/snykbroker/accept_files), but these files are not special, you can always create your own file and pass it with the `-f` flag, for example:

```bash
docker run ... -v "/path/to/accept.json:/config/accept.json" ... cortex-axon-agent:latest relay -i github -a github-relay -f /config/accept.json
```

The file supports the following as a Hello World example:

```json
{
  // "private" means outgoing routes
  "private": [
    {
      "method": "any",
      "path": "/*",
      "origin": "https://some-server.com",
    }
  ]
}
```

This says that any traffic sent to the agent via the Snyk Broker connection will be forwarded to `https://some-server.com/*`, and the method can be any HTTP method (GET, POST, etc).

This can be differentiated by paths to select multiple outbounds:

```json
{
  "private": [
    {
      "method": "get",
      "path": "/foo/*",
      "origin": "https://foo-server.com"
    },
    {
      "method": "any",
      "path": "/bar/*",
      "origin": "https://bar-server.com"
    }
  ]
}
```

This will route any GET requests to `/foo/*` to `https://foo-server.com/foo/*`, and any other method to `/bar/*` to `https://bar-server.com/bar/*`.

For any of these routes we can add the following additional properties:

```json
{
  "private": [
    {
      "method": "get",
      "path": "/foo/*",
      "origin": "https://foo-server.com",
      "headers": {
        "my-custom-header-static": "my-custom-value",
        "my-custom-header-env": "${ENV_VAR_NAME}"
      },
      "auth": {
        "scheme": "basic", // can be "basic", "bearer"
        "username": "${USERNAME_ENV_VAR}", //basic auth only
        "password": "${PASSWORD_ENV_VAR}", //basic auth only
        "token": "${TOKEN_ENV_VAR}"  //   bearer auth only
      },
    }
  ]
}
```

Here you can see that you can add custom headers, or authentication information.  Note custom headers will override `auth` set headers, if you want to manually set `Authentication` headers this way.

### Plugins

An additional feature that Axon adds is plugins to allow dynamic header values.  Given the example above, you can do this:


```json
{
  "private": [
    {
      "method": "get",
      "path": "/foo/*",
      "origin": "https://foo-server.com",
      "headers": {
        "my-custom-header-plugin": "${plugin:my-plugin}",
        "my-custom-header-env": "${ENV_VAR_NAME}"
      },     
    }
  ]
}
```

Which requires:

1. Setting the `PLUGIN_DIRS` environment variable to a directory that contains your plugin files, such as `/plugins`
2. Creating an executable file in that directory `my-plugin`.  For each invocation of an outbound request, this plugin will be executed and its `stdout` will be used as the value for the header `my-custom-header-plugin`.

Currently plugins are ONLY supported for `headers`.
