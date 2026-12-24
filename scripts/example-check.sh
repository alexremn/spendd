#!/bin/sh
# Runs examples/kubernetes-capture in Docker: fixtures go through a Collector with the production
# snippet into the capture. spendd must then give the same result as on the fixtures themselves,
# and neither private values nor an unlisted service may be in the file. Run with `make example-check`.
set -eu

E=$PWD/examples/kubernetes-capture
N=spendd-example-check-$$
tmp=$(mktemp -d)
cleanup() {
	docker rm -f "$N-capture" "$N-production" "$N-check" >/dev/null 2>&1 || true
	docker network rm "$N" >/dev/null 2>&1 || true
	rm -rf "$tmp"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

mkdir "$tmp/data" && chmod 777 "$tmp/data" # the capture runs as an unprivileged user
sed 's/NAMESPACE/test/' "$E/production-collector-snippet.yaml" >"$tmp/snippet.yaml"
chmod 755 "$tmp" && chmod 644 "$tmp/snippet.yaml"
image=$(sed -n 's/^ *image: \(otel[^ ]*\).*/\1/p' "$E/k8s.yaml")

docker network create "$N" >/dev/null
docker run -d --name "$N-capture" --network "$N" --user 10001:10001 --read-only --memory 1g \
	--network-alias spendd-capture.test.svc.cluster.local \
	-e SALT=example-check \
	-e SERVICES='checkout-api|lab-notebook|search-ranker|support-bot|support-digest|search-api|llm-gateway|metered-gateway|chat-assistant|long-prompts' \
	-v "$E/otelcol.yaml":/conf/otelcol.yaml:ro -v "$tmp/data":/data \
	"$image" --config=/conf/otelcol.yaml >/dev/null
docker run -d --name "$N-production" --network "$N" --network-alias production \
	-v "$tmp/snippet.yaml":/conf/snippet.yaml:ro \
	"$image" --config='yaml:receivers::otlp::protocols::http::endpoint: 0.0.0.0:4318' \
	--config=/conf/snippet.yaml >/dev/null

if ! docker run --rm -i --name "$N-check" --network "$N" -v "$PWD":/src:ro -v "$tmp/data":/data:ro -w /src \
	-v spendd-gomod:/go/pkg/mod -v spendd-gocache:/root/.cache/go-build -e GOFLAGS=-buildvcs=false \
	"$GO_IMAGE" sh -eu <<'IN'
go build -o /tmp/spendd ./cmd/spendd
analyze() { /tmp/spendd analyze --teams testdata/demo/teams.yaml --group-by day,team,service,namespace,environment,provider,model,token_type -; }
D=testdata
cat $D/demo/traces.jsonl $D/demo/metrics.jsonl $D/otlp/gateway.jsonl $D/otlp/content_canary.jsonl >/tmp/listed
grep -v NOT-CAPTURED $D/otlp/capture_metrics.jsonl >>/tmp/listed
grep NOT-CAPTURED $D/otlp/capture_metrics.jsonl | cat - $D/otlp/unpriced_model.jsonl >/tmp/unlisted
# 4 requests of 20 spans with a 480 KB prompt each, sent at once: a batch of 64 is more than the
# 20 MiB a receiver takes by default, and all of it still fits the 50 MB queue.
awk 'BEGIN {
	p = "CANARY-PROMPT-DO-NOT-LEAK "; while (length(p) < 480000) p = p p
	p = substr(p, 1, 480000)
	for (r = 1; r <= 4; r++) {
		f = "/tmp/long." r
		printf "{\"resourceSpans\":[{\"resource\":{\"attributes\":[{\"key\":\"service.name\",\"value\":{\"stringValue\":\"long-prompts\"}}]},\"scopeSpans\":[{\"spans\":[" >f
		for (i = 1; i <= 20; i++) printf "%s{\"traceId\":\"%032x\",\"spanId\":\"%016x\",\"name\":\"chat\",\"kind\":3,\"startTimeUnixNano\":\"1766400000000000000\",\"endTimeUnixNano\":\"1766400001000000000\",\"attributes\":[{\"key\":\"gen_ai.operation.name\",\"value\":{\"stringValue\":\"chat\"}},{\"key\":\"gen_ai.provider.name\",\"value\":{\"stringValue\":\"anthropic\"}},{\"key\":\"gen_ai.request.model\",\"value\":{\"stringValue\":\"claude-sonnet-5-5\"}},{\"key\":\"gen_ai.usage.input_tokens\",\"value\":{\"intValue\":\"100\"}},{\"key\":\"gen_ai.usage.output_tokens\",\"value\":{\"intValue\":\"10\"}},{\"key\":\"gen_ai.input.messages\",\"value\":{\"stringValue\":\"%s\"}}]}", (i > 1 ? "," : ""), r * 100 + i, r * 100 + i, p >f
		print "]}]}]}" >f
		close(f)
	}
}'
for host in production spendd-capture.test.svc.cluster.local; do
	curl -s -o /dev/null --retry 30 --retry-delay 1 --retry-all-errors -H 'Content-Type: application/json' -d '{}' "http://$host:4318/v1/traces"
done
post() { curl -sS --fail -o /dev/null -H 'Content-Type: application/json' --data-binary @- "http://production:4318/v1/$1"; }
for f in /tmp/long.*; do post traces <"$f" & done
wait
cat /tmp/unlisted /tmp/listed | while IFS= read -r line; do
	case $line in '' | *resourceLogs*) continue ;; *resourceMetrics*) signal=metrics ;; *) signal=traces ;; esac
	printf %s "$line" | post $signal
done
cat /tmp/long.* >>/tmp/listed
analyze </tmp/listed >/tmp/want 2>&1
i=0
until analyze </data/genai.jsonl >/tmp/got 2>&1 && cmp -s /tmp/want /tmp/got; do
	i=$((i + 1))
	[ $i -lt 20 ] || { echo "example-check: the capture gives a different result"; diff /tmp/want /tmp/got; exit 1; }
	sleep 1
done
for s in CANARY-PROMPT eval-runner NOT-CAPTURED; do
	! grep -q "$s" /data/genai.jsonl || { echo "example-check: $s is in the captured file"; exit 1; }
done
echo "example-check: same result through the capture; no private value and no unlisted service in the file"
IN
then
	docker logs "$N-production" 2>&1 | grep -iE 'error|warn' | cut -c1-600 | tail -5
	docker logs "$N-capture" 2>&1 | grep -iE 'error|warn' | cut -c1-600 | tail -5
	exit 1
fi
