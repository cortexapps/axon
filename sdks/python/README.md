# Cortex Axon SDK for Python

This is the official Cortex Axon SDK for Python. It provides a simple way to interact with and extend your Cortex instance.

## Getting started

To run the Cortex SDK you need to get the Axon Agent via Docker:

```
docker pull ghcr.io/cortexapps/cortex-axon-agent:latest
```

Then to scaffold a Python project:

```
docker run -it --rm -v "$(pwd):/src" ghcr.io/cortexapps/cortex-axon-agent:latest init --language python my-python-axon project
```

This will create a new directory `my-python-axon` with a Go project scaffolded in the current directory.

## Running locally

To run your project, first start the agent Docker container like:

```
docker run -it --rm -p "50051:50051" -p "80:80" -e "DRYRUN=true" ghcr.io/cortexapps/cortex-axon-agent:latest serve
```

This is `DRYRUN` mode that prints what it would have called, to run against the Cortex API remove the `DRYRUN` environment variable and add `-e "CORTEX_API_TOKEN=$CORTEX_API_TOKEN`.  Be sure to export your token first, e.g. `export CORTEX_API_TOKEN=your-token`.


## Adding handlers

To add a handler, open `main.py` and create a function:

```python

@cortex_scheduled(interval="5s")
def my_handler(ctx: HandlerContext):

    payload = {
        "values": {
            "my-service": [
                {
                    "key": "exampleKey1",
                    "value": "exampleValue1",
                },
                {
                    "key": "exampleKey2",
                    "value": "exampleValue2",
                },
            ]
        }
    }

    json_payload = json.dumps(payload)

    response = ctx.cortex_api_call(
        method="PUT",
        path="/api/v1/catalog/custom-data",
        body=json_payload,
    )

    if response.status_code >= 400:
        ctx.log(f"SetCustomTags error: {response.body}", level="ERROR")
        exit(1)

    ctx.log("CortexApi PUT custom-data called successfully!")

@cortex_webhook(id="my-webhook-1")
def my_webhook_handler(context: HandlerContext):
    context.log("Success! Webhook handler called!")
    body = context.args["body"]
    context.log(f"Webhook body: {body}")

```

Now start the agent in a separate terminal:
```
make run-agent
```

And run your project:
```
python main.py
```

This will begin executing your handler every 5 seconds. 
To invoke the webhook handler, you can just send a POST request to `http://localhost:80/webhook/my-webhook-1` with a body.





## Handler concurrency

Handlers run on a thread pool, so a slow handler does not delay the ones
behind it. Eight run at once by default. Once every worker is busy, the SDK
stops reading new invocations until one finishes.

Write handlers to be thread safe, because two invocations of the same handler
can run at the same time. To change the limit:

```python
client = AxonClient(scope=globals(), max_concurrent_handlers=16)
```

Set it to `1` for the old behaviour, where handlers run one at a time.

## Failure hooks

Pass `on_failure` to `AxonClient` to run your own code whenever an
invocation fails, for example to send the failed message somewhere you can
replay it from. Every failure goes through the agent, wherever it happened:
a handler that raised in this process, or a webhook the agent couldn't hand
to this process because every handler was busy. The agent sends each one to
your hook and does what the hook returns. Failures arrive on their own
stream, so they get through even while every handler slot is taken. This
needs an agent that supports failure events.

The hook can run more than once for the same failure: if the connection to
the agent drops before the agent gets the hook's answer, the agent sends the
failure again. If the hook records failures somewhere, de-duplicate on
`info.invocation_id`.

```python
from cortex_axon import AxonClient, FailureAction, FailureSource
from cortex_axon.handler import cortex_webhook


@cortex_webhook(id="my-webhook-1")
def my_webhook_handler(context):
    process(context.args["body"])


def on_failure(info, failure):
    # info.args holds the original webhook: "body", "content-type", "url"
    dead_letters.publish({
        "handler": info.handler_name,
        "invocation_id": info.invocation_id,
        "attempt": info.attempt,
        "reason": failure.reason.name,       # HANDLER_ERROR, TIMEOUT, NO_RESOURCES
        "source": failure.source.name,       # APPLICATION or RUNTIME
        "caller_rejected": failure.caller_rejected,
        "message": info.args,
    })
    # Optionally have the agent run it again, as a new attempt.
    if failure.source == FailureSource.RUNTIME and info.attempt < 3:
        return FailureAction.RETRY


client = AxonClient(scope=globals(), on_failure=on_failure)
client.run()
```

| Reason | When | Source |
|---|---|---|
| `HANDLER_ERROR` | The handler raised | `APPLICATION` |
| `TIMEOUT` | The handler ran past its timeout, or had too little of it left to start | `RUNTIME` if a Cortex API call held the handler up, the invocation lost its time waiting for a free handler, or the agent never got a result; otherwise `APPLICATION` |
| `NO_RESOURCES` | The agent's queue was full, or the message expired waiting for a free handler | `RUNTIME` |

A Cortex API call or a wait for a free handler is only blamed when it took
at least a tenth of the handler's timeout. A handler that overruns while
making many quick API calls, or after a short wait, is `APPLICATION`.

`caller_rejected` is true when the sender was told the message wasn't
accepted (a webhook got a 503), so the sender may also retry it.

Returning `FailureAction.RETRY` has the agent queue the invocation again,
with `attempt` incremented; it stops after 5 attempts. Returning
`FailureAction.DROP`, or nothing, drops it. If the hook raises or returns
anything else, the invocation is dropped.

The hook runs for every handler type, not only webhooks. Python can't stop a
handler that overruns its timeout. At the deadline the SDK reports the
`TIMEOUT` to the agent, which sends it to your hook, and the handler's result
is discarded when it finishes. The handler itself keeps running until then,
side effects included, so if the hook returns `RETRY` the new attempt can run
while the old one is still going. Timeouts work this way whether or not
`on_failure` is set.

An invocation that reaches a free handler with less than a tenth of its
timeout left is not started; it is reported as a `TIMEOUT` instead. This
compares the agent's clock with this process's, so the two need to agree to
within a few seconds, as they do when they run on the same host.

When the agent says the work is done, as it does for a client with only
run-once handlers, `run()` waits for failure events that are still arriving
and for hooks that are still running before it returns.

## Stopping the client

`client.close()` stops `run()` and releases the client's threads and
connections, after handlers and hooks that are running have finished and
reported. `AxonClient` also works as a context manager:

```python
with AxonClient(scope=globals()) as client:
    client.run()
```
