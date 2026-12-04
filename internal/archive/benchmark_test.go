package archive

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// BenchmarkChurn replays status updates over a fixed population. The useful edit at the
// end of each pass prevents a predicate which drops every update from passing the benchmark.
func BenchmarkChurn(b *testing.B) {
	p, _ := NewPolicy(Rules{Profile: "quiet", IgnoreOwned: true})
	for _, size := range []int{1000, 10000} {
		for _, bursts := range []int{1, 10} {
			b.Run(fmt.Sprintf("%d-objects/%dx", size, bursts), func(b *testing.B) {
				type update struct {
					key           Key
					before, after *unstructured.Unstructured
				}
				updates := make([]update, size)
				for i := range updates {
					name := strconv.Itoa(i)
					k := Key{
						Group:    "example.org",
						Resource: "widgets",
						Name:     name,
					}
					original := &unstructured.Unstructured{}
					original.SetAPIVersion("example.org/v1")
					original.SetKind("Widget")
					original.SetName(name)
					original.Object["spec"] = map[string]any{
						"payload": strings.Repeat(name, 1024),
					}
					next := original.DeepCopy()
					next.Object["status"] = map[string]any{"count": int64(i)}
					next.SetResourceVersion("2")
					updates[i] = update{k, original, next}
				}
				useful := updates[0].after.DeepCopy()
				useful.Object["spec"] = map[string]any{"payload": "changed"}
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					for range bursts {
						for _, u := range updates {
							if p.Changed(u.key, u.before, u.after) {
								b.Fatal("status update enqueued")
							}
						}
					}
					if !p.Changed(updates[0].key, updates[0].before, useful) {
						b.Fatal("lost spec edit")
					}
				}
				b.ReportMetric(
					float64(size*bursts)/b.Elapsed().Seconds()*float64(b.N),
					"events/s",
				)
			})
		}
	}
}
