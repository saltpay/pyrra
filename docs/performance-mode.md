# Performance Mode

Upstream Pyrra computes increases over the full SLO window from raw samples, for example `increase(metric[4w])`. That is accurate but expensive. With a long window and high-cardinality metrics, Prometheus has to scan weeks of raw samples on every evaluation. In Thanos setups, this means large amounts of raw data transferred across the wire on every query.

The Wikimedia Foundation ran into this with a 12-week SLO over high-cardinality Istio metrics. Their `increase(metric[12w])` rules took up to 95 seconds to evaluate, approaching their 120-second timeout. See [#1440](https://github.com/prometheus-community/pyrra/issues/1440) for the full context. A detailed write-up of the problem and upstream's solution is available on the [Polar Signals blog](https://www.polarsignals.com/blog/posts/2025/12/30/optimizing-slo-performance-at-scale-how-we-solved-pyrra-s-query-performance-on-thanos).

Performance mode is enabled by default. Every 30 seconds it records how much the SLI grew in the last 30 seconds, and the window rules add those slots up. A 4-week window then reads one pre-aggregated series per group, one sample per 30 seconds, instead of every raw sample of every source series.

> **Note:** Over a window, the slots add up to the raw `increase()` apart from a few minutes of smoothing at the window's edges. If your SLO target is above 99% (less than 1% error budget), check whether that trade-off is acceptable for your system.

## How It Works

In performance mode, Pyrra generates two PrometheusRule resources instead of one.

The first rule, named `{slo-name}-short`, holds the SLI recording rules, evaluated every 30 seconds, together with the burnrate recording rules and alerts. For example, for this ratio indicator:

```yaml
indicator:
  ratio:
    errors:
      metric: prometheus_http_requests_total{handler=~"/api.*",code=~"5.."}
    total:
      metric: prometheus_http_requests_total{handler=~"/api.*"}
    grouping: [handler]
```

the SLI rule is:

```
pyrra_sli:prometheus_http_requests_total = sum by (code, handler) (rate(prometheus_http_requests_total{handler=~"/api.*"}[5m])) * 30
```

The second rule, named `{slo-name}-long`, holds the window rules, which add up the SLI rule's slots:

```
prometheus_http_requests:increase1w = sum by (code, handler) (sum_over_time(pyrra_sli:prometheus_http_requests_total{slo="prometheus-api-query"}[1w]))
```

Its evaluation interval is computed from the window length and is not user-configurable. This rule is well-suited for ThanosRuler, which reads the pre-aggregated slots without touching raw samples.

`rate()` is taken per source series before summing, so counter resets and series appearing or disappearing are handled the same way as in a raw `increase()`. Bool gauge indicators record the count and sum of the previous 30 seconds' samples instead.

This works for all SLI types (ratio, latency, latencyNative, boolGauge) and with both the Kubernetes operator and the filesystem mode. In filesystem mode the rules are written to `{name}-short.yaml` and `{name}-long.yaml`, and `ruleOutput` has no effect, since there is no Prometheus Operator to route rules based on labels. With ConfigMaps, the SLI rules are in their own `{slo-name}-short` group.

The generated rules for each SLI type are in [testdata/create-slo](../testdata/create-slo).

## Configuration

Performance mode needs no configuration. To compute the window from the raw metric instead, as upstream Pyrra does by default, set `performanceOverAccuracy: false`:

```yaml
apiVersion: pyrra.dev/v1alpha1
kind: ServiceLevelObjective
metadata:
  name: pyrra-api-errors
  namespace: monitoring
  labels:
    prometheus: k8s
    role: alert-rules
spec:
  target: "99"
  window: 4w
  indicator:
    ratio:
      errors:
        metric: http_requests_total{job="pyrra",code=~"5.."}
      total:
        metric: http_requests_total{job="pyrra"}
  performanceOverAccuracy: false
```

## Routing Rules to Different Instances

If you run Prometheus and ThanosRuler in the same cluster, you'll want each PrometheusRule picked up by the right instance. The [Prometheus Operator](https://prometheus-operator.dev) uses label selectors for this — check the `ruleSelector` field on your `Prometheus` and `ThanosRuler` objects to see which labels each instance watches. Then use `ruleOutput` to set matching labels on each generated rule.

```yaml
spec:
  ruleOutput:
    shortRulesLabels:
      prometheus: k8s
    longRulesLabels:
      prometheus: thanos-k8s
```

The short SLI rules will be picked up by your in-cluster Prometheus. The long window rules will be picked up by ThanosRuler, which queries the pre-aggregated values through Thanos Querier.

If you omit `ruleOutput`, both rules inherit the labels from the SLO object itself. You still get the performance benefit, though without the explicit routing.

## Requirements

- **Scrape interval:** `rate()` needs two samples within its range, 5 minutes by default, so the source metric must be scraped at least every 2.5 minutes. Metrics scraped less often record nothing, and the SLO has no data. For slower metrics, set `sliRateWindow` to at least twice, ideally four times, the scrape interval:

  ```yaml
  spec:
    sliRateWindow: 20m # for a metric scraped every 5m
  ```
- **Evaluation:** the SLI rules must run every 30 seconds, because each evaluation records one 30-second slot. A missed or failed evaluation loses that slot's traffic. Alert on missed iterations and evaluation failures of the short rules, for example:

  ```
  sum by (rule_group) (increase(prometheus_rule_group_iterations_missed_total{rule_group=~".*-short.*"}[10m])) > 0
  sum by (rule_group) (increase(prometheus_rule_evaluation_failures_total{rule_group=~".*-short.*"}[10m])) > 0
  ```

  `rule_group` is the rule file and group name, which contain `-short` for PrometheusRules, ConfigMaps and filesystem mode alike. Thanos Ruler exposes the same metrics. With several deduplicated rulers, a slot is only lost if all of them miss it.
- **Transient bad data:** a slot keeps whatever the SLI rule saw when it was evaluated. If the source data is briefly wrong at that moment, for example a spurious counter reset while a Prometheus restarts, the slot records a spike that stays in the window until it ages out, whereas a raw `increase()` over the window corrects itself once the data settles. The burn-rate alerts read the raw metric, so they aren't affected. Such a spike shows up as a single outlier in the `pyrra_sli:` series.

## Rolling Out

The window rules only see SLI data recorded since the SLI rules were deployed. Until one full window has passed, an SLO reports only the traffic since the rollout, so a 4-week SLO starts out covering a few minutes. Its error budget and availability are computed over that shorter period.

To avoid this, backfill the SLI rules over the window with `promtool`:

1. Extract the group holding the `pyrra_sli:` rules from the short rules into its own file. Leave out the window and burn-rate groups: they read the SLI data being backfilled.
2. Evaluate them over the window, with the same 30-second interval the slots assume:

   ```
   promtool tsdb create-blocks-from rules \
     --url=http://<prometheus-or-thanos-query>:9090 \
     --start=<window start> --end=<rollout time> \
     --eval-interval=30s \
     --output-dir=data/ \
     sli-rules.yaml
   ```

3. Load the blocks into the storage the window rules read from. See [Prometheus backfilling](https://prometheus.io/docs/prometheus/latest/storage/#backfilling-for-recording-rules) for the details and caveats.

Without a backfill, the SLOs become correct once one full window has passed after the rollout.

Any time no SLI rule runs, nothing is recorded for that period, and the window loses it for good. When upgrading to a version where performance mode is the default, deploy the new CRD together with the controller: with the old CRD, the API server still reports `performanceOverAccuracy: false` for SLOs that don't set it, so the controller replaces their SLI rules with the raw rules until the CRD is updated. A gap drops the errors and the totals for the same period, so the SLO's availability barely moves, but the totals are low until the gap ages out of the window. A gap can be backfilled with `promtool` as above, over just the missing period. The missed-evaluation alerts above don't catch SLI rules that don't exist at all; alert on `absent()` of each SLO's `pyrra_sli:` series for that.

To check the SLI rules against the raw metric, compare their slots added up over a range with a raw `increase()` over the same range, for example over 12 hours:

```
sum(sum_over_time(pyrra_sli:<metric>{slo="<slo>"}[12h]))
sum(increase(<the SLI rule's source selector>[12h]))
```

They should match within about 1% for SLOs with enough traffic. With only a few events in the range, both are rough, because they estimate the range's edges differently.
