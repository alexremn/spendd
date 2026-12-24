# Capturing telemetry from a Kubernetes cluster

A small Collector that receives a copy of your telemetry, keeps only what `spendd` needs and writes
it to one file. Use it to run `spendd` on real traffic without touching your applications or your
existing pipelines.

```
services ──> your Collector ──> your backend
                   └── copy ──> spendd-capture ──> /data/genai.jsonl ──> spendd
```

| File | |
|---|---|
| [`otelcol.yaml`](otelcol.yaml) | the capture's Collector config: filters services, strips content |
| [`k8s.yaml`](k8s.yaml) | the capture: a volume, a Deployment and a Service |
| [`production-collector-snippet.yaml`](production-collector-snippet.yaml) | what to add to the Collector you already run |

You need services that send OpenTelemetry GenAI spans or metrics to a Collector. Tested with
Collector 0.165.0 on both sides. Try it on staging first: step 2 changes a production component.

## 1. Start the capture

In `k8s.yaml`, set `SERVICES` to the `service.name` of every service that calls an LLM, and of the
gateway if there is one, separated by `|`. A service that is not listed is not captured. Each name
is a regular expression.

```sh
cd examples/kubernetes-capture
NS=observability   # your namespace
kubectl -n $NS create configmap spendd-capture --from-file=otelcol.yaml
kubectl -n $NS create secret generic spendd-capture --from-literal=salt="$(openssl rand -hex 32)"
kubectl -n $NS apply -f k8s.yaml
kubectl -n $NS rollout status deploy/spendd-capture
```

## 2. Send it a copy

Merge `production-collector-snippet.yaml` into your Collector's config, with your namespace in the
URL, and deploy it the way you usually do.

If the capture is down, your own pipelines keep working: the copy is retried for up to 5 minutes and
then dropped. Meanwhile it waits in your Collector's memory, in one queue of 50 MB for traces and one
for metrics, which take more than that once decoded. If your Collector has little memory to spare,
lower `queue_size` first.

## 3. Check that data arrives

After a few minutes:

```sh
kubectl -n $NS exec deploy/spendd-capture -c files -- gzip -c /data/genai.jsonl > genai.jsonl.gz
spendd analyze --group-by service,provider,model genai.jsonl.gz
```

Look for missing services, `unpriced` rows and warnings. Then look for `Exporting failed` from
`otlphttp/spendd` in your own Collector's log: your services get a success response even when the
copy is lost, so this is the only place that shows it.

## 4. Compare with the bill

Let it run for at least one whole UTC day, wait until that day is billed, fetch the file again and
follow [Reconciling against the bill](../../README.md#reconciling-against-the-bill). A bill covers
the whole account, so usage by services you did not capture shows up as unattributed.

## 5. Clean up

Remove the snippet from your Collector first. Then, which also deletes the captured data:

```sh
kubectl -n $NS delete -f k8s.yaml
kubectl -n $NS delete configmap,secret spendd-capture
```

## What is stored, and what is not

- Kept: service name and namespace, Kubernetes namespace, environment, provider, model, operation,
  response ID, token counts and usage costs, timestamps, trace and span IDs, metric names, and the
  name and version of the instrumentation.
- Dropped before anything is written: every other attribute, span names, events, links, status
  messages, trace state, metric descriptions and exemplars. Prompts and completions are in these.
- For each resource and metric point, a SHA-256 hash of all its attributes is kept instead, so that
  `spendd` can still tell two instances or two counters apart. The hash is salted with the Secret, so
  that a value such as an IP address cannot be found by trying them all.
- The copy itself still holds whatever your services send, and it travels to the capture as plain
  HTTP inside the cluster. If your Collector redacts content, list those processors in the new
  pipelines too.
- The capture has no authentication: anything that can reach the Service can add usage to your
  result. Restrict it with a NetworkPolicy if that matters in your cluster.

## Limits

- Totals are too low for services whose SDK samples traces. `spendd` warns when a service also
  reports token metrics that disagree.
- One replica and one file, by design. The volume is 20 GiB; watch it on a busy cluster.
- If the capture is killed in the middle of a write, or the volume fills up, one line can be broken.
  `spendd` then stops with `request N: invalid JSON`; delete line N of the file.
- Services that report only through a vendor's own agent (Datadog's `dd-trace`, for example) send
  no OpenTelemetry and do not appear.

`make example-check` runs these configs in Docker against the repository's fixtures.
