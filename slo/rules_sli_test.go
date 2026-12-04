package slo

import (
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/stretchr/testify/require"
)

func TestObjective_SLIRules(t *testing.T) {
	for name, newObjective := range map[string]func() Objective{
		"ratio":         objectiveHTTPRatio,
		"latency":       objectiveHTTPLatency,
		"latencyNative": objectiveHTTPNativeLatency,
	} {
		t.Run(name, func(t *testing.T) {
			o := newObjective()
			o.Window = model.Duration(56 * 24 * time.Hour)

			short, long, err := o.SplitIncreaseRules(GenerationOptions{})
			require.NoError(t, err)
			require.Equal(t, monitoringDuration("30s"), short.Interval)
			require.NotEmpty(t, short.Rules)

			for _, sli := range short.Rules {
				// The SLI rule records the raw counter per instance, so counter resets
				// stay per process and increase() over it stays exact.
				require.True(t, strings.HasPrefix(sli.Record, "pyrra_sli:"), sli.Record)
				require.NotContains(t, sli.Expr.String(), "rate(")
				require.Contains(t, aggregateGrouping(t, sli.Expr.String()), "instance")

				var readers int
				for _, w := range long.Rules {
					if w.Record == "" || !strings.Contains(w.Expr.String(), sli.Record+"{") {
						continue
					}
					readers++
					require.Contains(t, w.Expr.String(), "increase("+sli.Record+"{")
					require.Contains(t, w.Expr.String(), "[8w]")
					require.NotContains(t, aggregateGrouping(t, w.Expr.String()), "instance")
				}
				require.Positive(t, readers, "no window rule reads %s", sli.Record)
			}
		})
	}
}

// When total and success are the same metric, their SLI rules record into the same
// series name, so each window rule must select only its own series by le.
func TestObjective_SLIRulesLatencySameMetric(t *testing.T) {
	o := objectiveHTTPLatency()
	o.Indicator.Latency.Total.Name = o.Indicator.Latency.Success.Name
	for i, m := range o.Indicator.Latency.Total.LabelMatchers {
		if m.Name == model.MetricNameLabel {
			o.Indicator.Latency.Total.LabelMatchers[i] = labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, o.Indicator.Latency.Success.Name)
		}
	}

	_, long, err := o.SplitIncreaseRules(GenerationOptions{})
	require.NoError(t, err)

	var le string
	for _, m := range o.Indicator.Latency.Success.LabelMatchers {
		if m.Name == "le" {
			le = m.Value
		}
	}

	var total, success string
	for _, r := range long.Rules {
		if r.Record == "" {
			continue
		}
		if r.Labels["le"] == "" {
			total = r.Expr.String()
		} else {
			success = r.Expr.String()
		}
	}
	require.Contains(t, total, `le=""`)
	require.Contains(t, success, `le="`+le+`"`)
}

// aggregateGrouping returns the labels of the outermost aggregation in expr.
func aggregateGrouping(t *testing.T, expr string) []string {
	t.Helper()
	e, err := parser.NewParser(parser.Options{}).ParseExpr(expr)
	require.NoError(t, err)

	var grouping []string
	parser.Inspect(e, func(node parser.Node, _ []parser.Node) error {
		if agg, ok := node.(*parser.AggregateExpr); ok && grouping == nil {
			grouping = agg.Grouping
		}
		return nil
	})
	return grouping
}
